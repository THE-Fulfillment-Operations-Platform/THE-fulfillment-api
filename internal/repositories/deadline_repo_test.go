package repositories

import (
	"sort"
	"testing"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

// Cảnh báo quá hạn (anh Kiên 19/12): đơn quá N ngày chưa xuất kho, batch trễ =
// giữ phần của đơn quá hạn. Ca biên: đúng N ngày chưa quá, đơn đã xuất kho / huỷ
// không tính, batch có đơn quá hạn thì trễ.
func TestDeadline_OverdueOrdersAndBatches(t *testing.T) {
	checkDeadline(t, newQueueTestDB(t))
}

// Cùng các ca trên Postgres thật (chỉ khi có FFM_PG_TEST_DSN, DB local *_test).
func TestDeadline_OverdueOrdersAndBatchesPostgres(t *testing.T) {
	db := openHandoverPG(t)
	migrateSitePG(t, db)
	checkDeadline(t, db)
}

func checkDeadline(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(&models.ProductionDeadline{}); err != nil {
		t.Fatal(err)
	}
	if db.Dialector.Name() == "postgres" {
		if err := db.Create(&models.Seller{Code: "S1", Name: "S1"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.Material{Code: "M1", Name: "M1"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Giờ xưởng VN; sqlite so chuỗi nên lưu created_at cùng múi giờ với now.
	vn := time.FixedZone("ICT", 7*3600)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, vn)
	day := 24 * time.Hour
	mk := func(code string, age time.Duration, st models.SellerStatus) *models.OrderItem {
		it := seedQueueItem(t, db, code, models.DesignReady)
		if err := db.Model(&models.Order{}).Where("id = ?", it.OrderID).
			Updates(map[string]any{"created_at": now.Add(-age), "seller_status": st}).Error; err != nil {
			t.Fatal(err)
		}
		return it
	}
	prod := models.SellerStatusProduction
	over := mk("A_OVER", 36*time.Hour+time.Second, prod)            // 17/12 23:59:59, N = 2: trễ từ 00:00 18/12
	exact := mk("B_EXACT", 36*time.Hour, prod)                      // 00:00 18/12: hôm nay 19/12 là ngày cuối, sắp trễ
	packed := mk("C_PACKED", 5*day, models.SellerStatusPacked)      // đóng gói chưa xuất: quá
	shipped := mk("D_SHIPPED", 9*day, models.SellerStatusHandedOff) // đã xuất kho: không
	fresh := mk("E_FRESH", time.Hour, prod)                         // mới: không
	cancelled := mk("F_CANCEL", 9*day, prod)                        // huỷ: không
	db.Model(&models.Order{}).Where("id = ?", cancelled.OrderID).Update("cancellation_status", models.CancellationApproved)

	batchItems(t, db, "#B1", over, fresh)  // trễ: giữ đơn quá hạn
	batchItems(t, db, "#B2", exact)        // không
	batchItems(t, db, "#B3", shipped)      // không: đơn đã xuất kho
	b4 := batchItems(t, db, "#B4", packed) // trễ dù batch đã QC
	db.Model(b4).Update("status", models.StatusQCPassed)
	scrOrder := mk("G_SCRAP", 4*day, prod)    // quá hạn, nhưng phần trong #B5 đã huỷ ở QC
	scr := batchItems(t, db, "#B5", scrOrder) // phần đã huỷ ở QC: không
	db.Model(&models.BatchItem{}).Where("batch_id = ?", scr.ID).Update("scrapped_at", now)
	_ = cancelled

	repo := New(db)
	days := models.DeadlineDays{}
	items := func(mode string) []string {
		rows, _, err := repo.OrderItem.List(ItemFilter{Page: Page{Page: 1, PageSize: 50}, Overdue: mode, Deadlines: days, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.InternalCode)
		}
		sort.Strings(out)
		return out
	}
	batches := func() []string {
		rows, _, err := repo.Batch.List(BatchFilter{Page: Page{Page: 1, PageSize: 50}, Overdue: true, Deadlines: days, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.Code)
		}
		sort.Strings(out)
		return out
	}
	same := func(what string, got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %v, muốn %v", what, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: %v, muốn %v", what, got, want)
			}
		}
	}
	same("đơn quá hạn", items(OverdueOnly), "A_OVER", "C_PACKED", "G_SCRAP")
	same("đơn sắp quá hạn", items(DueSoonOnly), "B_EXACT")
	same("batch trễ", batches(), "#B1", "#B4")

	sum, err := repo.Deadline.Summary("", days, now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.OrdersOverdue != 3 || sum.OrdersDueSoon != 1 || sum.BatchesOverdue != 2 {
		t.Fatalf("summary %+v", sum)
	}
	// Tài khoản HN: không batch nào ở HN → 0.
	if s, _ := repo.Deadline.Summary(models.SiteHN, days, now); s.OrdersOverdue != 0 || s.BatchesOverdue != 0 {
		t.Fatalf("HN phải 0: %+v", s)
	}

	// Đặt riêng theo nơi: BG 10 ngày → không đơn BG nào trễ; HN vẫn mặc định 2.
	if err := repo.Deadline.Set(models.SiteBG, 10, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := repo.Deadline.Set(models.SiteBG, 10, nil, now); err != nil { // ghi lại = sửa
		t.Fatal(err)
	}
	days, _ = repo.Deadline.Days()
	if days.For(models.SiteBG) != 10 || days.For(models.SiteHN) != 2 {
		t.Fatalf("days %+v", days)
	}
	same("BG 10 ngày", items(OverdueOnly))
	// Chuyển #B1 sang HN: đơn A_OVER thành đơn HN (2 ngày) → trễ lại.
	db.Model(&models.Batch{}).Where("code = ?", "#B1").Update("production_site", models.SiteHN)
	same("đơn HN 2 ngày", items(OverdueOnly), "A_OVER")
	same("batch trễ theo nơi", batches(), "#B1")
}

// EXPLAIN các câu đếm quá hạn trên Postgres có dữ liệu lớn (200k đơn, phần lớn đã
// xuất kho) + index một phần idx_orders_open_created. In kế hoạch ra log (-v).
func TestDeadline_ExplainPostgres(t *testing.T) {
	db := openHandoverPG(t)
	migrateSitePG(t, db)
	if err := db.AutoMigrate(&models.ProductionDeadline{}); err != nil {
		t.Fatal(err)
	}
	if db.Dialector.Name() == "postgres" {
		if err := db.Create(&models.Seller{Code: "S1", Name: "S1"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.Material{Code: "M1", Name: "M1"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	stmts := []string{
		`INSERT INTO orders (internal_code, store_order_id, seller_id, seller_status, review_status, cancellation_status, created_at, updated_at)
		 SELECT 'O'||g, 'S'||g, 1, CASE WHEN g % 50 = 0 THEN 'PRODUCTION' ELSE 'DELIVERED' END, 'APPROVED', 'NONE',
		        now() - (g || ' minutes')::interval, now() FROM generate_series(1, 200000) g`,
		`INSERT INTO order_items (order_id, internal_code, sku_code, quantity, created_at, updated_at)
		 SELECT id, internal_code||'_1/1', 'SKU', 1, created_at, now() FROM orders`,
		`INSERT INTO batches (code, material_id, status, created_at, updated_at)
		 SELECT '#'||g, 1, 'PENDING', now(), now() FROM generate_series(1, 20000) g`,
		`INSERT INTO batch_items (batch_id, order_item_id, material_id, status, attempt, created_at, updated_at)
		 SELECT 1 + (oi.id % 20000), oi.id, 1, 'PENDING', 1, now(), now() FROM order_items oi`,
		`CREATE INDEX IF NOT EXISTS idx_orders_open_created ON orders (created_at) WHERE deleted_at IS NULL AND seller_status IN ('PRODUCTION', 'PACKED')`,
		`CREATE INDEX IF NOT EXISTS idx_batch_items_live ON batch_items (order_item_id, material_id) WHERE scrapped_at IS NULL AND deleted_at IS NULL`,
		`ANALYZE`,
	}
	for _, s := range stmts {
		if err := db.Exec(s).Error; err != nil {
			t.Fatalf("%s: %v", s[:40], err)
		}
	}
	repo := New(db)
	now := time.Now()
	for _, days := range []models.DeadlineDays{{}, {models.SiteBG: 3, models.SiteHN: 2}} {
		start := time.Now()
		sum, err := repo.Deadline.Summary("", days, now)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("days=%v summary=%+v trong %v", days, sum, time.Since(start))
		c, a := OrderOverdueSQL("orders", days, now)
		var plan []string
		db.Raw("EXPLAIN ANALYZE SELECT count(*) FROM orders WHERE orders.deleted_at IS NULL AND "+c, a...).Scan(&plan)
		for _, l := range plan {
			t.Log(l)
		}
		c, a = BatchOverdueSQL(days, now)
		plan = nil
		db.Raw("EXPLAIN ANALYZE SELECT count(*) FROM batches WHERE batches.deleted_at IS NULL AND "+c, a...).Scan(&plan)
		for _, l := range plan {
			t.Log(l)
		}
	}
}
