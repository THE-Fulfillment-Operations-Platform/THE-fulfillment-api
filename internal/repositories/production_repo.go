package repositories

import (
	"strings"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

// ---------- Batches ----------

type BatchFilter struct {
	Page
	MaterialID *uint
	// Status is the legacy single-value status filter. Statuses is the multi-select
	// box: tokens (a real status, or FILES_READY / FILES_MISSING / HANDED_OVER /
	// HANDOVER_PENDING — see status_filter.go) ORed together. Both set = AND.
	Status   string
	Statuses []string
	Priority string
	// Khoảng ngày tạo batch, NỬA MỞ [DateFrom, DateBefore): >= và <. ?date_to của
	// /api/batches là cận trên LOẠI TRỪ — web gửi đầu phút / đầu ngày KẾ TIẾP.
	DateFrom   *time.Time
	DateBefore *time.Time
	// ExcludeClosed drops batches whose production is over because every piece they
	// made was scrapped at QC. The production board sets it — there is no work left
	// in such a batch — while the batch list keeps showing them (greyed, with the
	// reason) so the history stays auditable.
	ExcludeClosed bool
	// Code scopes the list to the batches producing one order: it matches the
	// order's internal code ("100047") or one item's tem code ("100047_1/1") —
	// exact match, these codes are system-generated.
	Code string
	// SellerID / StoreOrder scope the list to batches that hold products of one
	// seller, and/or of orders whose shop order id contains StoreOrder (case-
	// insensitive) — "which batch is the order of this shop in?".
	// SellerIDs is the multi-select form: batches holding products of ANY of these
	// sellers. Set together with SellerID, both apply (AND) — a fixed SellerID can
	// never be widened by the list.
	SellerID   *uint
	SellerIDs  []uint
	StoreOrder string
	// SKU keeps the batches that CONTAIN a line whose SKU code includes this text,
	// case-insensitive ("wood-01" finds WOOD-01-A). Wildcards typed by the user
	// (% and _) match themselves. Works on the sku_code stored on the order line.
	SKU string
	// BatchCode keeps the batch whose code IS it, with or without the leading
	// "#", case-insensitive ("101602" and "#101602" find "#101602"; "1602" finds
	// nothing). Exact since 23/11/2026 — see batch_code_match.go. Partial search
	// by code stays in Q.
	BatchCode string
	// Q is the one search box of the production board: a batch code, an order's
	// internal code or item tem code, a shop order id, or a seller name — any of
	// them finds the batches that hold it.
	Q string
	// Files splits "Chờ xử lý" the way the batch list labels it: "ready" = still
	// PENDING, not closed, and both production links (print + cut) are attached —
	// the "Đã có file SX" badge; "missing" = every other PENDING batch. Combined
	// with Status=PENDING by the batch list; other callers leave it empty and get
	// the plain status filter (the dashboard counts all PENDING together).
	Files string
	// Handover splits "Đã QC" the way the batch list labels it: "done" = QC_PASSED
	// and every live part of the batch belongs to an order that already left the
	// workshop (HANDED_OFF / SHIPPED / DELIVERED) — the "Đã bàn giao" badge;
	// "pending" = every other QC_PASSED batch (including a partly handed-off one).
	// Combined with Status=QC_PASSED by the batch list; empty = plain status filter.
	Handover string
	// Khoảng "Đã xuất kho" (anh Kiên 02/12: "QC xong chưa hẳn đã là xong mà phải là
	// xk sang THE"), NỬA MỞ [HandedOverFrom, HandedOverBefore). Đặt một trong hai là
	// chỉ còn batch ĐÃ XUẤT KHO HẾT — chặng Đã bàn giao / Đã gửi đi / Đã giao
	// (exportedBatchCond) — mà phần còn sống RỜI XƯỞNG SAU CÙNG (MAX handed_over_at
	// của đơn, batchHandedOverAtSQL) rơi vào khoảng đó. Batch mới xuất một phần vẫn
	// là "còn trong xưởng", không tính. Phần huỷ ở QC / dòng đơn huỷ không tính (như
	// mọi chỗ khác dùng liveBatchPartsSQL). ?handed_over_from / ?handed_over_to.
	HandedOverFrom   *time.Time
	HandedOverBefore *time.Time
	// Stages: chặng suy ra của batch (batch_stage.go), OR với nhau; AND với mọi bộ
	// lọc khác. Các chặng loại trừ nhau nên mỗi cột của Bảng sản xuất là một chặng.
	// Lọc chặng KHÔNG tự bỏ batch đã đóng: CLOSED chính là batch đã đóng.
	Stages []string
	// Sort: "" / "newest" = mới nhất trước (id giảm dần, như trước); "oldest" = cũ
	// nhất trước — cột còn việc của bảng dùng để batch đến lượt trước nằm trên cùng
	// và trang sau ("Xem thêm") nối tiếp đúng thứ tự.
	Sort string
	// ProductionSite: ô lọc "Nơi SX" (?production_site=BG|HN) — rỗng = mọi nơi.
	ProductionSite string
	// Site: nơi sản xuất của tài khoản bị giới hạn — handler ép từ quyền truy cập,
	// không lấy từ URL. Đặt cùng ProductionSite thì cả hai cùng áp (AND), nên tài
	// khoản HN gõ ?production_site=BG chỉ ra rỗng.
	Site string
	// Overdue: chỉ batch trễ (giữ phần của đơn quá hạn, BatchOverdueSQL) theo
	// Deadlines tại thời điểm Now.
	Overdue   bool
	Deadlines models.DeadlineDays
	Now       time.Time
	// Finishing: FinishingAtCut | FinishingTransferred (finishing_repo.go), rỗng = không lọc.
	Finishing string
}

// BatchSortOldest: ?sort=oldest.
const BatchSortOldest = "oldest"

// filesReadyCond is the SQL form of the web's batchStatusBadge "Đã có file SX".
const filesReadyCond = `batches.status = 'PENDING' AND batches.closed_at IS NULL
	AND EXISTS (SELECT 1 FROM batch_links bl WHERE bl.batch_id = batches.id AND bl.kind = 'PRINT' AND bl.url <> '' AND bl.deleted_at IS NULL)
	AND EXISTS (SELECT 1 FROM batch_links bl WHERE bl.batch_id = batches.id AND bl.kind = 'CUT' AND bl.url <> '' AND bl.deleted_at IS NULL)`

// liveBatchPartsFrom is the FROM … WHERE of the batch's parts that still count —
// the SQL twin of activeBatchItems (not scrapped, order item not cancelled) plus
// orders cancelled as a whole. Aliases: bi (part), oi (order item), o (order).
const liveBatchPartsFrom = `FROM batch_items bi
	JOIN order_items oi ON oi.id = bi.order_item_id AND oi.deleted_at IS NULL
	JOIN orders o ON o.id = oi.order_id AND o.deleted_at IS NULL
	WHERE bi.batch_id = batches.id AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL
	AND oi.cancellation_status NOT IN ('SELLER_CANCELLED', 'APPROVED')
	AND o.review_status <> 'CANCELLED'`

// liveBatchPartsSQL selects the batch's parts that still count (EXISTS form).
const liveBatchPartsSQL = `SELECT 1 ` + liveBatchPartsFrom

// handoverDoneCond is the SQL form of the web's "Đã bàn giao" batch badge: QC
// done, at least one live part, and no live part whose order is still in the
// workshop. A batch with nothing live (all scrapped/cancelled) is not "handed over".
var handoverDoneCond = `batches.status = 'QC_PASSED'
	AND EXISTS (` + liveBatchPartsSQL + `)
	AND NOT EXISTS (` + liveBatchPartsSQL + ` AND o.seller_status NOT IN ('HANDED_OFF', 'SHIPPED', 'DELIVERED'))`

// exportedBatchCond: batch "Đã xuất kho" = đúng tập chặng HANDED_OFF + SHIPPED +
// DELIVERED của batchStageSQL (chưa đóng, QC xong, mọi phần còn sống thuộc đơn đã
// rời xưởng). Tổng quan đếm nó theo kỳ, màn Batch lọc nó bằng ?handed_over_from/_to.
var exportedBatchCond = `batches.closed_at IS NULL AND ` + handoverDoneCond

// batchHandedOverAtSQL: lúc batch xuất kho xong = lúc phần còn sống RỜI XƯỞNG SAU
// CÙNG (MAX orders.handed_over_at — mốc đóng một lần khi đơn sang HANDED_OFF, xoá
// khi THE huỷ label trả đơn về xưởng). Phần huỷ ở QC / dòng đơn huỷ không tính:
// một tấm hỏng làm lại ở batch khác không giữ batch cũ "chưa xuất".
const batchHandedOverAtSQL = `(SELECT MAX(o.handed_over_at) ` + liveBatchPartsFrom + `)`

type BatchRepository struct{ db *gorm.DB }

// activeBatchItems drops the parts whose order item was cancelled. It filters
// through the OrderItem association join (rather than a hand-written JOIN) so a
// caller can pull the order item's columns in the same statement — the join is
// already there, and joining order_items twice would be a wasted scan.
// activeBatchItems scopes to parts that still count: the order item is not
// cancelled, and the part was not scrapped after a QC fail. A scrapped part stays
// in its batch as the record of what was actually produced, but it must never
// hold a batch back — the batch that made a defective piece still finishes.
//
// The order item's SKU rides along in the same statement: its size (with the
// material's) is what the batch's sheet count is derived from.
func activeBatchItems(db *gorm.DB) *gorm.DB {
	return db.Joins("OrderItem").Joins("OrderItem.SKU").
		Where(`"OrderItem".cancellation_status NOT IN ?`, []models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}).
		Where("batch_items.scrapped_at IS NULL")
}

// attachPairQuotas loads the DECLARED quota of every (item SKU, batch material)
// pair the given batches hold, in ONE statement,
// and hangs it on each item's SKU as its Materials — so FillMaterialUnits sees
// the number the factory typed instead of the size estimate. The pair rows
// can't ride in the items' SELECT (a has-many), hence the separate query; one
// per list / detail call, never one per item.
func (r *BatchRepository) attachPairQuotas(batches []*models.Batch) error {
	type target struct {
		sku   *models.SKU
		matID uint
	}
	var targets []target
	skuSet := map[uint]bool{}
	matSet := map[uint]bool{}
	collect := func(b *models.Batch) {
		for i := range b.Items {
			it := b.Items[i].OrderItem
			if it == nil || it.SKU == nil {
				continue
			}
			targets = append(targets, target{sku: it.SKU, matID: b.MaterialID})
			skuSet[it.SKU.ID] = true
			matSet[b.MaterialID] = true
		}
	}
	for _, b := range batches {
		collect(b)
	}
	if len(targets) == 0 {
		return nil
	}
	skuIDs := make([]uint, 0, len(skuSet))
	for id := range skuSet {
		skuIDs = append(skuIDs, id)
	}
	matIDs := make([]uint, 0, len(matSet))
	for id := range matSet {
		matIDs = append(matIDs, id)
	}
	var rows []models.SKUMaterial
	if err := r.db.Where("sku_id IN ? AND material_id IN ?", skuIDs, matIDs).Find(&rows).Error; err != nil {
		return err
	}
	byPair := map[[2]uint]models.SKUMaterial{}
	for _, row := range rows {
		byPair[[2]uint{row.SKUID, row.MaterialID}] = row
	}
	for _, t := range targets {
		if row, ok := byPair[[2]uint{t.sku.ID, t.matID}]; ok {
			t.sku.Materials = []models.SKUMaterial{row}
		}
	}
	return nil
}

func (r *BatchRepository) Create(b *models.Batch) error { return r.db.Create(b).Error }
func (r *BatchRepository) Update(b *models.Batch) error { return r.db.Save(b).Error }

func (r *BatchRepository) CreateItems(items []models.BatchItem) error {
	if len(items) == 0 {
		return nil
	}
	return r.db.Create(&items).Error
}

// FindByID loads the full batch-detail payload. The database is remote, so the
// cost here is the NUMBER of statements, not their individual runtime: every
// belongs-to association is folded into its parent's query with Joins instead of
// costing an extra round trip, leaving three statements (batch, links, items)
// for a flat batch — down from up to eleven.
func (r *BatchRepository) FindByID(id uint) (*models.Batch, error) {
	var b models.Batch
	err := r.db.
		// belongs-to associations ride along in the batch's own SELECT…
		Joins("Material").
		Joins("CreatedBy").
		// …and in each has-many's SELECT, instead of one round trip apiece.
		Preload("Links", func(db *gorm.DB) *gorm.DB { return db.Joins("UpdatedBy").Order("kind asc") }).
		Preload("Items", func(db *gorm.DB) *gorm.DB {
			// Seller rides along for the QR label print (tem in tên seller).
			return activeBatchItems(db).Joins("OrderItem.Order").Joins("OrderItem.Order.Seller").Joins("Material").
				Order("batch_items.id asc")
		}).
		First(&b, id).Error
	if err != nil {
		return nil, err
	}
	// STT theo thứ tự tem QR — một nguồn cho bảng, tem và Excel.
	models.NumberBatchItems(b.Items)
	// Số phần đã huỷ: màn chi tiết phải nói được "0 còn lại · 2 đã huỷ" thay vì
	// hiện một batch trông như trống rỗng. Danh sách đã điền sẵn trường này; chi
	// tiết thì chưa, nên batch vừa bị huỷ mở ra không giải thích được gì.
	if scrapped, err := r.ScrappedCounts([]uint{b.ID}); err == nil {
		b.ScrappedCount = scrapped[b.ID]
	}
	if err := r.attachPairQuotas([]*models.Batch{&b}); err != nil {
		return nil, err
	}
	if sellers, err := r.SellersByBatch([]uint{b.ID}); err == nil {
		b.Sellers = sellers[b.ID]
	}
	b.FillMaterialUnits(&b.Material)
	return &b, nil
}

// FindLite loads a batch WITHOUT any association preloads — for status roll-ups
// and guards that only need the batch row itself.
func (r *BatchRepository) FindLite(id uint) (*models.Batch, error) {
	var b models.Batch
	if err := r.db.First(&b, id).Error; err != nil {
		return nil, err
	}
	return &b, nil
}

// UpdateStatusColumn writes only the batch's status (plus updated_at), so a
// roll-up can't clobber concurrent edits to other batch fields.
func (r *BatchRepository) UpdateStatusColumn(id uint, status models.InternalStatus) error {
	return r.db.Model(&models.Batch{}).Where("id = ?", id).Update("status", status).Error
}

// UpdateBatchItemStatus writes only a batch item's status (plus updated_at).
func (r *BatchRepository) UpdateBatchItemStatus(id uint, status models.InternalStatus) error {
	return r.db.Model(&models.BatchItem{}).Where("id = ?", id).Update("status", status).Error
}

// UpdateBatchItemStatuses moves many parts to the same status in one statement.
// The batch cascade used to call UpdateBatchItemStatus in a loop, so a 40-item
// batch paid 40 network round trips to the (remote) database.
func (r *BatchRepository) UpdateBatchItemStatuses(ids []uint, status models.InternalStatus) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.Model(&models.BatchItem{}).Where("id IN ?", ids).Update("status", status).Error
}

// ActiveBatchItemsForBatch returns the batch's parts minus those whose order item
// was cancelled — the exact set a status cascade may touch. The cancellation
// filter rides on the join, so callers no longer need a second lookup.
func (r *BatchRepository) ActiveBatchItemsForBatch(batchID uint) ([]models.BatchItem, error) {
	var items []models.BatchItem
	err := activeBatchItems(r.db).Where("batch_items.batch_id = ?", batchID).Find(&items).Error
	return items, err
}

// BatchIDsForOrder returns the distinct batches holding any line of an order.
// Cancelling an order takes its parts out of every batch it was scheduled into,
// and each of those batches then has to re-derive its own status from what is
// left — this is how the caller learns which ones to roll up. Call it BEFORE the
// lines are marked cancelled: afterwards the join no longer finds them.
func (r *BatchRepository) BatchIDsForOrder(orderID uint) ([]uint, error) {
	var ids []uint
	err := r.db.Model(&models.BatchItem{}).
		Distinct("batch_items.batch_id").
		Joins("JOIN order_items ON order_items.id = batch_items.order_item_id").
		Where("order_items.order_id = ?", orderID).
		Pluck("batch_items.batch_id", &ids).Error
	return ids, err
}

// BatchIDsForOrderItem is the single-line counterpart of BatchIDsForOrder, for a
// per-product cancellation.
func (r *BatchRepository) BatchIDsForOrderItem(itemID uint) ([]uint, error) {
	var ids []uint
	err := r.db.Model(&models.BatchItem{}).
		Distinct("batch_id").
		Where("order_item_id = ?", itemID).
		Pluck("batch_id", &ids).Error
	return ids, err
}

// LinkKindsForBatch returns which production links a batch has (PRINT / CUT).
// The guard on entering fabrication only needs their presence, not the rows.
func (r *BatchRepository) LinkKindsForBatch(batchID uint) ([]models.BatchLinkKind, error) {
	var kinds []models.BatchLinkKind
	err := r.db.Model(&models.BatchLink{}).Where("batch_id = ?", batchID).Pluck("kind", &kinds).Error
	return kinds, err
}

func (r *BatchRepository) FindByCode(code string) (*models.Batch, error) {
	var b models.Batch
	if err := r.db.Preload("Material").Where("code = ?", code).First(&b).Error; err != nil {
		return nil, err
	}
	return &b, nil
}

func (r *BatchRepository) baseQuery(f BatchFilter) *gorm.DB {
	q := r.db.Model(&models.Batch{})
	if f.Site != "" {
		q = q.Where("batches.production_site = ?", f.Site)
	}
	if f.ProductionSite != "" {
		q = q.Where("batches.production_site = ?", f.ProductionSite)
	}
	if f.Overdue {
		c, a := BatchOverdueSQL(f.Deadlines, f.Now)
		q = q.Where(c, a...)
	}
	if cond, ok := FinishingBatchSQL(f.Finishing); ok {
		q = q.Where(cond)
	}
	if f.MaterialID != nil {
		q = q.Where("material_id = ?", *f.MaterialID)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if cond, args, ok := batchStatusCond(f.Statuses); ok {
		q = q.Where(cond, args...)
	}
	if stages := normalizeTokens(f.Stages); len(stages) > 0 {
		q = q.Where("("+batchStageSQL+") IN ?", stages)
	}
	if f.Priority != "" {
		q = q.Where("priority = ?", f.Priority)
	}
	if f.DateFrom != nil {
		q = q.Where("created_at >= ?", *f.DateFrom)
	}
	if f.DateBefore != nil {
		q = q.Where("created_at < ?", *f.DateBefore)
	}
	if f.ExcludeClosed {
		q = q.Where("closed_at IS NULL")
	}
	switch f.Files {
	case "ready":
		q = q.Where(filesReadyCond)
	case "missing":
		q = q.Where("batches.status = 'PENDING' AND NOT (" + filesReadyCond + ")")
	}
	switch f.Handover {
	case "done":
		q = q.Where(handoverDoneCond)
	case "pending":
		q = q.Where("batches.status = 'QC_PASSED' AND NOT (" + handoverDoneCond + ")")
	}
	if f.HandedOverFrom != nil || f.HandedOverBefore != nil {
		q = q.Where(exportedBatchCond)
		if f.HandedOverFrom != nil {
			q = q.Where(batchHandedOverAtSQL+" >= ?", *f.HandedOverFrom)
		}
		if f.HandedOverBefore != nil {
			q = q.Where(batchHandedOverAtSQL+" < ?", *f.HandedOverBefore)
		}
	}
	if code := strings.TrimSpace(f.Code); code != "" {
		q = q.Where("batches.id IN (?)", r.db.Model(&models.BatchItem{}).
			Select("batch_items.batch_id").
			Joins("JOIN order_items ON order_items.id = batch_items.order_item_id").
			Joins("JOIN orders ON orders.id = order_items.order_id").
			Where("orders.internal_code = ? OR order_items.internal_code = ?", code, code))
	}
	if key := batchCodeKey(f.BatchCode); key != "" {
		// Đúng mã batch (xem batch_code_match.go): "1909" không còn ra #101909.
		q = q.Where(batchCodeEqualsSQL, key)
	}
	if term := strings.TrimSpace(f.Q); term != "" {
		like := "%" + strings.ToLower(strings.TrimPrefix(term, "#")) + "%"
		q = q.Where("LOWER(batches.code) LIKE ? OR batches.id IN (?)", like,
			r.db.Model(&models.BatchItem{}).
				Select("batch_items.batch_id").
				Joins("JOIN order_items ON order_items.id = batch_items.order_item_id").
				Joins("JOIN orders ON orders.id = order_items.order_id").
				Joins("LEFT JOIN sellers ON sellers.id = orders.seller_id").
				Where("orders.internal_code = ? OR order_items.internal_code = ? OR LOWER(orders.store_order_id) LIKE ? OR LOWER(sellers.name) LIKE ?",
					term, term, like, like))
	}
	if f.SellerID != nil || len(f.SellerIDs) > 0 || strings.TrimSpace(f.StoreOrder) != "" || strings.TrimSpace(f.SKU) != "" {
		sub := r.db.Model(&models.BatchItem{}).
			Select("batch_items.batch_id").
			Joins("JOIN order_items ON order_items.id = batch_items.order_item_id").
			Joins("JOIN orders ON orders.id = order_items.order_id")
		if f.SellerID != nil {
			sub = sub.Where("orders.seller_id = ?", *f.SellerID)
		}
		if len(f.SellerIDs) > 0 {
			// A batch holding goods of seller A and B still comes back once: the
			// outer filter is "batches.id IN (sub)", not a join.
			sub = sub.Where("orders.seller_id IN ?", f.SellerIDs)
		}
		if so := strings.TrimSpace(f.StoreOrder); so != "" {
			sub = sub.Where("LOWER(orders.store_order_id) LIKE ?", "%"+strings.ToLower(so)+"%")
		}
		if sku := strings.TrimSpace(f.SKU); sku != "" {
			sub = sub.Where(`LOWER(order_items.sku_code) LIKE ? ESCAPE '\'`, "%"+likeEscape(strings.ToLower(sku))+"%")
		}
		q = q.Where("batches.id IN (?)", sub)
	}
	return q
}

func (r *BatchRepository) List(f BatchFilter) ([]models.Batch, int64, error) {
	var rows []models.Batch
	var total int64
	r.baseQuery(f).Count(&total)
	order := "id desc"
	if f.Sort == BatchSortOldest {
		order = "id asc"
	}
	err := r.baseQuery(f).
		Preload("Material").
		Preload("CreatedBy").
		Preload("Links").
		Preload("Items", activeBatchItems).
		Order(order).
		Limit(f.PageSize).Offset(f.Offset()).Find(&rows).Error
	if err != nil {
		return rows, total, err
	}
	// A batch can legitimately show zero items — every piece it made was scrapped
	// at QC. Ship the scrapped count alongside so the screen says why instead of
	// looking broken.
	ids := make([]uint, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].ID)
	}
	scrapped, err := r.ScrappedCounts(ids)
	if err != nil {
		return rows, total, err
	}
	ptrs := make([]*models.Batch, 0, len(rows))
	for i := range rows {
		ptrs = append(ptrs, &rows[i])
	}
	if err := r.attachPairQuotas(ptrs); err != nil {
		return rows, total, err
	}
	handed, err := r.handedOverIDs(ids)
	if err != nil {
		return rows, total, err
	}
	sellers, err := r.SellersByBatch(ids)
	if err != nil {
		return rows, total, err
	}
	stages, err := r.stagesByID(ids)
	if err != nil {
		return rows, total, err
	}
	for i := range rows {
		rows[i].Stage = stages[rows[i].ID]
		rows[i].Sellers = sellers[rows[i].ID]
		rows[i].ScrappedCount = scrapped[rows[i].ID]
		rows[i].HandedOver = handed[rows[i].ID]
		rows[i].FillMaterialUnits(&rows[i].Material)
	}
	return rows, total, nil
}

// SellersByBatch trả các seller có hàng (còn sống) trong từng batch: MỘT câu
// SELECT DISTINCT cho cả trang, không N+1. Mỗi batch luôn có slice (rỗng nếu
// đơn không gắn seller) để JSON ra [] chứ không null.
func (r *BatchRepository) SellersByBatch(batchIDs []uint) (map[uint][]models.BatchSeller, error) {
	out := map[uint][]models.BatchSeller{}
	for _, id := range batchIDs {
		out[id] = []models.BatchSeller{}
	}
	if len(batchIDs) == 0 {
		return out, nil
	}
	type row struct {
		BatchID uint
		ID      uint
		Code    string
		Name    string
	}
	var rows []row
	err := r.db.Model(&models.BatchItem{}).
		Select("DISTINCT batch_items.batch_id AS batch_id, sellers.id AS id, sellers.code AS code, sellers.name AS name").
		Joins("JOIN order_items ON order_items.id = batch_items.order_item_id").
		Joins("JOIN orders ON orders.id = order_items.order_id").
		Joins("JOIN sellers ON sellers.id = orders.seller_id").
		Where("batch_items.batch_id IN ? AND batch_items.scrapped_at IS NULL", batchIDs).
		Where("order_items.cancellation_status NOT IN ?", []models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}).
		Order("batch_items.batch_id, sellers.name, sellers.id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, x := range rows {
		out[x.BatchID] = append(out[x.BatchID], models.BatchSeller{ID: x.ID, Code: x.Code, Name: x.Name})
	}
	return out, nil
}

// handedOverIDs returns which of the given batches are fully handed over (see
// handoverDoneCond), in one statement.
func (r *BatchRepository) handedOverIDs(ids []uint) (map[uint]bool, error) {
	out := map[uint]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	var found []uint
	if err := r.db.Model(&models.Batch{}).Where("batches.id IN ?", ids).
		Where(handoverDoneCond).Pluck("batches.id", &found).Error; err != nil {
		return nil, err
	}
	for _, id := range found {
		out[id] = true
	}
	return out, nil
}

// ---------- Batch links (print / cut) ----------

// FindLink returns the live link of a given kind for a batch, or gorm.ErrRecordNotFound.
// PendingLinkTargets lists the batches a designer can still attach production
// files to: PENDING and not closed. Ordered by id so the exported sheet is
// stable between downloads.
func (r *BatchRepository) PendingLinkTargets() ([]models.Batch, error) {
	var rows []models.Batch
	err := r.db.Preload("Material").Preload("Links").
		Where("closed_at IS NULL AND status = ?", models.StatusPending).
		Order("id").Find(&rows).Error
	return rows, err
}

// LinkImportRefs loads the batches an Excel import references — material and
// links preloaded — keyed by id so file rows resolve by identifier, never by
// position.
func (r *BatchRepository) LinkImportRefs(ids []uint) (map[uint]*models.Batch, error) {
	ids = dedupeIDs(ids)
	out := make(map[uint]*models.Batch, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []models.Batch
	if err := r.db.Preload("Material").Preload("Links").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		out[rows[i].ID] = &rows[i]
	}
	return out, nil
}

// IDsByCodes maps batch codes ("#101198") to ids among live batches. Codes are
// unique, so a code names at most one batch; an unknown code is simply absent.
func (r *BatchRepository) IDsByCodes(codes []string) (map[string]uint, error) {
	out := make(map[string]uint, len(codes))
	if len(codes) == 0 {
		return out, nil
	}
	var rows []struct {
		ID   uint
		Code string
	}
	if err := r.db.Model(&models.Batch{}).Select("id", "code").Where("code IN ?", codes).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.Code] = row.ID
	}
	return out, nil
}

// BatchLiveCounts tallies one batch's live parts for the link export/preview.
type BatchLiveCounts struct {
	BatchID  uint
	Items    int
	Products int
}

// LiveItemProductCounts counts, per batch, the parts that still count — not
// scrapped, order item not cancelled — and their product total (Σ quantity,
// each item at least 1).
func (r *BatchRepository) LiveItemProductCounts(ids []uint) (map[uint]BatchLiveCounts, error) {
	ids = dedupeIDs(ids)
	out := make(map[uint]BatchLiveCounts, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []BatchLiveCounts
	err := r.db.Model(&models.BatchItem{}).
		Select("batch_items.batch_id AS batch_id, COUNT(*) AS items, "+
			"SUM(CASE WHEN order_items.quantity < 1 THEN 1 ELSE order_items.quantity END) AS products").
		Joins("JOIN order_items ON order_items.id = batch_items.order_item_id AND order_items.deleted_at IS NULL").
		Where("batch_items.batch_id IN ? AND batch_items.scrapped_at IS NULL", ids).
		Where("order_items.cancellation_status NOT IN ?",
			[]models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}).
		Group("batch_items.batch_id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.BatchID] = row
	}
	return out, nil
}

func (r *BatchRepository) FindLink(batchID uint, kind models.BatchLinkKind) (*models.BatchLink, error) {
	var l models.BatchLink
	if err := r.db.Where("batch_id = ? AND kind = ?", batchID, kind).First(&l).Error; err != nil {
		return nil, err
	}
	return &l, nil
}

func (r *BatchRepository) CreateLink(l *models.BatchLink) error { return r.db.Create(l).Error }
func (r *BatchRepository) UpdateLink(l *models.BatchLink) error { return r.db.Save(l).Error }

// LinksForBatch lists a batch's links (print/cut), with the updater preloaded.
func (r *BatchRepository) LinksForBatch(batchID uint) ([]models.BatchLink, error) {
	var rows []models.BatchLink
	err := r.db.Preload("UpdatedBy").Where("batch_id = ?", batchID).Order("kind asc").Find(&rows).Error
	return rows, err
}

// ---------- Batch items ----------

func (r *BatchRepository) FindBatchItemByID(id uint) (*models.BatchItem, error) {
	var bi models.BatchItem
	err := r.db.Preload("OrderItem.Order").Preload("Material").Preload("Batch").First(&bi, id).Error
	if err != nil {
		return nil, err
	}
	return &bi, nil
}

func (r *BatchRepository) UpdateBatchItem(bi *models.BatchItem) error { return r.db.Save(bi).Error }

func (r *BatchRepository) BatchItemsForOrderItem(orderItemID uint) ([]models.BatchItem, error) {
	var items []models.BatchItem
	err := r.db.Preload("Batch").Preload("Material").
		Where("order_item_id = ?", orderItemID).Find(&items).Error
	return items, err
}

// LiveBatchItemsForOrderItem returns only the parts still in play (not scrapped),
// newest attempt included — what QC scans and the status roll-up work on.
func (r *BatchRepository) LiveBatchItemsForOrderItem(orderItemID uint) ([]models.BatchItem, error) {
	var items []models.BatchItem
	err := r.db.Preload("Batch").Preload("Material").
		Where("order_item_id = ? AND scrapped_at IS NULL", orderItemID).Find(&items).Error
	return items, err
}

// NextAttempt returns the attempt number a new production part for this
// (item, material) must carry: one past the highest ever used, so re-making a
// piece never collides with the row that recorded the failed one.
func (r *BatchRepository) NextAttempt(orderItemID, materialID uint) (int, error) {
	var maxAttempt *int
	err := r.db.Model(&models.BatchItem{}).
		Where("order_item_id = ? AND material_id = ?", orderItemID, materialID).
		Select("MAX(attempt)").Scan(&maxAttempt).Error
	if err != nil {
		return 0, err
	}
	if maxAttempt == nil {
		return 1, nil
	}
	return *maxAttempt + 1, nil
}

// NextAttempts returns, per order item, the attempt number a NEW part for this
// material must carry (highest used + 1, or 1 if never produced). One query for
// a whole batch instead of a lookup per item.
func (r *BatchRepository) NextAttempts(materialID uint, orderItemIDs []uint) (map[uint]int, error) {
	out := map[uint]int{}
	if len(orderItemIDs) == 0 {
		return out, nil
	}
	type row struct {
		OrderItemID uint
		MaxAttempt  int
	}
	var rows []row
	err := r.db.Model(&models.BatchItem{}).
		Select("order_item_id, MAX(attempt) AS max_attempt").
		Where("material_id = ? AND order_item_id IN ?", materialID, orderItemIDs).
		Group("order_item_id").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, x := range rows {
		out[x.OrderItemID] = x.MaxAttempt + 1
	}
	return out, nil
}

// CloseIfNothingLeft closes a batch that still has parts on paper but none that
// will ever be produced — every one of them was scrapped at QC. Returns whether
// it closed the batch. Idempotent: a batch already closed, or one that still has
// live parts, is left alone. A batch with NO parts at all (freshly created, items
// not attached yet) is also left alone — that is a different situation.
func (r *BatchRepository) CloseIfNothingLeft(batchID uint, reason string, at time.Time) (bool, error) {
	var total, live int64
	if err := r.db.Model(&models.BatchItem{}).Where("batch_id = ?", batchID).Count(&total).Error; err != nil {
		return false, err
	}
	if total == 0 {
		return false, nil
	}
	if err := r.db.Model(&models.BatchItem{}).
		Where("batch_id = ? AND scrapped_at IS NULL", batchID).Count(&live).Error; err != nil {
		return false, err
	}
	if live > 0 {
		return false, nil
	}
	res := r.db.Model(&models.Batch{}).
		Where("id = ? AND closed_at IS NULL", batchID).
		Updates(map[string]any{"closed_at": at, "close_reason": reason})
	return res.RowsAffected > 0, res.Error
}

// ScrappedCounts returns how many parts each batch has written off, so a list can
// explain a batch that shows zero remaining items. One grouped query per page.
func (r *BatchRepository) ScrappedCounts(batchIDs []uint) (map[uint]int, error) {
	out := map[uint]int{}
	if len(batchIDs) == 0 {
		return out, nil
	}
	type row struct {
		BatchID uint
		N       int
	}
	var rows []row
	err := r.db.Model(&models.BatchItem{}).
		Select("batch_id, COUNT(*) AS n").
		Where("batch_id IN ? AND scrapped_at IS NOT NULL", batchIDs).
		Group("batch_id").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, x := range rows {
		out[x.BatchID] = x.N
	}
	return out, nil
}

// ScrapBatchItem writes a part off after a QC fail.
func (r *BatchRepository) ScrapBatchItem(id uint, reason string, byID *uint, at time.Time) error {
	return r.db.Model(&models.BatchItem{}).Where("id = ?", id).Updates(map[string]any{
		"scrapped_at":    at,
		"scrap_reason":   reason,
		"scrapped_by_id": byID,
	}).Error
}

// BatchItemsForBatch returns the parts that still count for the batch's status —
// scrapped ones are excluded, otherwise a batch with one QC-failed piece could
// never reach QC_PASSED and would sit on the production board forever. Parts
// whose order line was cancelled drop out for the same reason: nobody is going to
// print a cancelled product, so leaving it in would pin the batch at PENDING.
func (r *BatchRepository) BatchItemsForBatch(batchID uint) ([]models.BatchItem, error) {
	var items []models.BatchItem
	err := activeBatchItems(r.db).
		Where("batch_items.batch_id = ? AND batch_items.scrapped_at IS NULL", batchID).
		Find(&items).Error
	return items, err
}

// AllBatchItemsForBatch returns every part INCLUDING scrapped ones — for the
// batch detail screen, which must still show what was made and written off.
func (r *BatchRepository) AllBatchItemsForBatch(batchID uint) ([]models.BatchItem, error) {
	var items []models.BatchItem
	err := r.db.Where("batch_id = ?", batchID).Find(&items).Error
	return items, err
}

// BatchItemStatusesForOrderItems returns, per order item, the statuses of all
// its batch parts — the only inputs the item status roll-up needs. One query
// for any number of items.
func (r *BatchRepository) BatchItemStatusesForOrderItems(orderItemIDs []uint) (map[uint][]models.InternalStatus, error) {
	out := map[uint][]models.InternalStatus{}
	if len(orderItemIDs) == 0 {
		return out, nil
	}
	type row struct {
		OrderItemID uint
		Status      models.InternalStatus
	}
	var rows []row
	err := r.db.Model(&models.BatchItem{}).
		Select("order_item_id, status").
		// Scrapped parts are history, not work in progress: an item whose failed
		// part was written off is back to "needs producing", not stuck at CUT.
		Where("order_item_id IN ? AND scrapped_at IS NULL", orderItemIDs).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.OrderItemID] = append(out[r.OrderItemID], r.Status)
	}
	return out, nil
}

// BatchItemStatusesForBatches is the batch-side mirror of the above: per batch,
// the statuses of the parts that still count. One query for any number of
// batches, so a roll-up over several batches at once stops costing a query each.
func (r *BatchRepository) BatchItemStatusesForBatches(batchIDs []uint) (map[uint][]models.InternalStatus, error) {
	out := map[uint][]models.InternalStatus{}
	if len(batchIDs) == 0 {
		return out, nil
	}
	type row struct {
		BatchID uint
		Status  models.InternalStatus
	}
	var rows []row
	err := activeBatchItems(r.db).Model(&models.BatchItem{}).
		Select("batch_items.batch_id, batch_items.status").
		Where("batch_items.batch_id IN ?", batchIDs).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.BatchID] = append(out[r.BatchID], r.Status)
	}
	return out, nil
}

// FindLiteMany is FindLite for a set: the bare batch rows (no associations) a
// roll-up needs to compare current status and find parents, in one query.
func (r *BatchRepository) FindLiteMany(ids []uint) ([]models.Batch, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []models.Batch
	err := r.db.Where("id IN ?", ids).Find(&rows).Error
	return rows, err
}

// UpdateStatusColumns is UpdateStatusColumn for every batch landing on the same
// status — one statement instead of one per batch.
func (r *BatchRepository) UpdateStatusColumns(ids []uint, status models.InternalStatus) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.Model(&models.Batch{}).Where("id IN ?", ids).Update("status", status).Error
}

// ExistingMaterialKeys returns the set of order_item_id|material_id pairs already
// scheduled, so the batch creator can skip duplicates instead of failing the unique index.
func (r *BatchRepository) ExistingActiveItemMaterial(orderItemIDs []uint) (map[uint]map[uint]bool, error) {
	out := map[uint]map[uint]bool{}
	if len(orderItemIDs) == 0 {
		return out, nil
	}
	var rows []models.BatchItem
	// scrapped_at IS NULL — a part written off after a QC fail is NOT an active
	// schedule. Counting it here was what made a re-made product look "already
	// batched" and kept it out of every new batch, while the create-batch picker
	// (which ignores scrapped parts) happily offered it: the two disagreed and the
	// user got "no eligible items" for an item the screen had just listed.
	if err := r.db.Where("order_item_id IN ? AND scrapped_at IS NULL", orderItemIDs).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, bi := range rows {
		if out[bi.OrderItemID] == nil {
			out[bi.OrderItemID] = map[uint]bool{}
		}
		out[bi.OrderItemID][bi.MaterialID] = true
	}
	return out, nil
}

// SKUProductionPart is one live production part (not scrapped, not deleted) of
// a product that is still being made: order in the workshop (PRODUCTION), line
// not cancelled. Read per SKU so a change of the SKU's materials can say how
// many products it touches and on which sheets (#6380).
type SKUProductionPart struct {
	SKUID        uint                  `gorm:"column:sku_id"`
	OrderItemID  uint                  `gorm:"column:order_item_id"`
	MaterialID   uint                  `gorm:"column:material_id"`
	MaterialCode string                `gorm:"column:material_code"`
	MaterialName string                `gorm:"column:material_name"`
	BatchCode    string                `gorm:"column:batch_code"`
	Status       models.InternalStatus `gorm:"column:status"`
}

// InProductionPartsForSKUs lists, in one statement, the live parts of every
// product of the given SKUs that has not left the workshop yet. A packed or
// handed-off order is out on purpose: the create-batch pool never offers it
// again (designReadyUnbatchedSubquery), so a SKU material edit cannot reopen it.
func (r *BatchRepository) InProductionPartsForSKUs(skuIDs []uint) ([]SKUProductionPart, error) {
	var rows []SKUProductionPart
	if len(skuIDs) == 0 {
		return rows, nil
	}
	err := r.db.Table("batch_items bi").
		Select("oi.sku_id AS sku_id, bi.order_item_id AS order_item_id, bi.material_id AS material_id, "+
			"m.code AS material_code, m.name AS material_name, b.code AS batch_code, bi.status AS status").
		Joins("JOIN order_items oi ON oi.id = bi.order_item_id AND oi.deleted_at IS NULL").
		Joins("JOIN orders o ON o.id = oi.order_id AND o.deleted_at IS NULL").
		Joins("JOIN batches b ON b.id = bi.batch_id AND b.deleted_at IS NULL").
		Joins("JOIN materials m ON m.id = bi.material_id").
		Where("bi.deleted_at IS NULL AND bi.scrapped_at IS NULL").
		Where("oi.sku_id IN ?", skuIDs).
		Where("oi.cancellation_status NOT IN ?",
			[]models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}).
		Where("o.seller_status = ?", models.SellerStatusProduction).
		Where("o.review_status <> ?", models.ReviewCancelled).
		Order("bi.id").
		Scan(&rows).Error
	return rows, err
}

// ---------- Batch delete ----------

// StartedPartCount counts parts across the given batches that production has
// already touched — status beyond PENDING, or written off at QC. Cancelled lines
// are counted too — their part can only have advanced if production ran. Batch
// scrap uses it to send a never-started batch to delete instead; the delete
// guard itself now reads PartsForDelete, because it must tell a produced part of
// an approved-cancelled line (deletable) from one of a live line (blocked).
func (r *BatchRepository) StartedPartCount(batchIDs []uint) (int64, error) {
	var n int64
	err := r.db.Model(&models.BatchItem{}).
		Where("batch_id IN ? AND (status <> ? OR scrapped_at IS NOT NULL)", batchIDs, models.StatusPending).
		Count(&n).Error
	return n, err
}

// BatchDeletePart là một phần sản xuất đúng như cửa chặn xoá batch và nhật ký
// BATCH_DELETE cần thấy: trạng thái phần, có bị ghi bỏ không, và dòng đơn của
// nó đã được duyệt huỷ chưa.
type BatchDeletePart struct {
	ID          uint                  `json:"batch_item_id"`
	BatchID     uint                  `json:"batch_id"`
	OrderItemID uint                  `json:"order_item_id"`
	ItemCode    string                `json:"item_code"`
	MaterialID  uint                  `json:"material_id"`
	Attempt     int                   `json:"attempt"`
	Status      models.InternalStatus `json:"status"`
	Scrapped    bool                  `json:"scrapped"`
	// CancellationStatus của dòng đơn; rỗng khi dòng đơn không còn (đã xoá).
	CancellationStatus models.CancellationStatus `json:"cancellation_status"`
}

// Started: sản xuất đã chạm tới phần này — qua PENDING, hoặc đã ghi bỏ ở QC.
// Cùng định nghĩa với StartedPartCount.
func (p BatchDeletePart) Started() bool {
	return p.Status != models.StatusPending || p.Scrapped
}

// CancelApproved: dòng đơn của phần đã được duyệt huỷ.
func (p BatchDeletePart) CancelApproved() bool {
	return p.CancellationStatus == models.CancellationApproved
}

// PartsForDelete đọc mọi phần (còn sống hay đã ghi bỏ) của các batch, kèm mã và
// trạng thái huỷ của dòng đơn, trong MỘT câu. Dòng đơn đã xoá mềm thì
// cancellation_status rỗng — cửa chặn coi như chưa huỷ, tức là chặn.
func (r *BatchRepository) PartsForDelete(batchIDs []uint) ([]BatchDeletePart, error) {
	var rows []BatchDeletePart
	if len(batchIDs) == 0 {
		return rows, nil
	}
	err := r.db.Table("batch_items").
		Select("batch_items.id, batch_items.batch_id, batch_items.order_item_id, "+
			"batch_items.material_id, batch_items.attempt, batch_items.status, "+
			"batch_items.scrapped_at IS NOT NULL AS scrapped, "+
			"COALESCE(order_items.internal_code, '') AS item_code, "+
			"COALESCE(order_items.cancellation_status, '') AS cancellation_status").
		Joins("LEFT JOIN order_items ON order_items.id = batch_items.order_item_id AND order_items.deleted_at IS NULL").
		Where("batch_items.batch_id IN ? AND batch_items.deleted_at IS NULL", batchIDs).
		Order("batch_items.id").
		Scan(&rows).Error
	return rows, err
}

// OrderItemIDsForBatches returns the distinct order items scheduled into any of
// the given batches. Collect it BEFORE HardDeleteBatchItems — afterwards the
// mapping is gone and the caller can no longer learn which items to roll up.
func (r *BatchRepository) OrderItemIDsForBatches(batchIDs []uint) ([]uint, error) {
	var ids []uint
	err := r.db.Model(&models.BatchItem{}).
		Distinct("order_item_id").
		Where("batch_id IN ?", batchIDs).
		Pluck("order_item_id", &ids).Error
	return ids, err
}

// HardDeleteBatchItems removes the batches' parts for real (Unscoped), not via
// soft delete. idx_item_material_attempt has no deleted_at predicate, so a
// soft-deleted row keeps occupying the (item, material, attempt) slot while
// NextAttempts — which never sees soft-deleted rows — hands the next batch the
// same attempt number: re-batching the item would then die on a duplicate key.
func (r *BatchRepository) HardDeleteBatchItems(batchIDs []uint) error {
	return r.db.Unscoped().Where("batch_id IN ?", batchIDs).Delete(&models.BatchItem{}).Error
}

// HardDeletePendingBatchItems là HardDeleteBatchItems cho MỘT VÀI phần của một
// batch ("Bỏ khỏi batch", anh Kiên 01/12): xoá thật (Unscoped) đúng lý do ở trên
// — để lại dòng xoá mềm thì lần gom batch sau đụng idx_item_material_attempt. Điều
// kiện lặp lại cửa chặn ngay trong câu lệnh (đúng batch, còn PENDING, chưa ghi
// bỏ), nên một phần vừa bị đẩy sang "Đã in" giữa lúc đọc và lúc xoá không bao giờ
// bị xoá; caller so RowsAffected với số phần định xoá để biết mình tới sau.
func (r *BatchRepository) HardDeletePendingBatchItems(batchID uint, ids []uint) (int64, error) {
	ids = dedupeIDs(ids)
	if len(ids) == 0 {
		return 0, nil
	}
	res := r.db.Unscoped().
		Where("batch_id = ? AND id IN ? AND status = ? AND scrapped_at IS NULL", batchID, ids, models.StatusPending).
		Delete(&models.BatchItem{})
	return res.RowsAffected, res.Error
}

// SoftDeleteLinks removes the batches' print/cut links. Soft delete is safe
// here: idx_batch_link_kind is partial on deleted_at IS NULL.
func (r *BatchRepository) SoftDeleteLinks(batchIDs []uint) error {
	return r.db.Where("batch_id IN ?", batchIDs).Delete(&models.BatchLink{}).Error
}

// SoftDeleteBatches removes the batch headers. Soft delete keeps the row (and
// its code) findable for audit; codes derive from the ID sequence, so a deleted
// code is never reissued and the unique index never collides.
func (r *BatchRepository) SoftDeleteBatches(ids []uint) error {
	return r.db.Where("id IN ?", ids).Delete(&models.Batch{}).Error
}

// ---------- Status history ----------

type StatusHistoryRepository struct{ db *gorm.DB }

func (r *StatusHistoryRepository) Create(h *models.StatusHistory) error { return r.db.Create(h).Error }

// CreateBulk inserts many history rows in one statement — used by cascades that
// previously wrote one INSERT per affected batch item.
//
// Careful with large row counts: the statement carries 7 placeholders PER ROW,
// so a 1000-row call builds (and, with PrepareStmt on, makes Postgres parse) a
// 7000-placeholder INSERT — measured at ~1.4s against a remote database, and
// never reused because every distinct row count is a different statement. When
// the rows can be derived from a table the database already has, prefer
// RecordEntityTransition below, whose statement size is constant.
func (r *StatusHistoryRepository) CreateBulk(rows []models.StatusHistory) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.Create(&rows).Error
}

// RecordEntityTransition writes one history row per row matched by `source`,
// reading each entity's id and CURRENT status straight out of its own table via
// INSERT…SELECT. Nothing but the note and actor crosses the wire, so the
// statement stays a few hundred bytes — and one reusable prepared statement —
// whether it covers 5 entities or 5000.
//
// `source` must select exactly two columns: the entity id and its from-status.
// It has to be evaluated BEFORE the caller's UPDATE, while the old status is
// still there; running both under the same WHERE guard inside one transaction
// keeps history and the status change in lockstep even when a concurrent writer
// decides some of the entities first.
// `at` is bound as a parameter rather than read from the database's own clock,
// so the statement runs unchanged on Postgres and on the SQLite the tests use,
// and the history timestamp matches the one stamped on the entity itself.
func (r *StatusHistoryRepository) RecordEntityTransition(
	entityType models.EntityType, to string, actorID *uint, note string, at time.Time, source *gorm.DB,
) error {
	sql := `INSERT INTO status_histories
		(created_at, updated_at, entity_type, entity_id, from_status, to_status, changed_by_id, note)
		SELECT ?, ?, ?, src.entity_id, src.from_status, ?, ?, ? FROM (?) AS src`
	return r.db.Exec(sql, at, at, string(entityType), to, actorID, note, source).Error
}

func (r *StatusHistoryRepository) ListForEntity(entityType models.EntityType, entityID uint) ([]models.StatusHistory, error) {
	var rows []models.StatusHistory
	err := r.db.Where("entity_type = ? AND entity_id = ?", entityType, entityID).
		Order("id asc").Find(&rows).Error
	return rows, err
}

// ---------- QC records ----------

type QCRepository struct{ db *gorm.DB }

func (r *QCRepository) Create(q *models.QCRecord) error { return r.db.Create(q).Error }

// CreateBulk writes one QC record per production part in a single statement. A
// combo product is checked once but recorded per part, so the per-part loop it
// replaces cost one round trip per material — paid while the operator stands at
// the scanner waiting for the next item.
func (r *QCRepository) CreateBulk(rows []models.QCRecord) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.Create(&rows).Error
}

func (r *QCRepository) ListForItem(orderItemID uint) ([]models.QCRecord, error) {
	var rows []models.QCRecord
	err := r.db.Where("order_item_id = ?", orderItemID).Order("id desc").Find(&rows).Error
	return rows, err
}

// ListByEntities returns the history rows of the given entities, oldest first.
// Served by idx_status_hist_entity (entity_type, entity_id).
func (r *StatusHistoryRepository) ListByEntities(entityType models.EntityType, ids []uint) ([]models.StatusHistory, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []models.StatusHistory
	err := r.db.Where("entity_type = ? AND entity_id IN ?", entityType, ids).Order("id asc").Find(&rows).Error
	return rows, err
}

// BatchPartsOfItems lists every non-deleted batch part (scrapped ones too: the
// moment a product first entered a batch does not change when a part is later
// scrapped) of the given order items. Only the columns the timeline reads.
func (r *BatchRepository) BatchPartsOfItems(itemIDs []uint) ([]models.BatchItem, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	var rows []models.BatchItem
	err := r.db.Select("id", "batch_id", "order_item_id", "created_at").
		Where("order_item_id IN ?", itemIDs).Order("id asc").Find(&rows).Error
	return rows, err
}

// FindBare loads a batch row alone (no items, links or material).
func (r *BatchRepository) FindBare(id uint) (*models.Batch, error) {
	var b models.Batch
	if err := r.db.First(&b, id).Error; err != nil {
		return nil, err
	}
	return &b, nil
}

// likeEscape makes %, _ and \ in user text match themselves inside a LIKE
// pattern that declares ESCAPE '\'.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
