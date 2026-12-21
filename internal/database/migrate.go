package database

import (
	"fmt"
	"log"
	"os"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// AutoMigrate creates/updates every table for the MVP. Order matters only for
// readability; GORM resolves FK dependencies. For the MVP we rely on GORM
// AutoMigrate; a dedicated migration tool can be introduced later without
// changing the model definitions.
func AutoMigrate(db *gorm.DB) error {
	if err := db.AutoMigrate(
		// master data
		&models.RoleRecord{},
		&models.Seller{},
		&models.Store{},
		&models.User{},
		&models.APIKey{},
		&models.Material{},
		&models.SKU{},
		&models.SKUMaterial{},
		// import
		&models.ImportJob{},
		&models.ImportError{},
		&models.MasterImportJob{},
		// "Đơn vị gửi" — before orders, which reference it
		&models.ShippingChannel{},
		// orders
		&models.Order{},
		&models.OrderWarranty{},
		&models.OrderItem{},
		&models.ItemAsset{},
		&models.DailyCounter{},
		&models.OrderTrackingEvent{},
		// production
		&models.Batch{},
		&models.BatchItem{},
		&models.BatchLink{},
		&models.StatusHistory{},
		&models.QCRecord{},
		// fulfillment
		&models.Package{},
		&models.PackageItem{},
		&models.Handoff{},
		&models.Note{},
		&models.AuditLog{},
		// waiting baskets (giỏ chờ) for multi-product orders
		&models.Basket{},
		&models.FinishingTransfer{},
		// carrier integration (THE)
		&models.CarrierConfig{},
		&models.CarrierShipment{},
		// one-time data changes already applied
		&models.DataMigration{},
		// hạn sản xuất theo nơi (cảnh báo quá hạn, anh Kiên 19/12)
		&models.ProductionDeadline{},
	); err != nil {
		return fmt.Errorf("database: auto-migrate: %w", err)
	}
	// Chat nội bộ: chỉ bảng chat_* mới, không đụng bảng cũ.
	if err := db.AutoMigrate(models.ChatModels()...); err != nil {
		return fmt.Errorf("database: auto-migrate chat: %w", err)
	}
	if err := ensureLiveCodeUniqueIndexes(db); err != nil {
		return err
	}
	if err := dropLegacySellerStoreOrderIndex(db); err != nil {
		return err
	}
	if err := ensurePerformanceIndexes(db); err != nil {
		return err
	}
	if err := backfillOrderDailySeq(db); err != nil {
		return err
	}
	if err := backfillOrderHandedOverAt(db); err != nil {
		return err
	}
	if err := purgeTransportPartnerData(db); err != nil {
		return err
	}
	if err := flattenParentBatches(db); err != nil {
		return err
	}
	if err := carryExportTicks(db); err != nil {
		return err
	}
	if err := retireDesignStatus(db); err != nil {
		return err
	}
	if err := ensureShippingChannelSchema(db); err != nil {
		return err
	}
	if err := seedShippingChannels(db); err != nil {
		return err
	}
	if err := backfillShippingChannels(db); err != nil {
		return err
	}
	return nil
}

// ensureShippingChannelSchema adds what struct tags cannot say about "Đơn vị
// gửi": names unique case-insensitively among live channels, and at most one
// live no-label default. Plain SQL both engines accept, so the sqlite tests get
// the same guarantees. Idempotent. (The orders → shipping_channels foreign key
// comes from the Order.ShippingChannel association, like fk_orders_seller.)
func ensureShippingChannelSchema(db *gorm.DB) error {
	stmts := []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_shipping_channels_name ON shipping_channels (LOWER(name)) WHERE deleted_at IS NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_shipping_channels_default ON shipping_channels (is_default_no_label) WHERE is_default_no_label = TRUE AND deleted_at IS NULL`,
	}
	for _, q := range stmts {
		if err := db.Exec(q).Error; err != nil {
			return fmt.Errorf("database: shipping channel index: %w", err)
		}
	}
	return nil
}

// seedShippingChannels creates the two channels the workshop ships with today
// (30/11/2026): THE — the default for orders without an outside label — and GKE,
// whose labels live on gkelogistics.com (1,242 of 1,244 links).
//
// Runs once, recorded in data_migrations: run on every boot it would re-create
// "GKE" the day someone renames it "GKE Logistics". Even the first run only adds
// a name nobody has yet (deleted rows included), and only makes THE the default
// when no live channel is.
func seedShippingChannels(db *gorm.DB) error {
	const name = "2026-11-30-shipping-channels-seed"
	var done int64
	if err := db.Model(&models.DataMigration{}).Where("name = ?", name).Count(&done).Error; err != nil {
		return fmt.Errorf("database: seed shipping channels: %w", err)
	}
	if done > 0 {
		return nil
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		var haveDefault int64
		if err := tx.Model(&models.ShippingChannel{}).Where("is_default_no_label = ?", true).Count(&haveDefault).Error; err != nil {
			return err
		}
		seeds := []models.ShippingChannel{
			{Name: "THE", Color: "blue", Domains: models.DomainList{}, IsDefaultNoLabel: haveDefault == 0, IsActive: true, SortOrder: 10},
			{Name: "GKE", Color: "orange", Domains: models.DomainList{"gkelogistics.com"}, IsActive: true, SortOrder: 20},
		}
		for i := range seeds {
			var taken int64
			if err := tx.Unscoped().Model(&models.ShippingChannel{}).
				Where("LOWER(name) = ?", models.ChannelNameKey(seeds[i].Name)).Count(&taken).Error; err != nil {
				return err
			}
			if taken > 0 {
				continue
			}
			if err := tx.Select("name", "color", "domains", "is_default_no_label", "is_active", "sort_order", "created_at", "updated_at").
				Create(&seeds[i]).Error; err != nil {
				return err
			}
			log.Printf("database: seeded shipping channel %s", seeds[i].Name)
		}
		return tx.Create(&models.DataMigration{Name: name, AppliedAt: time.Now()}).Error
	})
	if err != nil {
		return fmt.Errorf("database: seed shipping channels: %w", err)
	}
	return nil
}

// backfillShippingChannels gives unlabelled orders without a channel the default
// one (see repositories.BackfillShippingChannels). Runs on every boot on
// purpose: it is a no-op once they all have one, and it also picks up orders a
// path forgot. It never derives a channel from a label link and never touches a
// stored value (01/12/2026).
func backfillShippingChannels(db *gorm.DB) error {
	res, err := repositories.BackfillShippingChannels(db)
	if err != nil {
		return fmt.Errorf("database: backfill shipping channels: %w", err)
	}
	if res.NoLabel > 0 {
		log.Printf("database: shipping channels backfilled — %d no-label order(s) → default, %d labelled order(s) still unknown",
			res.NoLabel, res.Unknown)
	}
	return nil
}

// retireDesignStatus: on 2026-10-23 the "Chờ thiết kế" screen and its set-ready
// step were retired — an approved item goes straight to batching. Items created
// before that still carried PENDING / IN_PROGRESS / MISSING, which every screen
// kept showing as "Chờ design" with no way left to clear it. Mark them all READY,
// once (recorded in data_migrations); new items are created READY.
func retireDesignStatus(db *gorm.DB) error {
	const name = "2026-10-28-retire-design-status"
	var done int64
	if err := db.Model(&models.DataMigration{}).Where("name = ?", name).Count(&done).Error; err != nil {
		return fmt.Errorf("database: retire design status: %w", err)
	}
	if done > 0 {
		return nil
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		res := tx.Unscoped().Model(&models.OrderItem{}).
			Where("design_status <> ?", models.DesignReady).
			Update("design_status", models.DesignReady)
		if res.Error != nil {
			return res.Error
		}
		log.Printf("database: retired design status — %d item(s) set READY", res.RowsAffected)
		return tx.Create(&models.DataMigration{Name: name, AppliedAt: time.Now()}).Error
	})
	if err != nil {
		return fmt.Errorf("database: retire design status: %w", err)
	}
	return nil
}

// carryExportTicks: on 2026-10-19 Kết quả QC and Nhật ký hoạt động gained a
// "Thao tác" level (export). Before, whoever could view them could export. So
// every STORED tick list — an account's own ticks, a role's configured ticks —
// that views one of them gets its export too; lists that follow the defaults are
// covered by the defaults themselves.
//
// Runs once, recorded in data_migrations: run again it would re-tick the export
// for someone an admin deliberately unticked afterwards.
func carryExportTicks(db *gorm.DB) error {
	const name = "2026-10-19-export-ticks"
	var done int64
	if err := db.Model(&models.DataMigration{}).Where("name = ?", name).Count(&done).Error; err != nil {
		return fmt.Errorf("database: carry export ticks: %w", err)
	}
	if done > 0 {
		return nil
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		var users []models.User
		if err := tx.Unscoped().Where("permissions IS NOT NULL").Find(&users).Error; err != nil {
			return err
		}
		for _, u := range users {
			if next, changed := models.AddImpliedTicks(u.Permissions, models.ExportTicksAdded19Oct); changed {
				if err := tx.Unscoped().Model(&models.User{}).Where("id = ?", u.ID).Update("permissions", next).Error; err != nil {
					return err
				}
			}
		}
		var roles []models.RoleRecord
		if err := tx.Where("permissions IS NOT NULL").Find(&roles).Error; err != nil {
			return err
		}
		for _, r := range roles {
			if next, changed := models.AddImpliedTicks(r.Permissions, models.ExportTicksAdded19Oct); changed {
				if err := tx.Model(&models.RoleRecord{}).Where("id = ?", r.ID).Update("permissions", next).Error; err != nil {
					return err
				}
			}
		}
		return tx.Create(&models.DataMigration{Name: name, AppliedAt: time.Now()}).Error
	})
	if err != nil {
		return fmt.Errorf("database: carry export ticks: %w", err)
	}
	return nil
}

// flattenParentBatches retires the parent/child batch layer (2026-09-24, at the
// customer's request: one sheet = one batch, nothing above it). Every child
// becomes an ordinary batch — it keeps its code, items, links, status and
// history — and every parent (which never held items) is soft-deleted so it
// disappears from the lists. The columns stay (AutoMigrate never drops one) but
// no model field reads them any more, so the raw SQL is guarded on the column
// still existing: a fresh database has no such column and nothing to flatten.
// Idempotent: a second run finds nothing to update.
func flattenParentBatches(db *gorm.DB) error {
	if !db.Migrator().HasColumn(&models.Batch{}, "parent_batch_id") {
		return nil
	}
	stmts := []string{
		`UPDATE batches SET parent_batch_id = NULL, sequence = 0 WHERE parent_batch_id IS NOT NULL`,
		`UPDATE batches SET deleted_at = CURRENT_TIMESTAMP, close_reason = 'Bỏ lớp batch mẹ (24/09/2026) — các tấm là batch thường' WHERE is_parent = TRUE AND deleted_at IS NULL`,
	}
	for _, q := range stmts {
		if err := db.Exec(q).Error; err != nil {
			return fmt.Errorf("database: flatten parent batches: %w", err)
		}
	}
	return nil
}

// backfillOrderHandedOverAt stamps handed_over_at on legacy handed-over orders
// that predate the column. The true moment lives in status_histories (both
// handoff paths record the HANDED_OFF transition), so the earliest handed-over
// transition per order is used; orders with no history row (created before
// recordStatus, or advanced by hand in the database) fall back to updated_at so
// every handed-over order has SOME date and never vanishes from the journey
// screen's date filter. Idempotent: only NULL handed_over_at rows are touched,
// and it is a no-op once every handed-over order carries a stamp.
// Postgres-only like the other backfills; the sqlite test harness starts empty.
func backfillOrderHandedOverAt(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	var pending int64
	if err := db.Model(&models.Order{}).
		Where("handed_over_at IS NULL AND seller_status IN ?", models.HandedOverStatuses).
		Count(&pending).Error; err != nil {
		return fmt.Errorf("database: count orders needing handed_over_at: %w", err)
	}
	if pending == 0 {
		return nil
	}
	fromHistory := `
		UPDATE orders o
		   SET handed_over_at = h.t
		  FROM (
			SELECT entity_id AS id, MIN(created_at) AS t
			  FROM status_histories
			 WHERE entity_type = 'ORDER' AND to_status IN ('HANDED_OFF', 'SHIPPED', 'DELIVERED')
			 GROUP BY entity_id
		  ) h
		 WHERE o.id = h.id AND o.handed_over_at IS NULL`
	if err := db.Exec(fromHistory).Error; err != nil {
		return fmt.Errorf("database: backfill handed_over_at from history: %w", err)
	}
	fallback := `
		UPDATE orders
		   SET handed_over_at = updated_at
		 WHERE handed_over_at IS NULL AND seller_status IN ('HANDED_OFF', 'SHIPPED', 'DELIVERED')`
	if err := db.Exec(fallback).Error; err != nil {
		return fmt.Errorf("database: backfill handed_over_at fallback: %w", err)
	}
	return nil
}

// purgeTransportPartnerData erases the "which transport partner carried this
// parcel" data that older versions recorded.
//
// Towards the seller, THE is the shipping company. Which partner physically
// carries a parcel is supplier information, so the model no longer has a field
// for it — but AutoMigrate never drops a column, and a value already written
// stays readable in the table, in every backup, and in any dump handed to the
// customer. Removing it from the code without removing it from the database
// would only hide it from the screens.
//
// Both statements are idempotent, and Postgres-only like the other migrations
// here (the sqlite test harness starts from empty models).
func purgeTransportPartnerData(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	stmts := []string{
		// The seller-visible one: shown on the order, sent in the seller API.
		`ALTER TABLE orders DROP COLUMN IF EXISTS tracking_carrier`,
		// Internal-only, and the column still holds our own name by design — but
		// the old dispatch form let the desk type a partner in, so reset whatever
		// legacy rows collected back to the default.
		`UPDATE handoffs SET carrier = 'THE' WHERE carrier IS DISTINCT FROM 'THE'`,
	}
	for _, q := range stmts {
		if err := db.Exec(q).Error; err != nil {
			return fmt.Errorf("database: purge transport partner data: %w", err)
		}
	}
	return nil
}

// backfillOrderDailySeq assigns a stable per-day sequence ("STT trong ngày") to
// every legacy order that predates the daily_seq feature, then seeds the
// daily_counters allocator so newly created orders continue after the max. It is
// idempotent: it only touches orders whose order_date is still unset and is a
// no-op once every order has been numbered. Postgres-only (the window function +
// AT TIME ZONE conversion); the sqlite test harness starts empty so never needs it.
func backfillOrderDailySeq(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	var pending int64
	if err := db.Model(&models.Order{}).
		Where("order_date IS NULL OR order_date = ''").Count(&pending).Error; err != nil {
		return fmt.Errorf("database: count orders needing daily_seq: %w", err)
	}
	if pending == 0 {
		return nil
	}
	tz := os.Getenv("DB_TIMEZONE")
	if tz == "" {
		tz = "Asia/Ho_Chi_Minh"
	}
	// Number each order within its business-timezone calendar day, ordered by
	// creation time then id (so the number is deterministic and ties break stably).
	backfill := `
		WITH numbered AS (
		  SELECT id,
		         to_char(created_at AT TIME ZONE ?, 'YYYY-MM-DD') AS d,
		         ROW_NUMBER() OVER (
		           PARTITION BY (created_at AT TIME ZONE ?)::date
		           ORDER BY created_at, id
		         ) AS rn
		    FROM orders
		   WHERE deleted_at IS NULL
		)
		UPDATE orders o
		   SET order_date = n.d, daily_seq = n.rn
		  FROM numbered n
		 WHERE o.id = n.id AND (o.order_date IS NULL OR o.order_date = '')`
	if err := db.Exec(backfill, tz, tz).Error; err != nil {
		return fmt.Errorf("database: backfill order daily_seq: %w", err)
	}
	// Seed the counter so the next order created each day continues after the max
	// already assigned. GREATEST keeps any higher value a live allocation may hold.
	seed := `
		INSERT INTO daily_counters (scope_date, seq, updated_at)
		SELECT order_date, MAX(daily_seq), now()
		  FROM orders
		 WHERE order_date IS NOT NULL AND order_date <> ''
		 GROUP BY order_date
		ON CONFLICT (scope_date) DO UPDATE SET seq = GREATEST(daily_counters.seq, EXCLUDED.seq)`
	if err := db.Exec(seed).Error; err != nil {
		return fmt.Errorf("database: seed daily_counters: %w", err)
	}
	return nil
}

// ensurePerformanceIndexes creates the composite/partial indexes the hot list
// and lookup queries need at 100k–1M rows. GORM struct tags can only express
// single-column and full-table indexes, so these live here as idempotent raw
// SQL (Postgres-only; sqlite tests don't need them — the datasets are tiny).
//
// Every operational query in this codebase filters soft-deletes
// (deleted_at IS NULL), so the partial variants keep the indexes small and are
// always applicable.
func ensurePerformanceIndexes(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	stmts := []string{
		// Seller-scoped order lists (seller portal + ops filters) paginate with
		// ORDER BY id DESC — this walks the index directly instead of sorting.
		`CREATE INDEX IF NOT EXISTS idx_orders_seller_page ON orders (seller_id, id DESC) WHERE deleted_at IS NULL`,
		// Duplicate StoreOrderID detection + FindBySellerAndStoreOrder both hit
		// (seller_id, store_order_id); the GROUP BY becomes an index-only scan.
		`CREATE INDEX IF NOT EXISTS idx_orders_seller_store_order ON orders (seller_id, store_order_id) WHERE deleted_at IS NULL`,
		// Review queue: review_status IN (...) ORDER BY id DESC LIMIT n.
		`CREATE INDEX IF NOT EXISTS idx_orders_review_page ON orders (review_status, id DESC) WHERE deleted_at IS NULL`,
		// Ops order list filtered by seller_status, newest first.
		`CREATE INDEX IF NOT EXISTS idx_orders_seller_status_page ON orders (seller_status, id DESC) WHERE deleted_at IS NULL`,
		// "STT trong ngày" lookups + stable ordering by the per-day sequence.
		`CREATE INDEX IF NOT EXISTS idx_orders_daily_seq ON orders (order_date, daily_seq) WHERE deleted_at IS NULL`,
		// Tracking-number lookups (order list badge + future provider sync).
		`CREATE INDEX IF NOT EXISTS idx_orders_tracking_number ON orders (tracking_number) WHERE deleted_at IS NULL AND tracking_number <> ''`,
		// Journey screen "xuất xưởng theo ngày": handed_over_at range scans. Partial
		// on NOT NULL — orders still in the factory have no date and are never asked.
		`CREATE INDEX IF NOT EXISTS idx_orders_handed_over_at ON orders (handed_over_at DESC) WHERE deleted_at IS NULL AND handed_over_at IS NOT NULL`,
		// Nhật ký hoạt động lọc theo khoảng ngày (date_from / date_to).
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_created_at ON audit_logs (created_at)`,
		// Cảnh báo quá hạn (repositories/deadline_repo.go): đơn còn trong xưởng theo
		// ngày vào hệ thống — chỉ phần đơn chưa xuất kho, nhỏ hơn hẳn cả bảng.
		`CREATE INDEX IF NOT EXISTS idx_orders_open_created ON orders (created_at) WHERE deleted_at IS NULL AND seller_status IN ('PRODUCTION', 'PACKED')`,
		// Item list filtered by internal_status (design/QC/packing views).
		`CREATE INDEX IF NOT EXISTS idx_order_items_status_page ON order_items (internal_status, id DESC) WHERE deleted_at IS NULL`,
		// Item cancellation-request queue: status filter + ORDER BY requested_at.
		`CREATE INDEX IF NOT EXISTS idx_order_items_cancel_queue ON order_items (cancellation_requested_at) WHERE cancellation_status = 'REQUESTED' AND deleted_at IS NULL`,
		// The single-column seller_id index is fully covered by the two composite
		// indexes above; drop it to save write amplification. (The struct tag that
		// created it is removed alongside this migration.)
		`DROP INDEX IF EXISTS idx_orders_seller_id`,
		// Rework: a product may be produced more than once (QC fail → re-make), so
		// the old "one row per (item, material)" unique index has to go. The new key
		// includes the attempt number; scrapped rows keep their place in the batch
		// that made them. Dropping the old index is safe to re-run.
		`DROP INDEX IF EXISTS idx_item_material`,
		// Bucket/roll-up queries all filter out scrapped parts.
		`CREATE INDEX IF NOT EXISTS idx_batch_items_live ON batch_items (order_item_id, material_id) WHERE scrapped_at IS NULL AND deleted_at IS NULL`,
		// Back-fill: batches whose every part was scrapped at QC have nothing left to
		// produce, but ones scrapped before the close rule existed are still sitting
		// on the board with zero items. Idempotent — it only ever touches a batch
		// that HAS parts and has no live one left.
		`UPDATE batches SET closed_at = NOW(), close_reason = 'Toàn bộ sản phẩm đã huỷ do QC fail'
		 WHERE closed_at IS NULL AND deleted_at IS NULL
		   AND EXISTS (SELECT 1 FROM batch_items bi WHERE bi.batch_id = batches.id AND bi.deleted_at IS NULL)
		   AND NOT EXISTS (SELECT 1 FROM batch_items bi WHERE bi.batch_id = batches.id AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL)`,
		// Concurrency guard: at most ONE open package per order, so two packing
		// stations scanning the same order's first item can't each create a package.
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_packages_open_order ON packages (order_id) WHERE status = 'OPEN' AND deleted_at IS NULL`,
		// Open API idempotency: a seller's system resending the same order id (a
		// retry after a timeout) must hit the order it already created. The service
		// looks it up first; this index is what holds when two identical requests
		// race. Partial on live API orders — file imports leave api_ref NULL, and a
		// deleted order frees its id.
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_orders_seller_api_ref ON orders (seller_id, api_ref) WHERE api_ref IS NOT NULL AND deleted_at IS NULL`,
		// Carrier shipments cost real money: at most ONE live shipment per order.
		// The service claims the row before calling THE; when two clicks / two
		// scans race, the second insert fails here instead of paying twice.
		// Warranty chains: one warranty_seq per chain among live orders, so two
		// presses of "Bảo hành" racing past the service checks cannot both become -BH2.
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_orders_warranty_seq ON orders (root_order_id, warranty_seq) WHERE warranty_seq > 0 AND deleted_at IS NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_carrier_shipments_live_order ON carrier_shipments (order_id) WHERE status NOT IN ('CANCELLED', 'FAILED') AND deleted_at IS NULL`,
	}
	for _, stmt := range stmts {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("database: performance index (%s): %w", stmt, err)
		}
	}

	// Trigram index for the orders search box (store_order_id ILIKE '%kw%').
	// Without it every search is a sequential scan. pg_trgm ships with Postgres
	// but CREATE EXTENSION needs sufficient privileges — degrade gracefully so a
	// managed database without it still boots (search just stays unindexed).
	if err := db.Exec(`CREATE EXTENSION IF NOT EXISTS pg_trgm`).Error; err != nil {
		log.Printf("database: pg_trgm unavailable (%v) — store_order_id search stays unindexed", err)
		return nil
	}
	if err := db.Exec(
		`CREATE INDEX IF NOT EXISTS idx_orders_store_order_trgm ON orders USING gin (store_order_id gin_trgm_ops)`,
	).Error; err != nil {
		return fmt.Errorf("database: trigram index: %w", err)
	}
	return nil
}

// dropLegacySellerStoreOrderIndex removes the old unique index on
// (seller_id, store_order_ref). A StoreOrderID is now a repeatable reference
// label — the same store order can span many items and re-imports, each becoming
// its own order with its own unique InternalCode — so uniqueness lives solely on
// order_items.internal_code. GORM's AutoMigrate never drops an index on its own
// when the struct tag is removed, so we drop it explicitly. Idempotent: guarded by
// HasIndex so it is a no-op once gone (and on fresh databases that never had it).
func dropLegacySellerStoreOrderIndex(db *gorm.DB) error {
	if db.Migrator().HasIndex(&models.Order{}, "idx_seller_store_order") {
		if err := db.Migrator().DropIndex(&models.Order{}, "idx_seller_store_order"); err != nil {
			return fmt.Errorf("database: drop idx_seller_store_order: %w", err)
		}
	}
	return nil
}

// ensureLiveCodeUniqueIndexes rewrites the unique index on `code` for the master
// tables into a PARTIAL unique index that ignores soft-deleted rows
// (`WHERE deleted_at IS NULL`).
//
// GORM's `uniqueIndex` tag creates a plain unique index that spans *all* rows,
// including soft-deleted ones. Because lookups run with the default scope
// (`deleted_at IS NULL`), a soft-deleted material/SKU/seller is invisible to the
// code yet still reserves its `code` in the index — so re-creating or importing
// the same code blows up with a duplicate-key error (SQLSTATE 23505). Making the
// index partial lets a deleted code be reused while still keeping codes unique
// among live rows.
func ensureLiveCodeUniqueIndexes(db *gorm.DB) error {
	// Partial indexes with a WHERE clause are Postgres-specific; the raw SQL below
	// (and pg_indexes) only makes sense there. Tests run on sqlite and never hit
	// this path, but guard anyway so the wrapper stays portable.
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	for _, table := range []string{"materials", "skus", "sellers"} {
		index := "idx_" + table + "_code"
		// Skip when it is already partial so we don't drop/recreate (and briefly
		// lose the uniqueness guarantee) on every boot.
		var partial bool
		if err := db.Raw(
			`SELECT COALESCE(bool_or(indexdef ILIKE '%WHERE (deleted_at IS NULL)%'), false)
			   FROM pg_indexes WHERE indexname = ?`, index,
		).Scan(&partial).Error; err != nil {
			return fmt.Errorf("database: inspect index %s: %w", index, err)
		}
		if partial {
			continue
		}
		// Run DROP and CREATE as SEPARATE Exec calls. The GORM connection uses
		// PrepareStmt (extended protocol), which rejects multiple commands in one
		// prepared statement (SQLSTATE 42601). Two single-statement Execs reach the
		// same end state and work on a fresh database (e.g. first boot on Supabase).
		if err := db.Exec(fmt.Sprintf(`DROP INDEX IF EXISTS %s;`, index)).Error; err != nil {
			return fmt.Errorf("database: drop index %s: %w", index, err)
		}
		if err := db.Exec(fmt.Sprintf(
			`CREATE UNIQUE INDEX %s ON %s (code) WHERE deleted_at IS NULL;`, index, table,
		)).Error; err != nil {
			return fmt.Errorf("database: partial unique index %s: %w", index, err)
		}
	}
	return nil
}
