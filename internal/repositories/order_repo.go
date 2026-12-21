package repositories

import (
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"the-fulfillment/backend/internal/models"
)

// ---------- Import jobs ----------

type ImportRepository struct{ db *gorm.DB }

func (r *ImportRepository) Create(j *models.ImportJob) error { return r.db.Create(j).Error }
func (r *ImportRepository) Update(j *models.ImportJob) error { return r.db.Save(j).Error }

func (r *ImportRepository) CreateErrors(errs []models.ImportError) error {
	if len(errs) == 0 {
		return nil
	}
	// The columns are varchar(n): one long SKU or a message quoting a long
	// address made the whole insert fail, and with it the import preview
	// ("could not store import errors", anh Kiên's TDN 2511.xlsx, 25/11/2026).
	// Store a clipped copy; the caller keeps the full text for the response.
	rows := make([]models.ImportError, len(errs))
	for i, e := range errs {
		rows[i] = ClipImportError(e)
	}
	return r.db.Create(&rows).Error
}

// ClipImportError cuts each text field of an import error to its column size
// (models.ImportError gorm size tags), counting characters as Postgres does.
func ClipImportError(e models.ImportError) models.ImportError {
	e.StoreOrderID = clipRunes(e.StoreOrderID, 120)
	e.SKU = clipRunes(e.SKU, 48)
	e.Field = clipRunes(e.Field, 60)
	e.ErrorCode = clipRunes(e.ErrorCode, 60)
	e.Message = clipRunes(e.Message, 255)
	e.Suggestion = clipRunes(e.Suggestion, 255)
	return e
}

// clipRunes keeps s within max characters, ending with "…" when it had to cut.
func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

func (r *ImportRepository) FindByID(id uint) (*models.ImportJob, error) {
	var j models.ImportJob
	if err := r.db.Preload("Errors").First(&j, id).Error; err != nil {
		return nil, err
	}
	return &j, nil
}

// FindForCommit loads a job WITHOUT its per-row validation errors. The commit
// path reads the job header and its stored rows and nothing else; a file that
// failed validation on hundreds of rows would otherwise haul every one of those
// error rows across the wire before a single order is created.
func (r *ImportRepository) FindForCommit(id uint) (*models.ImportJob, error) {
	var j models.ImportJob
	if err := r.db.First(&j, id).Error; err != nil {
		return nil, err
	}
	return &j, nil
}

// MarkCommitted records the outcome of a commit by writing only the two columns
// that changed. Update/Save would write the whole row, and an import job's row
// carries RawRows — the JSONB copy of every line of the uploaded file — so
// saving the struct means shipping the entire file back to the database just to
// change a status word.
func (r *ImportRepository) MarkCommitted(id uint, createdCount int) error {
	return r.db.Model(&models.ImportJob{}).Where("id = ?", id).
		Updates(map[string]any{
			"status":        models.ImportCommitted,
			"created_count": createdCount,
		}).Error
}

func (r *ImportRepository) List(p Page) ([]models.ImportJob, int64, error) {
	var rows []models.ImportJob
	var total int64
	r.db.Model(&models.ImportJob{}).Count(&total)
	err := r.db.Order("id desc").Limit(p.PageSize).Offset(p.Offset()).Find(&rows).Error
	return rows, total, err
}

// ---------- Orders ----------

// OrderFilter captures the list filters from the wireframe (store, sku, status,
// batch, date range).
type OrderFilter struct {
	Page
	// Site: nơi sản xuất của tài khoản bị giới hạn (handler ép từ quyền truy cập,
	// không lấy từ URL) — chỉ còn đơn có phần trong batch của nơi đó. Rỗng = mọi nơi.
	Site string
	// ProductionSite: ô lọc Nơi SX của đơn (?production_site=BG|HN|SPLIT, nơi suy
	// từ batch — OrderSiteFilterSQL). AND với Site, không nới được Site. Rỗng = mọi nơi.
	ProductionSite string
	// WithSite: điền Order.ProductionSite(s) cho trang (một câu lệnh gộp nữa).
	WithSite           bool
	SellerID           *uint
	StoreID            *uint
	SKUCode            string
	SellerStatus       string
	ReviewStatus       string   // exact review_status match
	ReviewStatuses     []string // review_status IN (...) — used by the review queue
	CancellationStatus string
	// CancellationStatuses is the IN (...) form — the settled-cancellation list asks
	// for "approved OR seller-cancelled OR refused" in one query.
	CancellationStatuses []string
	// CancelBillable narrows to cancellations that are (or are not) still charged.
	// nil = don't care. This is the "đơn huỷ nhưng vẫn phải tính tiền" work list.
	CancelBillable *bool
	StoreOrderID   string
	// Khoảng ngày tạo đơn (orders.created_at). DateFrom: >=. Cận trên có hai kiểu:
	//   - DateBefore: < (nửa mở [from, before)) — ?date_to của /api/orders và nút
	//     Xuất Excel hành trình: web gửi ĐẦU phút / ĐẦU ngày KẾ TIẾP theo giờ máy,
	//     nên mốc 00:00 ngày kế không bị đếm hai ngày, giây 59,x của phút cuối
	//     không bị bỏ.
	//   - DateTo: <= — Open API (created_to ngày trơn đã tự lùi 1 ns) và màn
	//     seller, giữ nguyên như trước.
	DateFrom   *time.Time
	DateTo     *time.Time
	DateBefore *time.Time

	// Customer-support lookup fields. Search is the single-box form used by the CS
	// screen: one term matched against every identifier a customer might quote —
	// store order id, our internal code, tracking number, recipient name, phone or
	// email. The narrower fields exist for when the operator knows WHICH of those
	// they are holding and wants an unambiguous result.
	Search         string
	InternalCode   string
	TrackingNumber string
	ShippingName   string
	ShippingPhone  string
	// TrackingStatus filters by the parcel state, e.g. "the CS queue of orders
	// still without a tracking number" (TrackingStatus=NONE).
	TrackingStatus string
	// HasTracking narrows to orders that do (true) or do not (false) carry a
	// tracking number yet. nil = don't care.
	HasTracking *bool
	// HandedOver splits the two halves of an order's life: false = still the
	// factory's, true = already sent to the carrier. The journey screen lists
	// exactly HandedOver=true. nil = don't care.
	HandedOver *bool
	// HandedOverFrom/To bound the factory-exit moment (orders.handed_over_at) —
	// the journey screen's "xuất xưởng theo ngày" filter. Half-open [from, to):
	// the client sends the start of the day AFTER the last selected day, so no
	// midnight-boundary row is counted twice or dropped.
	HandedOverFrom *time.Time
	HandedOverTo   *time.Time
}

type OrderRepository struct{ db *gorm.DB }

func (r *OrderRepository) Create(o *models.Order) error { return r.db.Create(o).Error }
func (r *OrderRepository) Update(o *models.Order) error { return r.db.Save(o).Error }

// SoftDelete soft-deletes an order (sets deleted_at). GORM's default scope hides
// it from every subsequent query; linked rows are preserved.
func (r *OrderRepository) SoftDelete(id uint) error {
	return r.db.Delete(&models.Order{}, id).Error
}

// SoftDeleteMany is SoftDelete for a set of orders, in one statement.
func (r *OrderRepository) SoftDeleteMany(ids []uint) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.Where("id IN ?", ids).Delete(&models.Order{}).Error
}

// FindByIDsForDelete loads what a bulk delete needs to judge each order: its
// items and their (live) batch rows — the inputs of orderInProduction.
func (r *OrderRepository) FindByIDsForDelete(ids []uint) ([]models.Order, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var orders []models.Order
	err := r.db.
		Preload("Items").
		Preload("Items.BatchItems").
		Where("id IN ?", ids).
		Find(&orders).Error
	return orders, err
}

// UpdateTracking writes only the tracking columns (plus updated_at) so it can't
// clobber concurrent edits to unrelated order fields.
func (r *OrderRepository) UpdateTracking(id uint, fields map[string]interface{}) error {
	return r.db.Model(&models.Order{}).Where("id = ?", id).Updates(fields).Error
}

// NextDailySeq atomically allocates the next per-day order sequence
// ("STT trong ngày") for the given business calendar day (YYYY-MM-DD). It upserts
// the daily_counters row and returns the new sequence in a single statement, so
// any number of concurrent order creations each receive a distinct, monotonically
// increasing number without a separate lock round-trip. MUST be called on the
// transaction handle (repositories.New(tx).Order) so the allocation commits with
// the order. Works on both Postgres and the sqlite test engine (both support
// INSERT ... ON CONFLICT DO UPDATE ... RETURNING).
func (r *OrderRepository) NextDailySeq(scopeDate string, now time.Time) (int, error) {
	last, err := r.ReserveDailySeq(scopeDate, 1, now)
	return last, err
}

// ReserveDailySeq allocates a BLOCK of n consecutive per-day sequences in one
// statement and returns the LAST one, so the caller owns [last-n+1 … last]. An
// import of a thousand orders reserves once instead of paying a round-trip per
// order, and the single UPDATE keeps the allocation just as race-safe: two
// concurrent imports get disjoint blocks.
func (r *OrderRepository) ReserveDailySeq(scopeDate string, n int, now time.Time) (int, error) {
	if n < 1 {
		n = 1
	}
	var seq int
	err := r.db.Raw(
		`INSERT INTO daily_counters (scope_date, seq, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (scope_date) DO UPDATE SET seq = daily_counters.seq + ?, updated_at = ?
		 RETURNING seq`,
		scopeDate, n, now, n, now,
	).Scan(&seq).Error
	return seq, err
}

// CreateMany inserts orders in batches — one statement per batch instead of one
// per order. IDs are filled in on the passed slice.
func (r *OrderRepository) CreateMany(rows []models.Order, batchSize int) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.CreateInBatches(rows, batchSize).Error
}

func (r *OrderRepository) FindByID(id uint) (*models.Order, error) {
	var o models.Order
	err := r.db.
		Preload("Seller").
		Preload("Items", func(db *gorm.DB) *gorm.DB { return db.Order("order_items.line_no asc") }).
		Preload("Items.SKU").
		Preload("Items.BatchItems.Batch").
		Preload("Items.BatchItems.Material").
		First(&o, id).Error
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// OwnerSellerID returns just the order's seller, for endpoints whose only use of
// the order row is an ownership check. FindByID would answer the same question
// but drags six preloads (seller, items, SKUs, batch items, materials) along with
// it — six extra round trips to decide one integer comparison.
// Returns found=false for a missing order, so callers answer 404 instead of
// comparing against a zero seller id that no real order has.
func (r *OrderRepository) OwnerSellerID(id uint) (sellerID uint, found bool, err error) {
	var out []uint
	if err = r.db.Model(&models.Order{}).Where("id = ?", id).Pluck("seller_id", &out).Error; err != nil {
		return 0, false, err
	}
	if len(out) == 0 {
		return 0, false, nil
	}
	return out[0], true, nil
}

// StampHandedOverAt records the factory-exit moment, once: only a NULL
// handed_over_at is written, so a replayed carrier scan or a second handoff can
// never move the original date. Callers that already hold the row inside a
// transaction set the struct field instead; this is for the column-scoped paths
// (the tracking sync) that must not clobber concurrent edits.
func (r *OrderRepository) StampHandedOverAt(orderID uint, at time.Time) error {
	return r.db.Model(&models.Order{}).
		Where("id = ? AND handed_over_at IS NULL", orderID).
		Update("handed_over_at", at).Error
}

// OrderCodeRef is the light projection the tracking-import matcher works on:
// just enough to identify an order, show it to the operator and decide
// assign / overwrite. Loading full orders (six preloads each) for a
// thousand-row file would answer the same questions a hundred times slower.
type OrderCodeRef struct {
	ID               uint                `json:"id"`
	InternalCode     string              `json:"internal_code"`
	StoreOrderID     string              `json:"store_order_id"`
	ShippingName     string              `json:"shipping_name"`
	TrackingNumber   string              `json:"tracking_number"`
	ExternalLabelURL string              `json:"external_label_url"`
	SellerStatus     models.SellerStatus `json:"seller_status"`
	HandedOverAt     *time.Time          `json:"handed_over_at"`
	// The order's "Đơn vị gửi" — the label import compares a "Dịch vụ gửi" cell
	// against it (assign / overwrite a stated one / unchanged).
	ShippingChannelID       *uint `json:"shipping_channel_id"`
	ShippingChannelExplicit bool  `json:"shipping_channel_explicit"`
}

const orderCodeRefColumns = "orders.id, orders.internal_code, orders.store_order_id, " +
	"orders.shipping_name, orders.tracking_number, orders.external_label_url, orders.seller_status, orders.handed_over_at, " +
	"orders.shipping_channel_id, orders.shipping_channel_explicit"

func (r *OrderRepository) refsWhere(cond string, args ...interface{}) ([]OrderCodeRef, error) {
	var rows []OrderCodeRef
	err := r.db.Model(&models.Order{}).Select(orderCodeRefColumns).
		Where(cond, args...).Find(&rows).Error
	return rows, err
}

// RefsByInternalCodes / RefsByStoreOrderIDs / RefsByTrackingNumbers bulk-resolve
// the identifiers a tracking file may quote — one query per identifier kind for
// the whole file instead of a probe per row.
func (r *OrderRepository) RefsByInternalCodes(codes []string) ([]OrderCodeRef, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	return r.refsWhere("orders.internal_code IN ?", codes)
}

func (r *OrderRepository) RefsByStoreOrderIDs(ids []string) ([]OrderCodeRef, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return r.refsWhere("orders.store_order_id IN ?", ids)
}

func (r *OrderRepository) RefsByTrackingNumbers(numbers []string) ([]OrderCodeRef, error) {
	if len(numbers) == 0 {
		return nil, nil
	}
	return r.refsWhere("orders.tracking_number IN ?", numbers)
}

// HandedOverWithoutTracking lists the orders that left the factory in
// [from, to) and still carry no tracking number — the work list an uploaded
// tracking file is supposed to cover. Returns up to limit refs (newest first)
// plus the exact total, so the caller can say "N missing" even when the list
// itself is capped.
func (r *OrderRepository) HandedOverWithoutTracking(from, to *time.Time, limit int) ([]OrderCodeRef, int64, error) {
	scoped := func() *gorm.DB {
		q := r.db.Model(&models.Order{}).
			Where("orders.seller_status IN ?", models.HandedOverStatuses).
			Where("orders.tracking_number = ''")
		if from != nil {
			q = q.Where("orders.handed_over_at >= ?", *from)
		}
		if to != nil {
			q = q.Where("orders.handed_over_at < ?", *to)
		}
		return q
	}
	var total int64
	if err := scoped().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []OrderCodeRef
	err := scoped().Select(orderCodeRefColumns).
		Order("orders.id desc").Limit(limit).Find(&rows).Error
	return rows, total, err
}

// IDByInternalCode resolves an order's internal (scan) code to its id — the ship
// station reads a QR, not a database id. Exact match on purpose: internal codes
// are system-generated and unique, so anything fuzzier only invites shipping the
// wrong order. Returns found=false when no order carries the code.
func (r *OrderRepository) IDByInternalCode(code string) (id uint, found bool, err error) {
	var out []uint
	if err = r.db.Model(&models.Order{}).Where("internal_code = ?", code).Pluck("id", &out).Error; err != nil {
		return 0, false, err
	}
	if len(out) == 0 {
		return 0, false, nil
	}
	return out[0], true, nil
}

// FindByIDsForReview loads several orders with only their line items preloaded
// (no Seller / SKU / batch-item preloads). The bulk review path needs just the
// order + item columns its validation reads, so it skips the heavy per-order
// FindByID preload chain: one query for the orders, one for their items — instead
// of ~6 queries per order.
func (r *OrderRepository) FindByIDsForReview(ids []uint) ([]models.Order, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var orders []models.Order
	err := r.db.
		Preload("Items", func(db *gorm.DB) *gorm.DB { return db.Order("order_items.line_no asc") }).
		Where("id IN ?", ids).
		Find(&orders).Error
	return orders, err
}

// reviewApprovable is the guard shared by the bulk-approve UPDATE and the
// history INSERT…SELECT that runs alongside it: only orders still pending
// review / needing correction may be approved. Both statements applying the
// identical predicate is what keeps the two in step when a concurrent writer
// decides some of the orders in between.
func reviewApprovable(db *gorm.DB, ids []uint) *gorm.DB {
	return db.Model(&models.Order{}).
		Where("id IN ? AND review_status IN ?", ids,
			[]string{string(models.ReviewPending), string(models.ReviewNeedsFix)})
}

// ReviewApprovableSource selects (entity_id, from_status) for every order in ids
// that bulk-approve is still allowed to approve. It feeds
// StatusHistoryRepository.RecordEntityTransition, which turns it into history
// rows inside the database — so approving 1000 orders never ships 1000 rows over
// the wire. Must run BEFORE BulkSetReviewApproved, while from_status is still
// the pre-approval value.
func (r *OrderRepository) ReviewApprovableSource(ids []uint) *gorm.DB {
	return reviewApprovable(r.db, ids).Select("id AS entity_id, review_status AS from_status")
}

// BulkSetReviewApproved flips several orders to APPROVED in a single UPDATE,
// stamping the reviewer, note and timestamp. The review_status guard makes it
// safe under concurrency: only orders still pending review / needing correction
// are changed, so a race that already decided an order can't be clobbered.
func (r *OrderRepository) BulkSetReviewApproved(ids []uint, reviewerID *uint, note string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	return reviewApprovable(r.db, ids).
		Updates(map[string]interface{}{
			"review_status":  models.ReviewApproved,
			"reviewed_by_id": reviewerID,
			"reviewed_at":    at,
			"review_note":    note,
		}).Error
}

func (r *OrderRepository) FindBySellerAndStoreOrder(sellerID uint, storeOrderID string) (*models.Order, error) {
	var o models.Order
	err := r.db.Where("seller_id = ? AND store_order_id = ?", sellerID, storeOrderID).First(&o).Error
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// IDByAPIRef finds the live order a seller's system already created under this
// order id through the open API. found=false means it has not been sent before.
func (r *OrderRepository) IDByAPIRef(sellerID uint, ref string) (id uint, found bool, err error) {
	var out []uint
	err = r.db.Model(&models.Order{}).
		Where("seller_id = ? AND api_ref = ?", sellerID, ref).
		Limit(1).Pluck("id", &out).Error
	if err != nil || len(out) == 0 {
		return 0, false, err
	}
	return out[0], true, nil
}

// FindForOpenAPI loads one of the seller's orders by whatever the caller holds:
// the order id their system sent, our internal code, or the store order id of an
// order that came in by file. Checked in that order of trust; when a store order
// id repeats, the newest order wins. Seller-scoped in the query itself, so an
// id belonging to another seller is simply not found.
//
// Lean on purpose: items and their SKUs only — the open API shows no batch or
// QC detail, so FindByID's production preloads would be wasted round trips.
func (r *OrderRepository) FindForOpenAPI(sellerID uint, ref string) (*models.Order, error) {
	var rows []models.Order
	err := r.db.
		Preload("Items", func(db *gorm.DB) *gorm.DB { return db.Order("order_items.line_no asc") }).
		Preload("Items.SKU").
		Where("seller_id = ? AND (api_ref = ? OR internal_code = ? OR store_order_id = ?)", sellerID, ref, ref, ref).
		Clauses(clause.OrderBy{Expression: clause.Expr{
			SQL:                "CASE WHEN api_ref = ? THEN 0 WHEN internal_code = ? THEN 1 ELSE 2 END, id DESC",
			Vars:               []interface{}{ref, ref},
			WithoutParentheses: true,
		}}).
		Limit(1).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	return &rows[0], nil
}

// ListForOpenAPI pages a seller's orders for the open API, items and SKUs
// preloaded (the list returns the same shape as a single order).
func (r *OrderRepository) ListForOpenAPI(f OrderFilter) ([]models.Order, int64, error) {
	var rows []models.Order
	var total int64
	if err := r.baseQuery(f).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err := r.baseQuery(f).
		Preload("Items", func(db *gorm.DB) *gorm.DB { return db.Order("order_items.line_no asc") }).
		Preload("Items.SKU").
		Order("orders.id desc").
		Limit(f.PageSize).Offset(f.Offset()).Find(&rows).Error
	return rows, total, err
}

// ExistingStoreOrderIDs returns which of the given store order ids already have
// at least one (non-deleted) order for the seller. One query for the whole
// import file, replacing a per-row FindBySellerAndStoreOrder probe.
func (r *OrderRepository) ExistingStoreOrderIDs(sellerID uint, storeOrderIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(storeOrderIDs) == 0 {
		return out, nil
	}
	var ids []string
	err := r.db.Model(&models.Order{}).
		Distinct("store_order_id").
		Where("seller_id = ? AND store_order_id IN ?", sellerID, storeOrderIDs).
		Pluck("store_order_id", &ids).Error
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// UpdateSellerStatusIf atomically advances an order's seller status, but only
// when it still holds the expected current value. The WHERE guard makes the
// transition race-safe: two concurrent workers can't both apply it, and a
// concurrent full-row Save can't be silently overwritten.
func (r *OrderRepository) UpdateSellerStatusIf(orderID uint, from, to models.SellerStatus) (bool, error) {
	res := r.db.Model(&models.Order{}).
		Where("id = ? AND seller_status = ?", orderID, from).
		Update("seller_status", to)
	return res.RowsAffected > 0, res.Error
}

// StoreOrderDupKey builds the lookup key used by DuplicateStoreOrderIDs.
func StoreOrderDupKey(sellerID uint, storeOrderID string) string {
	return fmt.Sprintf("%d|%s", sellerID, storeOrderID)
}

// DuplicateStoreOrderIDs returns the set of (seller_id, store_order_id) pairs —
// keyed via StoreOrderDupKey — that map to MORE THAN ONE order, restricted to the
// given store order ids. It counts across all (non-deleted) orders, not just a
// single page, so the "duplicate" flag is stable regardless of pagination. A store
// order id used by only one order (however many items) is not returned.
func (r *OrderRepository) DuplicateStoreOrderIDs(storeOrderIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(storeOrderIDs) == 0 {
		return out, nil
	}
	type dupRow struct {
		SellerID     uint
		StoreOrderID string
	}
	var rows []dupRow
	err := r.db.Model(&models.Order{}).
		Select("seller_id, store_order_id").
		Where("store_order_id IN ?", storeOrderIDs).
		Group("seller_id, store_order_id").
		Having("COUNT(*) > 1").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[StoreOrderDupKey(row.SellerID, row.StoreOrderID)] = true
	}
	return out, nil
}

func (r *OrderRepository) baseQuery(f OrderFilter) *gorm.DB {
	q := r.db.Model(&models.Order{})
	if f.Site != "" {
		q = q.Where(orderOnSiteSQL("orders.id"), f.Site)
	}
	if cond, args, ok := OrderSiteFilterSQL("orders.id", f.ProductionSite); ok {
		q = q.Where(cond, args...)
	}
	if f.SellerID != nil {
		q = q.Where("orders.seller_id = ?", *f.SellerID)
	}
	if f.StoreID != nil {
		q = q.Where("orders.store_id = ?", *f.StoreID)
	}
	if f.SellerStatus != "" {
		q = q.Where("orders.seller_status = ?", f.SellerStatus)
	}
	if f.ReviewStatus != "" {
		q = q.Where("orders.review_status = ?", f.ReviewStatus)
	}
	if len(f.ReviewStatuses) > 0 {
		q = q.Where("orders.review_status IN ?", f.ReviewStatuses)
	}
	if f.CancellationStatus != "" {
		q = q.Where("orders.cancellation_status = ?", f.CancellationStatus)
	}
	if len(f.CancellationStatuses) > 0 {
		q = q.Where("orders.cancellation_status IN ?", f.CancellationStatuses)
	}
	if f.CancelBillable != nil {
		q = q.Where("orders.cancel_billable = ?", *f.CancelBillable)
	}
	if f.StoreOrderID != "" {
		q = whereContains(q, "orders.store_order_id", f.StoreOrderID)
	}
	if f.InternalCode != "" {
		q = whereContains(q, "orders.internal_code", f.InternalCode)
	}
	if f.TrackingNumber != "" {
		q = whereContains(q, "orders.tracking_number", f.TrackingNumber)
	}
	if f.ShippingName != "" {
		q = whereContains(q, "orders.shipping_name", f.ShippingName)
	}
	if f.ShippingPhone != "" {
		q = whereContains(q, "orders.shipping_phone", f.ShippingPhone)
	}
	if f.TrackingStatus != "" {
		q = q.Where("orders.tracking_status = ?", f.TrackingStatus)
	}
	if f.HasTracking != nil {
		if *f.HasTracking {
			q = q.Where("orders.tracking_number <> ''")
		} else {
			q = q.Where("orders.tracking_number = ''")
		}
	}
	if f.HandedOver != nil {
		if *f.HandedOver {
			q = q.Where("orders.seller_status IN ?", models.HandedOverStatuses)
		} else {
			q = q.Where("orders.seller_status NOT IN ?", models.HandedOverStatuses)
		}
	}
	if f.HandedOverFrom != nil {
		q = q.Where("orders.handed_over_at >= ?", *f.HandedOverFrom)
	}
	if f.HandedOverTo != nil {
		q = q.Where("orders.handed_over_at < ?", *f.HandedOverTo)
	}
	// The single-box customer-support search. Everything here is something a
	// customer can quote down the phone, so one term has to try them all — the
	// operator should not need to know in advance whether they were handed a store
	// order id, our code, a tracking number, a name or a phone number.
	if s := strings.ToLower(strings.TrimSpace(f.Search)); s != "" {
		like := "%" + s + "%"
		cols := []string{
			"orders.store_order_id", "orders.internal_code", "orders.tracking_number",
			"orders.shipping_name", "orders.shipping_phone",
		}
		var sb strings.Builder
		args := make([]interface{}, 0, len(cols))
		for i, col := range cols {
			if i > 0 {
				sb.WriteString(" OR ")
			}
			sb.WriteString("LOWER(" + col + ") LIKE ?")
			args = append(args, like)
		}
		q = q.Where("("+sb.String()+")", args...)
	}
	if f.DateFrom != nil {
		q = q.Where("orders.created_at >= ?", *f.DateFrom)
	}
	if f.DateTo != nil {
		q = q.Where("orders.created_at <= ?", *f.DateTo)
	}
	if f.DateBefore != nil {
		q = q.Where("orders.created_at < ?", *f.DateBefore)
	}
	if f.SKUCode != "" {
		q = q.Where("orders.id IN (?)",
			r.db.Model(&models.OrderItem{}).Select("order_id").Where("sku_code = ? OR sku_id IN (SELECT id FROM skus WHERE code = ? AND deleted_at IS NULL)", f.SKUCode, f.SKUCode))
	}
	return q
}

// whereContains adds a case-insensitive "contains" filter.
//
// LOWER(col) LIKE lower-pattern rather than Postgres' ILIKE: the same predicate
// then runs unchanged on the sqlite engine the tests use. Neither form can use a
// plain btree index on a leading-wildcard search anyway, so nothing is lost.
func whereContains(q *gorm.DB, column, value string) *gorm.DB {
	value = strings.TrimSpace(value)
	if value == "" {
		return q
	}
	return q.Where("LOWER("+column+") LIKE ?", "%"+strings.ToLower(value)+"%")
}

// likeEscaper makes %, _ and the escape character itself literal in a LIKE
// pattern used with ESCAPE '\'.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// likeContainsPattern is the "contains" pattern for LOWER(col) LIKE ? ESCAPE '\':
// lower-cased, wildcards escaped, wrapped in %…%. Typing "a_b" must find the code
// A_B, not every A?B. ESCAPE '\' is spelled out because SQLite (the tests) has no
// default escape character; on Postgres it is the default anyway.
func likeContainsPattern(value string) string {
	return "%" + likeEscaper.Replace(strings.ToLower(value)) + "%"
}

func (r *OrderRepository) List(f OrderFilter) ([]models.Order, int64, error) {
	var rows []models.Order
	var total int64
	r.baseQuery(f).Count(&total)
	err := r.baseQuery(f).
		Preload("Seller").
		Preload("Items").
		Order("orders.id desc").
		Limit(f.PageSize).Offset(f.Offset()).Find(&rows).Error
	return rows, total, err
}

// ListAllCapped is List without paging, for exports: every order matching f, in
// the list's own order (newest first), with the same preloads. total is the
// exact match count; rows is left nil when total exceeds limit, so a too-wide
// filter costs one COUNT instead of loading thousands of orders only to refuse
// them. f.Page is ignored.
func (r *OrderRepository) ListAllCapped(f OrderFilter, limit int) ([]models.Order, int64, error) {
	var total int64
	if err := r.baseQuery(f).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if total > int64(limit) {
		return nil, total, nil
	}
	var rows []models.Order
	// limit+1: an order created between the COUNT and this SELECT still cannot
	// push the file past the cap unnoticed — the caller sees len(rows) > limit.
	err := r.baseQuery(f).
		Preload("Seller").
		Preload("Items").
		Order("orders.id desc").
		Limit(limit + 1).Find(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	if int64(len(rows)) > total {
		total = int64(len(rows))
	}
	return rows, total, nil
}

// InProductionIDs returns, for the given orders, the set that already has work in
// flight: any live line item past PENDING or scheduled into a batch.
//
// The cancellation rules turn on exactly this fact ("chưa sản xuất → huỷ tự do,
// đã sản xuất → chờ duyệt"), and a list screen must answer it for a whole page of
// orders at once. Deriving it from preloaded associations would mean pulling every
// item's batch parts into memory per page; one grouped query over the two tables
// answers it for all of them. Cancelled lines are excluded — they are history, not
// work in flight.
func (r *OrderRepository) InProductionIDs(orderIDs []uint) (map[uint]bool, error) {
	out := make(map[uint]bool, len(orderIDs))
	if len(orderIDs) == 0 {
		return out, nil
	}
	var ids []uint
	err := r.db.Model(&models.OrderItem{}).
		Distinct("order_items.order_id").
		Joins("LEFT JOIN batch_items ON batch_items.order_item_id = order_items.id AND batch_items.deleted_at IS NULL").
		Where("order_items.order_id IN ?", orderIDs).
		Where("order_items.cancellation_status NOT IN ?",
			[]models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}).
		Where("order_items.internal_status <> ? OR batch_items.id IS NOT NULL", models.StatusPending).
		Pluck("order_items.order_id", &ids).Error
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// ---------- Order items ----------

// ItemFilter captures item-view filters (store, sku, status, batch, date).
type ItemFilter struct {
	Page
	// Site: nơi sản xuất của tài khoản bị giới hạn (handler ép từ quyền truy cập,
	// không lấy từ URL) — chỉ còn sản phẩm có phần trong batch của nơi đó. Rỗng = mọi nơi.
	Site string
	// ProductionSite: ô lọc Nơi SX theo nơi của ĐƠN cha (?production_site=BG|HN|SPLIT,
	// OrderSiteFilterSQL): lọc "Tách 2 nơi" ra đủ mọi sản phẩm của đơn tách. AND với
	// Site, không nới được Site. Rỗng = mọi nơi.
	ProductionSite string
	// WithSite: điền Order.ProductionSite(s) cho đơn của các dòng (một câu lệnh gộp).
	WithSite bool
	SellerID *uint
	// SellerIDs is the multi-select seller box: items of orders of ANY of these
	// sellers. Set together with SellerID, both apply (AND), so a fixed SellerID can
	// never be widened by the list.
	SellerIDs      []uint
	StoreID        *uint
	StoreOrderID   string // partial, case-insensitive match on the parent order's store order id
	SKUCode        string // partial, case-insensitive match on the line's SKU code; % and _ literal (see baseQuery)
	InternalCode   string // partial, case-insensitive match on the item's internal (QR) code
	Search         string // partial, case-insensitive match on the item's code, SKU, the order's internal code or store order id (one search box)
	HasDesignFile  bool   // only items that already have a front or back design file (design-download pick-list)
	InternalStatus string
	// InternalStatuses is the multi-select status box (?status=A,B): tokens ORed
	// together — a real internal status (QC_PASSED keeps its "still in the workshop"
	// meaning, see below), or FILES_READY / FILES_MISSING / PACKED / HANDED_OVER
	// (see status_filter.go). Set together with InternalStatus, both apply (AND).
	InternalStatuses []string
	// HandedOver keeps only items whose order has left the workshop: handed to
	// THE, shipped or delivered. It is the "Đã bàn giao" badge on the order
	// list, which reads the order's seller status, not the item's internal
	// status — a handed-off item still sits at QC_PASSED internally.
	HandedOver bool
	Packed     bool // nhóm chip "Đã đóng gói" (seller_status PACKED)
	// Files tách "Chờ xử lý" của sản phẩm đúng như màn Batch tách batch (BatchFilter.
	// Files): "ready" = PENDING và đã có file SX (itemFilesReadyCond) — chip "Đã có
	// file SX"; "missing" = mọi sản phẩm PENDING còn lại. Giá trị khác = không lọc.
	// Tự kèm điều kiện PENDING, nên gửi cùng hay không cùng status=PENDING đều như nhau.
	Files string
	// ExternalLabel lọc theo label ngoài (orders.external_label_url, link "Link
	// label" của file import): "yes" = đơn đã up label, "no" = chưa. Giá trị khác =
	// không lọc. Anh Kiên 30/11: "lọc được đơn nào mà A đã up label chưa".
	ExternalLabel string
	// Channel lọc theo "Đơn vị gửi" của đơn (?channel=<id>|unknown).
	Channel ChannelFilter
	// WithFilesReady điền OrderItem.ProductionFilesReady cho các dòng của trang (1
	// câu lệnh nữa tới DB). Chỉ màn Đơn hàng/Sản phẩm bật (?with_files=1).
	WithFilesReady bool
	DesignStatus   string
	ReviewStatus   string // exact match on the parent order's review_status
	// BatchID lọc theo id NỘI BỘ của batch (?batch_id=1909). Giữ cho tương thích;
	// màn Đơn hàng chỉ gửi nó khi người dùng gõ rõ "id 1909" vào ô Batch ID.
	BatchID *uint
	// BatchCode lọc theo MÃ batch người dùng thấy (?batch=#102909 hoặc 102909):
	// khớp đúng mã, có/không dấu #, không phân biệt hoa thường (batch_code_match.go).
	BatchCode      string
	MaterialID     *uint  // items whose SKU includes this material (design queue "gom theo NVL")
	IDs            []uint // restrict to specific item ids (e.g. selected rows for a ZIP export)
	NeedsDesign    bool   // design queue: design not ready
	ReviewApproved bool   // only items whose order review_status = APPROVED
	// IncludeCancelled keeps cancelled lines in the result. Off everywhere work is
	// listed; on when the caller is deliberately looking at history (the order list
	// filtered to "Đã huỷ"), which would otherwise come back empty.
	IncludeCancelled bool
	// Khoảng ngày tạo sản phẩm (order_items.created_at), NỬA MỞ [DateFrom,
	// DateBefore): >= và <. ?date_to của /api/items (và nút Xuất theo mẫu import)
	// là cận trên LOẠI TRỪ — web gửi đầu phút / đầu ngày KẾ TIẾP (utils/dateRange
	// apiInstantBefore).
	DateFrom   *time.Time
	DateBefore *time.Time
	// Khoảng ĐƠN XUẤT KHO (orders.handed_over_at — mốc đơn rời xưởng sang THE, đóng
	// một lần, xoá khi THE huỷ label trả đơn về xưởng), NỬA MỞ [HandedOverFrom,
	// HandedOverBefore). Ô "Đã xuất kho" ở Tổng quan (anh Kiên 02/12) đếm và mở màn
	// Đơn hàng bằng đúng cặp này (?handed_over_from / ?handed_over_to). Đơn chưa
	// xuất kho (NULL) không bao giờ khớp. Dòng đã huỷ vẫn bị bỏ như mọi lọc khác.
	HandedOverFrom   *time.Time
	HandedOverBefore *time.Time
	// Server-side sort. SortBy is whitelisted (see itemOrderClause); anything else
	// falls back to the stable default (newest first). SortDir is asc|desc.
	SortBy  string
	SortDir string

	// WithSKUMaterials adds the SKU → materials chain (3 extra round trips).
	//
	// Off by default because only the design queue reads it: that screen groups the
	// queue by NVL from the SKU's bill of materials. The Orders/Items screen renders
	// nothing from `sku`, so loading it there paid for three queries per request and
	// threw the rows away — on a DB one internet hop away, that is most of the wait.
	//
	// A flag rather than two copies of this method: the filter/sort logic below is
	// long and having it drift between a "lean" and a "full" variant is a worse bug
	// than one boolean.
	WithSKUMaterials bool
	// Warranty narrows the list by warranty state (the "Bảo hành" filter):
	//   "eligible" — orders the VIEWER can press Bảo hành on now (WarrantyEligible =
	//                WarrantyPolicy.PressableScope(role): role, eligibility, no open BH in chain),
	//   "child"    — warranty orders themselves (warranty_seq > 0, the -BH1 ones),
	//   "root"     — orders that have been warrantied before: at least one warranty
	//                order names them as root or parent, i.e. exactly where the "Đã BH ×N"
	//                badge shows (WarrantyRepository.Counts > 0). A warranty order that
	//                itself got a further BH therefore counts too.
	// "" = no filter. WarrantyEligible is the policy condition and is injected by
	// itemFilterFrom (repositories cannot import services); "eligible" without it
	// matches nothing rather than everything.
	Warranty         string
	WarrantyEligible func(*gorm.DB) *gorm.DB

	// WithSeller adds the parent order's seller (1 extra round trip). Only screens
	// that print the seller's name need it.
	WithSeller bool

	// Overdue: lọc quá hạn (OverdueOnly | DueSoonOnly, deadline_repo.go) theo
	// Deadlines tại thời điểm Now. Rỗng = không lọc.
	Overdue   string
	Deadlines models.DeadlineDays
	Now       time.Time
	// Finishing: FinishingAtCut | FinishingTransferred (finishing_repo.go), rỗng = không lọc.
	Finishing string
}

// itemOrderClause maps a whitelisted sort key + direction to a safe SQL ORDER BY.
// Every branch appends a deterministic tiebreaker so pagination stays stable when
// the primary key has duplicates (e.g. many items share a SKU). Unknown keys fall
// back to newest-first — this is the only place item sort SQL is built, so a
// client-supplied value can never inject into the query.
// itemOrderClause builds the ORDER BY for the item list.
//
// Every branch tie-breaks on (line_no ASC, id ASC), NOT on id DESC: the rows of
// one order are its lines 1/3, 2/3, 3/3 and must read in that order whichever
// column the user sorts by. Tie-breaking on id DESC printed them backwards
// (3/3, 2/3, 1/3), which reads as broken numbering even though the data is fine.
func itemOrderClause(sortBy, sortDir string) string {
	dir := "DESC"
	if strings.EqualFold(sortDir, "asc") {
		dir = "ASC"
	}
	// Lines within an order: always ascending, and last in the key so it only ever
	// breaks ties.
	const lines = ", order_items.line_no ASC, order_items.id ASC"
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "sku", "sku_code":
		return "order_items.sku_code " + dir + lines
	case "quantity", "qty":
		return "order_items.quantity " + dir + lines
	case "created_at", "date":
		return "order_items.created_at " + dir + lines
	case "stt", "daily_seq":
		return "orders.order_date " + dir + ", orders.daily_seq " + dir + lines
	case "internal_code":
		return "order_items.internal_code " + dir + lines
	case "batch", "batch_code":
		// An item can belong to several material batches. MIN(code) gives it one
		// stable grouping key; unbatched items are placed after batched items in
		// both directions so the production groups remain the first thing shown.
		batchKey := `(SELECT MIN(b.code)
			FROM batch_items bi
			JOIN batches b ON b.id = bi.batch_id AND b.deleted_at IS NULL
			WHERE bi.order_item_id = order_items.id AND bi.deleted_at IS NULL)`
		return "CASE WHEN " + batchKey + " IS NULL THEN 1 ELSE 0 END ASC, " +
			batchKey + " " + dir + lines
	default:
		// Newest order first, but its lines still in order — the default view is a
		// list of orders' items, not a stream of rows in insert order.
		return "orders.created_at DESC, orders.id DESC" + lines
	}
}

type OrderItemRepository struct{ db *gorm.DB }

// Update saves the line WITHOUT its SKU association: a line loaded with
// Preload("SKU") still carries the old SKU, and GORM would write that SKU's id
// back over a sku_id the caller just changed (sku_code new, sku_id old).
func (r *OrderItemRepository) Update(i *models.OrderItem) error {
	return r.db.Omit("SKU").Save(i).Error
}

func (r *OrderItemRepository) FindByID(id uint) (*models.OrderItem, error) {
	var it models.OrderItem
	err := r.db.
		Preload("Order.Seller").
		Preload("SKU.Materials.Material").
		Preload("BatchItems.Batch").
		Preload("BatchItems.Material").
		Preload("Assets").
		First(&it, id).Error
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// FindByCode is FindByID keyed on the tem code — same association set on purpose.
// The scan stations resolve an item by code and then answer with it, so anything
// FindByID preloads must come back here too; otherwise the caller has to re-load
// the item just to fill the gap, and on a remote database that second load is a
// dozen extra round trips on the operator's clock.
func (r *OrderItemRepository) FindByCode(code string) (*models.OrderItem, error) {
	var it models.OrderItem
	err := r.db.
		Preload("Order.Seller").
		Preload("SKU.Materials.Material").
		Preload("BatchItems.Batch").
		Preload("BatchItems.Material").
		Preload("Assets").
		Where("internal_code = ?", code).First(&it).Error
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// OrderIDByCode resolves an item's tem code to the order that owns it, and
// nothing more. The ship station scans whole orders; when the operator scans an
// item tem instead, the item itself is irrelevant — only which order it belongs
// to matters, so this is a single pluck instead of FindByCode's preload chain.
func (r *OrderItemRepository) OrderIDByCode(code string) (orderID uint, found bool, err error) {
	var out []uint
	if err = r.db.Model(&models.OrderItem{}).Where("internal_code = ?", code).Pluck("order_id", &out).Error; err != nil {
		return 0, false, err
	}
	if len(out) == 0 {
		return 0, false, nil
	}
	return out[0], true, nil
}

// ItemMockup pairs an item with the seller mockup URL QC compares against.
type ItemMockup struct {
	ItemID    uint   `gorm:"column:id"`
	MockupURL string `gorm:"column:mockup_url"`
}

// MockupURLByID plucks just the item's mockup URL. The thumbnail cache calls
// this only when it has to fetch a picture it does not hold yet; a cache hit
// answers from the file name alone and never reaches the database.
func (r *OrderItemRepository) MockupURLByID(id uint) (string, error) {
	var out []string
	if err := r.db.Model(&models.OrderItem{}).Where("id = ?", id).Pluck("mockup_url", &out).Error; err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "", nil
	}
	return out[0], nil
}

// MockupsForBatches lists the (item, mockup URL) pairs produced in the given
// batches. QC works a tray at a time, so scanning one item tells us which
// mockups the operator is about to ask for — that is what the thumbnail warmer
// pre-builds. Scrapped parts are excluded: those pieces were thrown away and
// will never reach the QC station.
func (r *OrderItemRepository) MockupsForBatches(batchIDs []uint) ([]ItemMockup, error) {
	if len(batchIDs) == 0 {
		return nil, nil
	}
	var out []ItemMockup
	err := r.db.Model(&models.OrderItem{}).
		Distinct("order_items.id", "order_items.mockup_url").
		Joins("JOIN batch_items bi ON bi.order_item_id = order_items.id"+
			" AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL").
		Where("bi.batch_id IN ?", batchIDs).
		Where("order_items.mockup_url <> ''").
		Find(&out).Error
	return out, err
}

// FindForBatching bulk-loads items with exactly the associations batch creation
// checks (order review status, SKU material set) — one query set for the whole
// selection instead of a fully-preloaded FindByID per item.
func (r *OrderItemRepository) FindForBatching(ids []uint) (map[uint]*models.OrderItem, error) {
	out := map[uint]*models.OrderItem{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []models.OrderItem
	err := r.db.
		Preload("Order").
		Preload("SKU.Materials").
		Where("id IN ?", ids).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for i := range rows {
		out[rows[i].ID] = &rows[i]
	}
	return out, nil
}

// ItemRollupState is what the status roll-up needs to know about an item before
// it writes: where it stands now, and whether its cancellation was approved (an
// approved-cancelled item keeps its status — see recomputeOrderItemStatuses).
type ItemRollupState struct {
	InternalStatus     models.InternalStatus
	CancellationStatus models.CancellationStatus
}

// RollupStatesByIDs returns the current internal status and cancellation status
// per item, for the status roll-up recompute (no associations needed). Still one
// query — the cancellation column rides in the same SELECT.
func (r *OrderItemRepository) RollupStatesByIDs(ids []uint) (map[uint]ItemRollupState, error) {
	out := map[uint]ItemRollupState{}
	if len(ids) == 0 {
		return out, nil
	}
	type row struct {
		ID                 uint
		InternalStatus     models.InternalStatus
		CancellationStatus models.CancellationStatus
	}
	var rows []row
	err := r.db.Model(&models.OrderItem{}).
		Select("id, internal_status, cancellation_status").
		Where("id IN ?", ids).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.ID] = ItemRollupState{InternalStatus: r.InternalStatus, CancellationStatus: r.CancellationStatus}
	}
	return out, nil
}

// UpdateInternalStatus writes only the derived internal_status column (plus
// updated_at). Deliberately not a full Save so a roll-up can never clobber
// concurrent edits to other fields.
func (r *OrderItemRepository) UpdateInternalStatus(id uint, status models.InternalStatus) error {
	return r.db.Model(&models.OrderItem{}).Where("id = ?", id).
		Update("internal_status", status).Error
}

// UpdateInternalStatuses sets the same derived status on many items in one
// statement. The roll-up groups items by their new status and calls this once
// per distinct status (at most four) instead of once per item — the database is
// remote, so statements, not rows, are what cost time.
func (r *OrderItemRepository) UpdateInternalStatuses(ids []uint, status models.InternalStatus) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.Model(&models.OrderItem{}).Where("id IN ?", ids).
		Update("internal_status", status).Error
}

func (r *OrderItemRepository) ListCancellationRequests(p Page) ([]models.OrderItem, int64, error) {
	var rows []models.OrderItem
	var total int64
	q := r.db.Model(&models.OrderItem{}).Where("order_items.cancellation_status = ?", models.CancellationRequested)
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err := q.Preload("Order.Seller").Order("order_items.cancellation_requested_at asc").Limit(p.PageSize).Offset(p.Offset()).Find(&rows).Error
	return rows, total, err
}

// ItemCancelPatch is the terminal cancellation state stamped onto an order's
// remaining live lines when the order as a whole is cancelled.
type ItemCancelPatch struct {
	Status       models.CancellationStatus
	Reason       string
	ResolvedByID *uint
	ResolvedAt   time.Time
	Note         string
	Stage        models.CancelStage
	Billable     bool
}

// CancelActiveForOrder propagates an order-level cancellation down to every line
// that is not already cancelled, and reports how many lines it closed.
//
// This is what actually pulls a cancelled order out of the factory. Every
// operational queue — design, batching, QC, packing — filters on the ITEM's
// cancellation status (see baseQuery, activeBatchItems, fulfillment_repo), so an
// order whose header says CANCELLED while its lines still say NONE reads as
// cancelled to the seller and as live work to production. One UPDATE keeps the
// two in step regardless of how many lines the order has.
//
// A line that carried its own cancellation reason (the seller asked for that one
// product specifically) keeps it; only the empty ones inherit the order's reason.
func (r *OrderItemRepository) CancelActiveForOrder(orderID uint, p ItemCancelPatch) (int64, error) {
	res := r.db.Model(&models.OrderItem{}).
		Where("order_id = ?", orderID).
		Where("cancellation_status NOT IN ?",
			[]models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}).
		Updates(map[string]interface{}{
			"cancellation_status": p.Status,
			"cancellation_reason": gorm.Expr(
				"CASE WHEN cancellation_reason = '' THEN ? ELSE cancellation_reason END", p.Reason),
			"cancellation_requested_at": gorm.Expr(
				"COALESCE(cancellation_requested_at, ?)", p.ResolvedAt),
			"cancellation_resolved_by_id":  p.ResolvedByID,
			"cancellation_resolved_at":     p.ResolvedAt,
			"cancellation_resolution_note": p.Note,
			"cancel_stage":                 p.Stage,
			"cancel_billable":              p.Billable,
		})
	return res.RowsAffected, res.Error
}

// chipActiveOrder là vế "đơn đang hiện trạng thái sản xuất" của orderStatusBadge:
// chưa huỷ (cancellation_status SELLER_CANCELLED hoặc review CANCELLED) và đã
// duyệt. Sửa ở web thì sửa ở đây.
func chipActiveOrder(q *gorm.DB) *gorm.DB {
	return q.Where("orders.review_status = ?", models.ReviewApproved).
		Where("orders.cancellation_status <> ?", models.CancellationSeller)
}

// itemFilesReadyCond là "Đã có file SX" ở cấp SẢN PHẨM, cùng nghĩa với chip "Đã có
// file SX" của batch (filesReadyCond / batchStatusBadge ở web): file in + file cắt
// là của TẤM — designer ghép nhiều design lên một tấm rồi gắn link PRINT + CUT vào
// batch (batch_links) — nên sản phẩm có file SX khi:
//   - có ít nhất một phần sản xuất còn sống (chưa xoá, chưa bị huỷ ghi bỏ ở QC);
//   - MỌI phần còn sống nằm trong batch còn đó, chưa đóng, đã đủ link PRINT và CUT
//     (một phần ở batch chưa có file là sản phẩm chưa sản xuất được);
//   - các phần còn sống phủ đủ NVL hiện tại của SKU (cùng phép đếm với
//     livePartsCoverSKUSQL): SKU 2 NVL mới gom 1 tấm thì tấm kia chưa có file.
//
// Không đọc cột print_file_url/cut_file_url của sản phẩm: đó là bản chép xuống cho
// export/tem/QC, bị ghi đè khi sản phẩm nằm ở 2 batch (2 NVL) và được chép sang
// đơn bảo hành chưa gom batch — dùng nó sẽ báo "có file" sai.
// Không có điều kiện trạng thái: bộ lọc tự kèm PENDING (xem baseQuery.Files).
const itemFilesReadyCond = `EXISTS (SELECT 1 FROM batch_items fp
		WHERE fp.order_item_id = order_items.id AND fp.deleted_at IS NULL AND fp.scrapped_at IS NULL)
	AND NOT EXISTS (SELECT 1 FROM batch_items fp
		LEFT JOIN batches fb ON fb.id = fp.batch_id AND fb.deleted_at IS NULL AND fb.closed_at IS NULL
		WHERE fp.order_item_id = order_items.id AND fp.deleted_at IS NULL AND fp.scrapped_at IS NULL
		AND (fb.id IS NULL
			OR NOT EXISTS (SELECT 1 FROM batch_links bl WHERE bl.batch_id = fb.id AND bl.kind = 'PRINT' AND bl.url <> '' AND bl.deleted_at IS NULL)
			OR NOT EXISTS (SELECT 1 FROM batch_links bl WHERE bl.batch_id = fb.id AND bl.kind = 'CUT' AND bl.url <> '' AND bl.deleted_at IS NULL)))
	AND (SELECT COUNT(DISTINCT fp.material_id) FROM batch_items fp
		WHERE fp.order_item_id = order_items.id AND fp.deleted_at IS NULL AND fp.scrapped_at IS NULL)
	>= (SELECT COUNT(*) FROM sku_materials sx WHERE sx.sku_id = order_items.sku_id AND sx.deleted_at IS NULL)`

// FilesReadyIDs trả về những id trong ids đang "Đã có file SX" (itemFilesReadyCond)
// — một câu lệnh cho cả trang, để chip trên bảng và bộ lọc dùng ĐÚNG một điều kiện.
func (r *OrderItemRepository) FilesReadyIDs(ids []uint) (map[uint]bool, error) {
	out := map[uint]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	var got []uint
	err := r.db.Model(&models.OrderItem{}).
		Where("order_items.id IN ?", ids).
		Where(itemFilesReadyCond).
		Pluck("order_items.id", &got).Error
	if err != nil {
		return nil, err
	}
	for _, id := range got {
		out[id] = true
	}
	return out, nil
}

func (r *OrderItemRepository) baseQuery(f ItemFilter) *gorm.DB {
	q := r.db.Model(&models.OrderItem{}).
		Joins("JOIN orders ON orders.id = order_items.order_id AND orders.deleted_at IS NULL")
	if f.Site != "" {
		q = q.Where(itemOnSiteSQL("order_items.id"), f.Site)
	}
	if cond, args, ok := OrderSiteFilterSQL("orders.id", f.ProductionSite); ok {
		q = q.Where(cond, args...)
	}
	// This is the operational item list used by Orders/Items, design, batch, QC and
	// packing. Cancelled lines are historical records, never work — so they are out
	// by default. IncludeCancelled is the caller saying "I am looking for history,
	// not work": without it, asking the order list for cancelled orders returns
	// nothing at all, since cancelling an order cancels every line in it.
	if cond, ok := FinishingItemSQL("order_items.id", "order_items.internal_status", f.Finishing); ok {
		q = q.Where(cond)
	}
	switch f.Overdue {
	case OverdueOnly:
		c, a := OrderOverdueSQL("orders", f.Deadlines, f.Now)
		q = q.Where(c, a...)
	case DueSoonOnly:
		c, a := OrderDueSoonSQL("orders", f.Deadlines, f.Now)
		q = q.Where(c, a...)
	}
	if !f.IncludeCancelled {
		q = q.Where("order_items.cancellation_status NOT IN ?",
			[]models.CancellationStatus{models.CancellationSeller, models.CancellationApproved})
	}
	if f.SellerID != nil {
		q = q.Where("orders.seller_id = ?", *f.SellerID)
	}
	if len(f.SellerIDs) > 0 {
		q = q.Where("orders.seller_id IN ?", f.SellerIDs)
	}
	if f.StoreID != nil {
		q = q.Where("orders.store_id = ?", *f.StoreID)
	}
	if f.StoreOrderID != "" {
		q = q.Where("orders.store_order_id ILIKE ?", "%"+f.StoreOrderID+"%")
	}
	// SKU is "contains", case-insensitive: "fsh" finds FSH-01 and XFSH-2 (anh Kiên
	// 17/11: gõ 2-3 ký tự là tìm — the exact match answered "Không có item nào
	// khớp" to anything short of the full code). Every caller of this filter gets
	// the same match (Orders/Items list, export-as-import, design-queue facets); a
	// full code, as the design queue's dropdown sends, still finds itself.
	if sku := strings.TrimSpace(f.SKUCode); sku != "" {
		// Also matches by the code the line's SKU has now (sku_id): order_items.sku_code is
		// the text captured at import and stays behind when a SKU is renamed.
		pat := likeContainsPattern(sku)
		q = q.Where(`(LOWER(order_items.sku_code) LIKE ? ESCAPE '\' OR order_items.sku_id IN (SELECT id FROM skus WHERE LOWER(code) LIKE ? ESCAPE '\' AND deleted_at IS NULL))`, pat, pat)
	}
	if f.InternalCode != "" {
		q = q.Where("order_items.internal_code ILIKE ?", "%"+f.InternalCode+"%")
	}
	if f.Search != "" {
		// One search box over everything a person has in hand: the product tem
		// (102853_2/4), the SKU, the order's internal code (102853) and the shop's
		// order id. LOWER(col) LIKE LOWER(pattern) rather than ILIKE so the same
		// clause is case-insensitive on both Postgres and the SQLite used in tests.
		// Grouped so the OR can't leak into the surrounding AND chain (which would
		// widen every other filter).
		like := "%" + strings.ToLower(f.Search) + "%"
		q = q.Where(r.db.Where("LOWER(order_items.internal_code) LIKE ?", like).
			Or("LOWER(order_items.sku_code) LIKE ?", like).
			Or("order_items.sku_id IN (SELECT id FROM skus WHERE LOWER(code) LIKE ? AND deleted_at IS NULL)", like).
			Or("LOWER(orders.internal_code) LIKE ?", like).
			Or("LOWER(orders.store_order_id) LIKE ?", like))
	}
	if f.HasDesignFile {
		// COALESCE guards against NULL (the columns have no NOT NULL constraint), so
		// "has a file" means a non-empty front OR back design URL.
		q = q.Where("COALESCE(order_items.design_url, '') <> '' OR COALESCE(order_items.back_design_url, '') <> ''")
	}
	if f.InternalStatus != "" {
		q = q.Where("order_items.internal_status = ?", f.InternalStatus)
		// Cột Trạng thái của màn Đơn hàng chỉ hiện khâu nội bộ ("Đã QC"...) khi đơn
		// còn trong xưởng, đã duyệt và chưa huỷ (orderStatusBadge ở web). Sản phẩm
		// thì đứng nguyên ở QC_PASSED khi đơn đã đóng gói / bàn giao, nên so riêng
		// internal_status sẽ ra lẫn các dòng mà chip ghi "Đã đóng gói", "Đã bàn giao".
		// Chọn "Đã QC" là lọc đúng nhóm dòng đang hiện chip đó. Chỉ áp cho QC_PASSED:
		// các khâu trước (PENDING cho số đếm ở dashboard...) chưa bị đổi hành vi.
		if f.InternalStatus == string(models.StatusQCPassed) {
			q = q.Where("orders.seller_status = ?", models.SellerStatusProduction)
			q = chipActiveOrder(q)
		}
	}
	// Ô Trạng thái chọn nhiều: mỗi token khớp đúng nhóm dòng của lựa chọn đơn
	// tương ứng (InternalStatus / Files / Packed / HandedOver ở đây), OR với nhau.
	if cond, args, ok := itemStatusCond(f.InternalStatuses); ok {
		q = q.Where(cond, args...)
	}
	switch f.Files {
	case "ready":
		q = q.Where("order_items.internal_status = ?", models.StatusPending).Where(itemFilesReadyCond)
	case "missing":
		q = q.Where("order_items.internal_status = ?", models.StatusPending).Where("NOT (" + itemFilesReadyCond + ")")
	}
	switch f.ExternalLabel {
	case "yes":
		q = q.Where("COALESCE(TRIM(orders.external_label_url), '') <> ''")
	case "no":
		q = q.Where("COALESCE(TRIM(orders.external_label_url), '') = ''")
	}
	q = f.Channel.apply(q)
	if f.Packed {
		// Nhóm hiện chip "Đã đóng gói": đơn PACKED, đã duyệt, chưa huỷ.
		q = q.Where("orders.seller_status = ?", models.SellerStatusPacked)
		q = chipActiveOrder(q)
	}
	if f.HandedOver {
		q = q.Where("orders.seller_status IN ?", models.HandedOverStatuses)
	}
	if f.DesignStatus != "" {
		q = q.Where("order_items.design_status = ?", f.DesignStatus)
	}
	switch f.Warranty {
	case "eligible":
		if f.WarrantyEligible == nil {
			q = q.Where("1 = 0")
		} else {
			q = f.WarrantyEligible(q)
		}
	case "child":
		q = q.Where("orders.warranty_seq > 0")
	case "root":
		// Mirrors WarrantyRepository.Counts: an order counts as warrantied when a
		// warranty order names it as root or as parent.
		q = q.Where("(orders.id IN (?) OR orders.id IN (?))",
			r.db.Model(&models.Order{}).Select("root_order_id").Where("warranty_seq > 0 AND root_order_id IS NOT NULL AND deleted_at IS NULL"),
			r.db.Model(&models.Order{}).Select("parent_order_id").Where("warranty_seq > 0 AND parent_order_id IS NOT NULL AND deleted_at IS NULL"))
	}
	if f.ReviewStatus != "" {
		q = q.Where("orders.review_status = ?", f.ReviewStatus)
	}
	if f.NeedsDesign {
		// Design work is outstanding in two cases: the item itself is unfinished, or
		// it already sits in a batch that is still missing a production file. Files
		// are ganged per batch (many designs on one sheet) and attached to the batch,
		// so reaching READY does not mean an item is done — its batch still owes both
		// a print file AND a cut file (every product here needs both). Keeping those
		// rows in the queue is what lets a designer filter by batch/material and clear
		// them a batch at a time; they drop off on their own the moment the batch has
		// both links. Grouped so the OR cannot leak into the surrounding AND chain.
		awaitingBatchFiles := r.db.Model(&models.BatchItem{}).
			Select("batch_items.order_item_id").
			Joins("JOIN batches ON batches.id = batch_items.batch_id AND batches.deleted_at IS NULL").
			Joins("LEFT JOIN batch_links bl_print ON bl_print.batch_id = batches.id AND bl_print.kind = ? AND bl_print.deleted_at IS NULL",
				models.BatchLinkPrint).
			Joins("LEFT JOIN batch_links bl_cut ON bl_cut.batch_id = batches.id AND bl_cut.kind = ? AND bl_cut.deleted_at IS NULL",
				models.BatchLinkCut).
			Where("bl_print.id IS NULL OR bl_cut.id IS NULL")

		q = q.Where(
			r.db.Where("order_items.design_status IN ?", []string{
				string(models.DesignPending), string(models.DesignInProgress), string(models.DesignMissing),
			}).Or("order_items.id IN (?)", awaitingBatchFiles),
		)
	}
	if f.ReviewApproved {
		q = q.Where("orders.review_status = ?", string(models.ReviewApproved)).
			Where("order_items.cancellation_status NOT IN ?", []models.CancellationStatus{models.CancellationSeller, models.CancellationApproved})
	}
	if f.BatchID != nil {
		q = q.Where("order_items.id IN (?)",
			r.db.Model(&models.BatchItem{}).Select("order_item_id").Where("batch_id = ?", *f.BatchID))
	}
	if key := batchCodeKey(f.BatchCode); key != "" {
		// Đúng mã batch (xem batch_code_match.go), không còn ILIKE '%…%'.
		q = q.Where("order_items.id IN (?)",
			r.db.Model(&models.BatchItem{}).
				Select("batch_items.order_item_id").
				Joins("JOIN batches ON batches.id = batch_items.batch_id AND batches.deleted_at IS NULL").
				Where(batchCodeEqualsSQL, key))
	}
	if f.MaterialID != nil {
		// "Gom theo NVL": keep items whose SKU is mapped to this material, so the
		// designer sees every order that could go onto one material's sheet before
		// creating a batch. Matched via the SKU→material mapping, not the batch, so
		// it works for items not yet batched.
		q = q.Where("order_items.sku_id IN (?)",
			r.db.Table("sku_materials").
				Select("sku_materials.sku_id").
				Where("sku_materials.material_id = ? AND sku_materials.deleted_at IS NULL", *f.MaterialID))
	}
	if len(f.IDs) > 0 {
		q = q.Where("order_items.id IN ?", f.IDs)
	}
	if f.DateFrom != nil {
		q = q.Where("order_items.created_at >= ?", *f.DateFrom)
	}
	if f.DateBefore != nil {
		q = q.Where("order_items.created_at < ?", *f.DateBefore)
	}
	if f.HandedOverFrom != nil {
		q = q.Where("orders.handed_over_at >= ?", *f.HandedOverFrom)
	}
	if f.HandedOverBefore != nil {
		q = q.Where("orders.handed_over_at < ?", *f.HandedOverBefore)
	}
	return q
}

// List returns one page of items. Associations are opt-in via the filter (see
// WithSKUMaterials / WithSeller): every Preload here is a separate round trip, and
// the two callers of this method render different things.
func (r *OrderItemRepository) List(f ItemFilter) ([]models.OrderItem, int64, error) {
	var rows []models.OrderItem
	var total int64
	r.baseQuery(f).Count(&total)
	q := r.baseQuery(f).
		// Always needed: every list shows the parent order (code, store order id,
		// status, dates) and the item's batch parts (NVL + batch columns).
		Preload("Order").
		// Batch and Material are belongs-to on BatchItem, so they can ride along in
		// the batch-items query as JOINs instead of costing a round trip each:
		// three statements collapse into one. `Preload("BatchItems.Batch")` would be
		// the same data in three trips.
		Preload("BatchItems", func(db *gorm.DB) *gorm.DB {
			return db.Joins("Batch").Joins("Material")
		})
	if f.WithSeller {
		q = q.Preload("Order.Seller")
	}
	if f.WithSKUMaterials {
		q = q.Preload("SKU.Materials.Material")
	}
	err := q.
		Order(itemOrderClause(f.SortBy, f.SortDir)).
		Limit(f.PageSize).Offset(f.Offset()).Find(&rows).Error
	return rows, total, err
}

// ListAll returns every item matching the filter, ignoring pagination. Used by
// bulk exports (e.g. the design-queue asset ZIP) that must cover the whole set,
// not a single page.
func (r *OrderItemRepository) ListAll(f ItemFilter) ([]models.OrderItem, error) {
	var rows []models.OrderItem
	err := r.baseQuery(f).
		Preload("Order.Seller").
		Preload("SKU").
		Order("order_items.id desc").
		Find(&rows).Error
	return rows, err
}

// ListForExport returns every item matching f (no paging) for the Excel export,
// with what the file shows: order + seller, SKU (product name) and batch parts with
// their batch and material. When more than limit rows match it loads nothing and
// returns just the total, so an open-ended filter cannot build a huge result.
func (r *OrderItemRepository) ListForExport(f ItemFilter, limit int) ([]models.OrderItem, int64, error) {
	var total int64
	if err := r.baseQuery(f).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if total > int64(limit) {
		return nil, total, nil
	}
	var rows []models.OrderItem
	err := r.baseQuery(f).
		Preload("Order").
		Preload("Order.Seller").
		Preload("SKU").
		Preload("BatchItems", func(db *gorm.DB) *gorm.DB {
			return db.Joins("Batch").Joins("Material")
		}).
		Order(itemOrderClause(f.SortBy, f.SortDir)).
		Find(&rows).Error
	return rows, total, err
}

// SetProductionFileForBatch stamps one production-file column (print_file_url or
// cut_file_url) onto every item scheduled into the given batch, in one statement.
// It is how a batch-level print/cut link fans out to the per-item columns that the
// production export and QC screens read, so "same batch → same print/cut file"
// holds without the link ever being re-entered per item. Cancelled lines are left
// alone — they are never produced. Parts already written off are left alone too:
// huỷ một phần đã gỡ link sản xuất khỏi sản phẩm, và sửa lại link của batch cũ
// không được đóng dấu URL đó lên sản phẩm đang chờ làm lại ở batch khác.
// `column` is caller-supplied and must stay a fixed literal, never user input.
func (r *OrderItemRepository) SetProductionFileForBatch(batchID uint, column, url string) (int64, error) {
	res := r.db.Model(&models.OrderItem{}).
		Where("id IN (?)",
			r.db.Model(&models.BatchItem{}).Select("order_item_id").
				Where("batch_id = ? AND scrapped_at IS NULL", batchID)).
		Where("cancellation_status NOT IN ?",
			[]models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}).
		Update(column, url)
	return res.RowsAffected, res.Error
}

// ClearProductionFileForBatch is the delete-side inverse of
// SetProductionFileForBatch: it blanks the column on the batch's items, but only
// where the value still IS this batch's link — an item since re-stamped by
// another batch keeps that batch's file. Left in place, the stale URL would
// resurface via the item-level fallback in the production export and the next
// batch could be produced from the deleted batch's file. Must run while the
// batch's parts still exist (the item set comes from batch_items). `column` is
// caller-supplied and must stay a fixed literal, never user input.
func (r *OrderItemRepository) ClearProductionFileForBatch(batchID uint, column, url string) (int64, error) {
	res := r.db.Model(&models.OrderItem{}).
		Where("id IN (?)",
			r.db.Model(&models.BatchItem{}).Select("order_item_id").Where("batch_id = ?", batchID)).
		Where(column+" = ?", url).
		Update(column, "")
	return res.RowsAffected, res.Error
}

// MaterialBucket groups design-ready, not-yet-batched item parts by material so
// the "material buckets" panel on the create-batch screen can be built.
type MaterialBucket struct {
	MaterialID   uint   `json:"material_id"`
	MaterialCode string `json:"material_code"`
	MaterialName string `json:"material_name"`
	ItemCount    int64  `json:"item_count"`
}

// livePartsCoverSKUSQL is true when an item (alias oi) already has a live
// production part — not scrapped, not deleted — for as many distinct materials
// as its SKU maps to NOW. Such an item is fully scheduled even if some of those
// parts sit on a material the SKU no longer uses: the SKU's materials were
// changed after the item was batched (anh Kiên 17/11/2026: Basswood 5 ly → 3 ly
// made 81 items, most of them long produced and shipped on 5 ly, pop up as "chưa
// gắn batch" for 3 ly). A combo half-way through (part on A, none yet on B) has
// fewer parts than materials, so its missing material is still offered. The Go
// twin is services.livePartsCoverSKU — change both together.
const livePartsCoverSKUSQL = `(SELECT COUNT(DISTINCT bp.material_id) FROM batch_items bp
		WHERE bp.order_item_id = oi.id AND bp.deleted_at IS NULL AND bp.scrapped_at IS NULL)
	>= (SELECT COUNT(*) FROM sku_materials sx WHERE sx.sku_id = oi.sku_id AND sx.deleted_at IS NULL)`

// designReadyUnbatchedSubquery returns (order_item_id, material_id) pairs for
// items of APPROVED orders whose (item, material) is not yet scheduled into any
// batch. There is no "set ready" step any more (khách bỏ màn Chờ thiết kế
// 23/10/2026): an approved, live item goes straight into the create-batch pool,
// whatever its design_status — the production files are attached per batch.
//
// The pair is read from the SKU's CURRENT materials, so two guards keep a later
// edit of the SKU's materials from reopening work that is already done or under
// way (anh Kiên 17/11/2026, 5 ly → 3 ly):
//   - the order is still in the workshop (seller_status PRODUCTION): a packed,
//     handed-off, shipped or delivered product is never batched again — a
//     re-make for the customer is a warranty order, which is a new order;
//   - the item's live parts do not already cover the SKU (livePartsCoverSKUSQL).
//
// To really move a still-unstarted item to the new material, delete its old
// batch (or take the item out of it): the part goes, and the item comes back
// here on the new material.
func (r *OrderItemRepository) designReadyUnbatchedSubquery() *gorm.DB {
	return r.db.Table("order_items oi").
		Select("oi.id AS order_item_id, oi.sku_code AS sku_code, sm.material_id AS material_id, m.code AS material_code, m.name AS material_name").
		Joins("JOIN orders o ON o.id = oi.order_id AND o.deleted_at IS NULL").
		// deleted_at on both: the same rows Preload("SKU.Materials") gives
		// BatchService.Create, so the pool never offers a pair Create would refuse.
		Joins("JOIN sku_materials sm ON sm.sku_id = oi.sku_id AND sm.deleted_at IS NULL").
		Joins("JOIN materials m ON m.id = sm.material_id AND m.deleted_at IS NULL").
		Where("oi.deleted_at IS NULL").
		Where("o.review_status = ?", models.ReviewApproved).
		Where("o.seller_status = ?", models.SellerStatusProduction).
		Where("oi.cancellation_status NOT IN ?", []models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}).
		Where("NOT EXISTS (?)",
			r.db.Table("batch_items bi").
				Select("1").
				// scrapped_at IS NULL: a part written off after a QC fail no longer
				// counts as "already batched", which is what lets the item come back
				// into the create-batch bucket to be re-made.
				Where("bi.order_item_id = oi.id AND bi.material_id = sm.material_id AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL")).
		Where("NOT (" + livePartsCoverSKUSQL + ")")
}

// MaterialBuckets returns the count of design-ready, unbatched item parts per material.
// DesignQueueMaterials lists only the materials that actually have work sitting in
// the design queue, with how many items each covers. The NVL filter is built from
// this rather than the full catalog, which is mostly materials with nothing in the
// queue — picking one of those just returned an empty table. Callers pass the
// queue's own filter with MaterialID cleared, so the facet reflects the other active
// filters (e.g. batch) but never narrows by itself.
func (r *OrderItemRepository) DesignQueueMaterials(f ItemFilter) ([]MaterialBucket, error) {
	var rows []MaterialBucket
	err := r.baseQuery(f).
		Joins("JOIN sku_materials sm ON sm.sku_id = order_items.sku_id AND sm.deleted_at IS NULL").
		Joins("JOIN materials m ON m.id = sm.material_id AND m.deleted_at IS NULL").
		Select("m.id AS material_id, m.code AS material_code, m.name AS material_name, " +
			"COUNT(DISTINCT order_items.id) AS item_count").
		Group("m.id, m.code, m.name").
		Order("m.code ASC").
		Scan(&rows).Error
	return rows, err
}

// SKUBucket groups design-queue items by SKU code, with how many items each covers.
type SKUBucket struct {
	SKUCode   string `json:"sku_code"`
	SKUName   string `json:"sku_name"`
	ItemCount int64  `json:"item_count"`
}

// DesignQueueSKUs lists only the SKU codes that actually have items in the design
// queue, with counts — the same idea as DesignQueueMaterials, for the SKU filter.
// Grouping is on order_items.sku_code (the code stamped on the line), so an item
// whose SKU row was removed from the catalog still shows up; the name is joined in
// when the SKU exists. Callers pass the queue's own filter with SKUCode cleared, so
// the facet reflects the other active filters (batch, NVL) but never itself.
func (r *OrderItemRepository) DesignQueueSKUs(f ItemFilter) ([]SKUBucket, error) {
	var rows []SKUBucket
	err := r.baseQuery(f).
		Joins("LEFT JOIN skus s ON s.id = order_items.sku_id AND s.deleted_at IS NULL").
		// MAX() rather than adding s.name to GROUP BY: one code maps to one SKU row,
		// and this keeps the grouping key exactly what the filter sends back.
		Select("order_items.sku_code AS sku_code, COALESCE(MAX(s.name), '') AS sku_name, " +
			"COUNT(DISTINCT order_items.id) AS item_count").
		Group("order_items.sku_code").
		Order("order_items.sku_code ASC").
		Scan(&rows).Error
	return rows, err
}

func (r *OrderItemRepository) MaterialBuckets() ([]MaterialBucket, error) {
	var rows []MaterialBucket
	err := r.db.Table("(?) AS sub", r.designReadyUnbatchedSubquery()).
		Select("sub.material_id, sub.material_code, sub.material_name, COUNT(*) AS item_count").
		Group("sub.material_id, sub.material_code, sub.material_name").
		Order("item_count desc").
		Scan(&rows).Error
	return rows, err
}

// DesignReadyItemsForMaterial lists design-ready items that still need a batch for
// the given material (used to populate the create-batch item table). Count and
// page both run in SQL so the working set never has to fit in memory. sortBy/sortDir
// (whitelisted) let the create-batch table sort by SKU before selecting; the same
// order is applied to the page selection and the final hydrate so it is stable
// across pagination.
func (r *OrderItemRepository) DesignReadyItemsForMaterial(materialID uint, p Page, sortBy, sortDir string) ([]models.OrderItem, int64, error) {
	sub := r.designReadyUnbatchedSubquery().Where("sm.material_id = ?", materialID)

	var total int64
	if err := r.db.Table("(?) AS sub", sub).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []models.OrderItem{}, 0, nil
	}

	dir := "ASC"
	if strings.EqualFold(sortDir, "desc") {
		dir = "DESC"
	}
	subOrder := "sub.order_item_id ASC"
	finalOrder := "id ASC"
	if strings.EqualFold(strings.TrimSpace(sortBy), "sku") || strings.EqualFold(strings.TrimSpace(sortBy), "sku_code") {
		subOrder = "sub.sku_code " + dir + ", sub.order_item_id ASC"
		finalOrder = "sku_code " + dir + ", id ASC"
	}

	var pageIDs []uint
	err := r.db.Table("(?) AS sub", sub).
		Select("sub.order_item_id").
		Order(subOrder).
		Limit(p.PageSize).Offset(p.Offset()).
		Scan(&pageIDs).Error
	if err != nil {
		return nil, 0, err
	}
	if len(pageIDs) == 0 {
		return []models.OrderItem{}, total, nil
	}

	var rows []models.OrderItem
	err = r.db.Preload("Order.Seller").Preload("SKU.Materials.Material").
		// The item's live parts (not scrapped), with batch code/status and sheet:
		// the pool for material X only lists items with no live part on X, so any
		// part here sits on ANOTHER material. A real combo half-way through looks
		// like that, but so does a SKU whose materials were edited after batching
		// (19/11/2026: 3 ly + 5 ly → 23 products already cut on 3 ly re-offered on
		// 5 ly and batched twice). The screen labels such rows and leaves them out
		// of "chọn tất cả" (#6380).
		Preload("BatchItems", func(db *gorm.DB) *gorm.DB {
			return db.Where("batch_items.scrapped_at IS NULL").Joins("Batch").Joins("Material").
				Order("batch_items.id asc")
		}).
		Where("id IN ?", pageIDs).Order(finalOrder).Find(&rows).Error
	return rows, total, err
}

// PurgeOrders HARD-deletes orders and everything that hangs off them: items and
// their assets, QC records, notes, status history, batch parts, packages,
// handoffs, THE shipments, tracking events and waiting baskets. It is the test
// cleanup (the technician's delete): an order that was only ever a test must not
// stay in the database as a soft-deleted ghost. Batches left with no part at all
// are removed too; the others are returned so the caller can recompute their
// status. All in one transaction — either everything goes or nothing does.
//
// Never call this on a real order's behalf: it leaves no row to restore from.
func (r *OrderRepository) PurgeOrders(ids []uint) (remainingBatchIDs []uint, err error) {
	if len(ids) == 0 {
		return nil, nil
	}
	err = r.db.Transaction(func(tx *gorm.DB) error {
		var itemIDs, batchItemIDs, batchIDs []uint
		if err := tx.Unscoped().Model(&models.OrderItem{}).Where("order_id IN ?", ids).Pluck("id", &itemIDs).Error; err != nil {
			return err
		}
		if len(itemIDs) > 0 {
			if err := tx.Unscoped().Model(&models.BatchItem{}).Where("order_item_id IN ?", itemIDs).Pluck("id", &batchItemIDs).Error; err != nil {
				return err
			}
			if err := tx.Unscoped().Model(&models.BatchItem{}).Where("order_item_id IN ?", itemIDs).Distinct().Pluck("batch_id", &batchIDs).Error; err != nil {
				return err
			}
		}

		del := func(model any, cond string, args ...any) error {
			return tx.Unscoped().Where(cond, args...).Delete(model).Error
		}
		if len(itemIDs) > 0 {
			steps := []struct {
				model any
				cond  string
				args  []any
			}{
				{&models.QCRecord{}, "order_item_id IN ?", []any{itemIDs}},
				{&models.ItemAsset{}, "order_item_id IN ?", []any{itemIDs}},
				{&models.PackageItem{}, "order_item_id IN ?", []any{itemIDs}},
				{&models.Note{}, "entity_type = ? AND entity_id IN ?", []any{models.EntityOrderItem, itemIDs}},
				{&models.StatusHistory{}, "entity_type = ? AND entity_id IN ?", []any{models.EntityOrderItem, itemIDs}},
			}
			for _, s := range steps {
				if err := del(s.model, s.cond, s.args...); err != nil {
					return err
				}
			}
		}
		if len(batchItemIDs) > 0 {
			if err := del(&models.Note{}, "entity_type = ? AND entity_id IN ?", models.EntityBatchItem, batchItemIDs); err != nil {
				return err
			}
			if err := del(&models.StatusHistory{}, "entity_type = ? AND entity_id IN ?", models.EntityBatchItem, batchItemIDs); err != nil {
				return err
			}
			if err := del(&models.BatchItem{}, "id IN ?", batchItemIDs); err != nil {
				return err
			}
		}
		for _, s := range []struct {
			model any
			cond  string
		}{
			{&models.Package{}, "order_id IN ?"},
			{&models.Handoff{}, "order_id IN ?"},
			{&models.CarrierShipment{}, "order_id IN ?"},
			{&models.OrderTrackingEvent{}, "order_id IN ?"},
			{&models.Basket{}, "order_id IN ?"},
		} {
			if err := del(s.model, s.cond, ids); err != nil {
				return err
			}
		}
		if err := del(&models.Note{}, "entity_type = ? AND entity_id IN ?", models.EntityOrder, ids); err != nil {
			return err
		}
		if err := del(&models.StatusHistory{}, "entity_type = ? AND entity_id IN ?", models.EntityOrder, ids); err != nil {
			return err
		}
		if len(itemIDs) > 0 {
			if err := del(&models.OrderItem{}, "id IN ?", itemIDs); err != nil {
				return err
			}
		}
		if err := del(&models.Order{}, "id IN ?", ids); err != nil {
			return err
		}

		// Batches that lost every part have nothing left to make: remove them (and
		// their print / cut links). Batches that still hold other orders' parts stay.
		for _, bid := range batchIDs {
			var left int64
			if err := tx.Unscoped().Model(&models.BatchItem{}).Where("batch_id = ?", bid).Count(&left).Error; err != nil {
				return err
			}
			if left > 0 {
				remainingBatchIDs = append(remainingBatchIDs, bid)
				continue
			}
			if err := del(&models.BatchLink{}, "batch_id = ?", bid); err != nil {
				return err
			}
			if err := del(&models.StatusHistory{}, "entity_type = ? AND entity_id = ?", models.EntityBatch, bid); err != nil {
				return err
			}
			if err := del(&models.Batch{}, "id = ?", bid); err != nil {
				return err
			}
		}
		return nil
	})
	return remainingBatchIDs, err
}

// FindBare loads the order row alone — no seller, items or batch parts.
func (r *OrderRepository) FindBare(id uint) (*models.Order, error) {
	var o models.Order
	if err := r.db.First(&o, id).Error; err != nil {
		return nil, err
	}
	return &o, nil
}

// ItemsOfOrder loads an order's line items alone (no SKU, no batch parts).
func (r *OrderItemRepository) ItemsOfOrder(orderID uint) ([]models.OrderItem, error) {
	var rows []models.OrderItem
	err := r.db.Select("id", "order_id", "cancellation_status", "internal_status").
		Where("order_id = ?", orderID).Order("line_no asc, id asc").Find(&rows).Error
	return rows, err
}
