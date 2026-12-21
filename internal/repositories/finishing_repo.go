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
