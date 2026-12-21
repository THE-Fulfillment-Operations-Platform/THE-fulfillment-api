package repositories

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

// FinishingRepository: trạm "Chuyển sang hoàn thiện" (anh Kiên 21/12/2026).
type FinishingRepository struct{ db *gorm.DB }

// liveAttemptSQL: lần sản xuất lớn nhất trong các phần còn sống của dòng đơn
// itemIDExpr (0 khi chưa có phần nào).
func liveAttemptSQL(itemIDExpr string) string {
	return `(SELECT COALESCE(MAX(la_bi.attempt), 0) FROM batch_items la_bi
		WHERE la_bi.order_item_id = ` + itemIDExpr + ` AND la_bi.deleted_at IS NULL AND la_bi.scrapped_at IS NULL)`
}

// LiveAttempt trả lần sản xuất hiện tại của sản phẩm.
func (r *FinishingRepository) LiveAttempt(itemID uint) (int, error) {
	var n int
	err := r.db.Raw(`SELECT `+liveAttemptSQL("?"), itemID).Scan(&n).Error
	return n, err
}

// LiveSites: nơi sản xuất của các phần còn sống của sản phẩm.
func (r *FinishingRepository) LiveSites(itemID uint) ([]string, error) {
	var sites []string
	err := r.db.Raw(`SELECT DISTINCT b.production_site FROM batch_items bi
		JOIN batches b ON b.id = bi.batch_id AND b.deleted_at IS NULL
		WHERE bi.order_item_id = ? AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL
		ORDER BY b.production_site`, itemID).Scan(&sites).Error
	return sites, err
}

// FindForAttempt: lần chuyển của sản phẩm ở lần sản xuất attempt (hoặc sau), nil nếu chưa.
func (r *FinishingRepository) FindForAttempt(itemID uint, attempt int) (*models.FinishingTransfer, error) {
	var t models.FinishingTransfer
	err := r.db.Where("order_item_id = ? AND attempt >= ?", itemID, attempt).Order("transferred_at asc").First(&t).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (r *FinishingRepository) Create(t *models.FinishingTransfer) error { return r.db.Create(t).Error }

// FinishingRow là một dòng của hai danh sách trên trạm.
type FinishingRow struct {
	ItemID          uint       `json:"item_id"`
	ItemCode        string     `json:"item_code"`
	OrderID         uint       `json:"order_id"`
	OrderCode       string     `json:"order_code"`
	StoreOrderID    string     `json:"store_order_id"`
	SKUCode         string     `json:"sku_code"`
	Quantity        int        `json:"quantity"`
	ProductionSite  string     `json:"production_site"`
	CutAt           *time.Time `json:"cut_at" gorm:"-"`
	TransferredAt   *time.Time `json:"transferred_at,omitempty"`
	TransferredByID *uint      `json:"-"`
	TransferredBy   string     `json:"transferred_by,omitempty" gorm:"-"`
}

const finishingRowCols = `oi.id AS item_id, oi.internal_code AS item_code, oi.order_id AS order_id,
	o.internal_code AS order_code, o.store_order_id AS store_order_id, oi.sku_code AS sku_code, oi.quantity AS quantity`

// WaitingAtCut: sản phẩm đã cắt xong mọi phần (internal_status = CUT), chưa huỷ,
// còn phần sống trong batch, chưa được chuyển ở lần sản xuất hiện tại. site rỗng = mọi xưởng.
func (r *FinishingRepository) WaitingAtCut(site string, limit int) ([]FinishingRow, error) {
	q := r.db.Table("order_items oi").
		Select(finishingRowCols).
		Joins("JOIN orders o ON o.id = oi.order_id AND o.deleted_at IS NULL").
		Where("oi.deleted_at IS NULL AND oi.internal_status = ?", models.StatusCut).
		Where("oi.cancellation_status NOT IN ?", liveCancelled).
		Where("o.review_status <> ?", models.ReviewCancelled).
		Where(liveAttemptSQL("oi.id") + " > 0").
		Where(`NOT EXISTS (SELECT 1 FROM finishing_transfers ft WHERE ft.order_item_id = oi.id
			AND ft.attempt >= ` + liveAttemptSQL("oi.id") + `)`)
	if site != "" {
		q = q.Where(itemOnSiteSQL("oi.id"), site)
	}
	var rows []FinishingRow
	err := q.Order("oi.id asc").Limit(limit).Scan(&rows).Error
	return rows, err
}

// TransferredSince: các lần chuyển từ since, mới nhất trước. site rỗng = mọi xưởng.
func (r *FinishingRepository) TransferredSince(since time.Time, site string, limit int) ([]FinishingRow, error) {
	q := r.db.Table("finishing_transfers ft").
		Select(finishingRowCols+`, ft.production_site AS production_site, ft.transferred_at AS transferred_at, ft.transferred_by_id AS transferred_by_id`).
		Joins("JOIN order_items oi ON oi.id = ft.order_item_id").
		Joins("JOIN orders o ON o.id = oi.order_id").
		Where("ft.transferred_at >= ?", since)
	if site != "" {
		q = q.Where("ft.production_site = ?", site)
	}
	var rows []FinishingRow
	err := q.Order("ft.transferred_at desc").Limit(limit).Scan(&rows).Error
	return rows, err
}

// ItemSiteLabels: nơi sản xuất (nối "BG, HN") của phần còn sống, theo dòng đơn.
func (r *FinishingRepository) ItemSiteLabels(itemIDs []uint) (map[uint]string, error) {
	out := map[uint]string{}
	if len(itemIDs) == 0 {
		return out, nil
	}
	var pairs []struct {
		OrderItemID    uint
		ProductionSite string
	}
	err := r.db.Raw(`SELECT DISTINCT bi.order_item_id AS order_item_id, b.production_site AS production_site FROM batch_items bi
		JOIN batches b ON b.id = bi.batch_id AND b.deleted_at IS NULL
		WHERE bi.order_item_id IN ? AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL
		ORDER BY b.production_site`, itemIDs).Scan(&pairs).Error
	for _, p := range pairs {
		if out[p.OrderItemID] != "" {
			out[p.OrderItemID] += ", "
		}
		out[p.OrderItemID] += p.ProductionSite
	}
	return out, err
}

// OfItems: mọi lần chuyển của các dòng đơn, cũ nhất trước (dòng thời gian đơn).
func (r *FinishingRepository) OfItems(itemIDs []uint) ([]models.FinishingTransfer, error) {
	var rows []models.FinishingTransfer
	if len(itemIDs) == 0 {
		return rows, nil
	}
	err := r.db.Where("order_item_id IN ?", itemIDs).Order("transferred_at asc").Find(&rows).Error
	return rows, err
}

// ---------- Lọc theo trạng thái hoàn thiện (anh Kiên 22/12/2026) ----------

// Giá trị ?finishing= của danh sách Đơn hàng / Batch sản xuất.
const (
	// FinishingAtCut: đã cắt xong, chưa quét chuyển ở lần sản xuất hiện tại
	// (đúng định nghĩa danh sách "Còn ở khu cắt" của trạm /finishing).
	FinishingAtCut = "at_cut"
	// FinishingTransferred: đã quét chuyển sang hoàn thiện ở lần sản xuất hiện tại.
	FinishingTransferred = "transferred"
)

// NormalizeFinishingFilter: giá trị lạ = không lọc.
func NormalizeFinishingFilter(v string) string {
	switch v {
	case FinishingAtCut, FinishingTransferred:
		return v
	}
	return ""
}

// finishingTransferredSQL: EXISTS — dòng đơn itemIDExpr đã được chuyển ở lần sản
// xuất hiện tại. Đi qua unique index (order_item_id, attempt) của finishing_transfers.
func finishingTransferredSQL(itemIDExpr string) string {
	return `EXISTS (SELECT 1 FROM finishing_transfers ft_f WHERE ft_f.order_item_id = ` + itemIDExpr + `
		AND ft_f.attempt >= ` + liveAttemptSQL(itemIDExpr) + `)`
}

// FinishingItemSQL: điều kiện SQL cho một dòng đơn (cột itemIDExpr, cột trạng thái
// statusExpr) theo mode. Chỉ dòng có phần sống trong batch mới tính (attempt > 0).
// Không có tham số bind. ok = false khi mode rỗng.
func FinishingItemSQL(itemIDExpr, statusExpr, mode string) (string, bool) {
	live := liveAttemptSQL(itemIDExpr) + ` > 0`
	switch mode {
	case FinishingAtCut:
		return `(` + statusExpr + ` = '` + string(models.StatusCut) + `' AND ` + live +
			` AND NOT ` + finishingTransferredSQL(itemIDExpr) + `)`, true
	case FinishingTransferred:
		// IN (bảng chuyển, nhỏ) đứng trước để Postgres đi từ finishing_transfers
		// (semi-join) thay vì soi từng dòng đơn của danh sách lớn.
		return `(` + itemIDExpr + ` IN (SELECT ft_in.order_item_id FROM finishing_transfers ft_in) AND ` +
			live + ` AND ` + finishingTransferredSQL(itemIDExpr) + `)`, true
	}
	return "", false
}

// FinishingBatchSQL: batch (bảng batches) có ít nhất một phần sống mà sản phẩm của
// nó khớp mode (dòng đơn chưa huỷ). ok = false khi mode rỗng.
func FinishingBatchSQL(mode string) (string, bool) {
	cond, ok := FinishingItemSQL("fb_oi.id", "fb_oi.internal_status", mode)
	if !ok {
		return "", false
	}
	return `EXISTS (SELECT 1 FROM batch_items fb_bi
		JOIN order_items fb_oi ON fb_oi.id = fb_bi.order_item_id AND fb_oi.deleted_at IS NULL
		WHERE fb_bi.batch_id = batches.id AND fb_bi.deleted_at IS NULL AND fb_bi.scrapped_at IS NULL
		AND fb_oi.cancellation_status NOT IN ('` + string(models.CancellationSeller) + `', '` + string(models.CancellationApproved) + `')
		AND ` + cond + `)`, true
}

// FinishingCounts: số cho khối "Chuyển hoàn thiện" ở Tổng quan.
type FinishingCounts struct {
	// AtCut: số sản phẩm (dòng đơn) còn ở khu cắt — cùng điều kiện WaitingAtCut.
	AtCut int64 `json:"at_cut"`
	// AtCutStale: trong đó, số món đã cắt xong trước staleBefore (quá 4 tiếng).
	AtCutStale int64 `json:"at_cut_stale"`
	// TransferredToday: số lần chuyển từ 0 giờ hôm nay.
	TransferredToday int64 `json:"transferred_today"`
}

// Counts đếm toàn bộ (không giới hạn 500 như danh sách). site rỗng = mọi xưởng.
func (r *FinishingRepository) Counts(site string, staleBefore, since time.Time) (*FinishingCounts, error) {
	q := r.db.Table("order_items oi").
		Joins("JOIN orders o ON o.id = oi.order_id AND o.deleted_at IS NULL").
		Where("oi.deleted_at IS NULL AND oi.internal_status = ?", models.StatusCut).
		Where("oi.cancellation_status NOT IN ?", liveCancelled).
		Where("o.review_status <> ?", models.ReviewCancelled).
		Where(liveAttemptSQL("oi.id") + " > 0").
		Where(`NOT ` + finishingTransferredSQL("oi.id"))
	if site != "" {
		q = q.Where(itemOnSiteSQL("oi.id"), site)
	}
	// Giờ cắt = lần gần nhất sản phẩm tới CUT (như Board); không rõ giờ cắt thì không tính trễ.
	var row struct {
		AtCut      int64
		AtCutStale int64
	}
	err := q.Select(`COUNT(*) AS at_cut, COALESCE(SUM(CASE WHEN (SELECT MAX(sh.created_at) FROM status_histories sh
		WHERE sh.entity_type = ? AND sh.entity_id = oi.id AND sh.to_status = ?) < ? THEN 1 ELSE 0 END), 0) AS at_cut_stale`,
		models.EntityOrderItem, string(models.StatusCut), staleBefore).Scan(&row).Error
	if err != nil {
		return nil, err
	}
	out := &FinishingCounts{AtCut: row.AtCut, AtCutStale: row.AtCutStale}
	tq := r.db.Table("finishing_transfers ft").Where("ft.transferred_at >= ?", since)
	if site != "" {
		tq = tq.Where("ft.production_site = ?", site)
	}
	if err := tq.Count(&out.TransferredToday).Error; err != nil {
		return nil, err
	}
	return out, nil
}
