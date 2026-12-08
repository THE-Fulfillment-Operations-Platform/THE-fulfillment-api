package repositories

import (
	"sort"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

// ---------- Nơi sản xuất (anh Kiên 08/12/2026) ----------
//
// Nơi sản xuất nằm trên batch (models/production_site.go). Đơn / sản phẩm không có
// cột riêng: chúng "thuộc" nơi X khi có phần (batch_items) nằm trong một batch của
// nơi X. Tài khoản bị giới hạn nơi chỉ thấy những thứ thoả điều kiện đó — mọi
// danh sách đặt Site vào bộ lọc (không tham số URL nào nới ra được), mọi màn theo
// ID kiểm qua SiteRepository trước khi trả.
//
// Phần đã huỷ ở QC (scrapped) vẫn tính để THẤY: xưởng đã làm ra tấm hỏng đó, bản
// ghi QC trỏ vào nó. "Đơn tách 2 nơi" (chặn xuất kho) thì chỉ tính phần còn sống.

// orderOnSiteSQL: EXISTS — đơn có id = orderIDExpr có phần trong batch của nơi ?
// (một tham số: mã nơi).
func orderOnSiteSQL(orderIDExpr string) string {
	return `EXISTS (SELECT 1 FROM order_items ps_oi
		JOIN batch_items ps_bi ON ps_bi.order_item_id = ps_oi.id AND ps_bi.deleted_at IS NULL
		JOIN batches ps_b ON ps_b.id = ps_bi.batch_id AND ps_b.deleted_at IS NULL
		WHERE ps_oi.order_id = ` + orderIDExpr + ` AND ps_oi.deleted_at IS NULL
		AND ps_b.production_site = ?)`
}

// itemOnSiteSQL: EXISTS — dòng đơn id = itemIDExpr có phần trong batch của nơi ?.
func itemOnSiteSQL(itemIDExpr string) string {
	return `EXISTS (SELECT 1 FROM batch_items ps_bi
		JOIN batches ps_b ON ps_b.id = ps_bi.batch_id AND ps_b.deleted_at IS NULL
		WHERE ps_bi.order_item_id = ` + itemIDExpr + ` AND ps_bi.deleted_at IS NULL
		AND ps_b.production_site = ?)`
}

// noteOnSiteSQL: ghi chú gắn với đơn / dòng đơn / batch / phần batch thuộc nơi ?
// (bốn tham số, cùng một mã nơi). Ghi chú không gắn gì thì không tính.
const noteOnSiteSQL = `(
	(notes.entity_type = 'ORDER' AND EXISTS (SELECT 1 FROM order_items ps_oi
		JOIN batch_items ps_bi ON ps_bi.order_item_id = ps_oi.id AND ps_bi.deleted_at IS NULL
		JOIN batches ps_b ON ps_b.id = ps_bi.batch_id AND ps_b.deleted_at IS NULL
		WHERE ps_oi.order_id = notes.entity_id AND ps_oi.deleted_at IS NULL AND ps_b.production_site = ?))
	OR (notes.entity_type = 'ORDER_ITEM' AND EXISTS (SELECT 1 FROM batch_items ps_bi
		JOIN batches ps_b ON ps_b.id = ps_bi.batch_id AND ps_b.deleted_at IS NULL
		WHERE ps_bi.order_item_id = notes.entity_id AND ps_bi.deleted_at IS NULL AND ps_b.production_site = ?))
	OR (notes.entity_type = 'BATCH' AND EXISTS (SELECT 1 FROM batches ps_b
		WHERE ps_b.id = notes.entity_id AND ps_b.deleted_at IS NULL AND ps_b.production_site = ?))
	OR (notes.entity_type = 'BATCH_ITEM' AND EXISTS (SELECT 1 FROM batch_items ps_bi
		JOIN batches ps_b ON ps_b.id = ps_bi.batch_id AND ps_b.deleted_at IS NULL
		WHERE ps_bi.id = notes.entity_id AND ps_bi.deleted_at IS NULL AND ps_b.production_site = ?))
)`

// SiteRepository trả lời "tài khoản nơi X có được thấy / thao tác cái này không".
type SiteRepository struct{ db *gorm.DB }

func (r *SiteRepository) exists(sql string, args ...any) (bool, error) {
	var n int64
	if err := r.db.Raw(`SELECT COUNT(*) FROM (SELECT 1 WHERE `+sql+`) t`, args...).Scan(&n).Error; err != nil {
		return false, err
	}
	return n > 0, nil
}

// OrderOnSite: đơn có phần trong batch của nơi site.
func (r *SiteRepository) OrderOnSite(orderID uint, site string) (bool, error) {
	return r.exists(orderOnSiteSQL("?"), orderID, site)
}

// ItemOnSite: dòng đơn có phần trong batch của nơi site.
func (r *SiteRepository) ItemOnSite(itemID uint, site string) (bool, error) {
	return r.exists(itemOnSiteSQL("?"), itemID, site)
}

// BatchOnSite: batch còn (chưa xoá) và thuộc nơi site.
func (r *SiteRepository) BatchOnSite(batchID uint, site string) (bool, error) {
	var n int64
	err := r.db.Model(&models.Batch{}).Where("id = ? AND production_site = ?", batchID, site).Count(&n).Error
	return n > 0, err
}

// BatchItemOnSite: phần batch còn và nằm trong batch của nơi site.
func (r *SiteRepository) BatchItemOnSite(batchItemID uint, site string) (bool, error) {
	return r.exists(`EXISTS (SELECT 1 FROM batch_items ps_bi
		JOIN batches ps_b ON ps_b.id = ps_bi.batch_id AND ps_b.deleted_at IS NULL
		WHERE ps_bi.id = ? AND ps_bi.deleted_at IS NULL AND ps_b.production_site = ?)`, batchItemID, site)
}

// OrderOtherSites: các nơi KHÁC site đang giữ phần còn sống của đơn (chưa huỷ ở
// QC, dòng đơn chưa huỷ) — rỗng = đơn nằm trọn ở site (hoặc chưa vào batch nào
// ngoài site). Dùng để chặn tài khoản bị giới hạn xuất kho / đóng gói / gửi hãng
// một đơn còn phần ở xưởng khác.
func (r *SiteRepository) OrderOtherSites(orderID uint, site string) ([]string, error) {
	var sites []string
	err := r.db.Raw(`SELECT DISTINCT b.production_site FROM order_items oi
		JOIN batch_items bi ON bi.order_item_id = oi.id AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL
		JOIN batches b ON b.id = bi.batch_id AND b.deleted_at IS NULL
		WHERE oi.order_id = ? AND oi.deleted_at IS NULL
		AND oi.cancellation_status NOT IN ?
		AND b.production_site <> ?`,
		orderID, []models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}, site).
		Scan(&sites).Error
	sort.Strings(sites)
	return sites, err
}

// SellerIDsOnSite: seller có đơn trong batch của nơi site (ô lọc seller của tài
// khoản bị giới hạn chỉ hiện những seller này).
func (r *SiteRepository) SellerIDsOnSite(site string) ([]uint, error) {
	var ids []uint
	err := r.db.Raw(`SELECT DISTINCT o.seller_id FROM orders o
		WHERE o.deleted_at IS NULL AND `+orderOnSiteSQL("o.id"), site).Scan(&ids).Error
	return ids, err
}

// SetBatchesSite đổi nơi sản xuất của các batch (chưa xoá) trong ids; trả số
// batch thực sự đổi (batch đã ở đúng nơi thì không tính, không ghi gì).
func (r *SiteRepository) SetBatchesSite(ids []uint, site string) ([]models.Batch, error) {
	var changed []models.Batch
	if len(ids) == 0 {
		return changed, nil
	}
	err := r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Select("id", "code", "production_site").
			Where("id IN ? AND production_site <> ?", ids, site).
			Order("id").Find(&changed).Error; err != nil {
			return err
		}
		if len(changed) == 0 {
			return nil
		}
		changedIDs := make([]uint, len(changed))
		for i, b := range changed {
			changedIDs[i] = b.ID
		}
		return tx.Model(&models.Batch{}).Where("id IN ?", changedIDs).
			Update("production_site", site).Error
	})
	return changed, err
}

// SplitOrderCount: số đơn có phần còn sống trong các batch ids mà cũng còn phần
// sống ở batch thuộc nơi khác — sau khi chuyển nơi, các đơn này "tách 2 nơi"
// (tài khoản bị giới hạn không xuất kho được, admin phải xử lý).
func (r *SiteRepository) SplitOrderCount(batchIDs []uint) (int64, error) {
	if len(batchIDs) == 0 {
		return 0, nil
	}
	var n int64
	cancelled := []models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}
	err := r.db.Raw(`SELECT COUNT(DISTINCT oi.order_id) FROM batch_items bi
		JOIN order_items oi ON oi.id = bi.order_item_id AND oi.deleted_at IS NULL AND oi.cancellation_status NOT IN ?
		JOIN batches b ON b.id = bi.batch_id AND b.deleted_at IS NULL
		WHERE bi.batch_id IN ? AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL
		AND EXISTS (SELECT 1 FROM order_items oi2
			JOIN batch_items bi2 ON bi2.order_item_id = oi2.id AND bi2.deleted_at IS NULL AND bi2.scrapped_at IS NULL
			JOIN batches b2 ON b2.id = bi2.batch_id AND b2.deleted_at IS NULL
			WHERE oi2.order_id = oi.order_id AND oi2.deleted_at IS NULL AND oi2.cancellation_status NOT IN ?
			AND b2.production_site <> b.production_site)`,
		cancelled, batchIDs, cancelled).Scan(&n).Error
	return n, err
}

// ItemOtherSites: các nơi KHÁC site đang giữ phần còn sống của dòng đơn — rỗng =
// sản phẩm nằm trọn ở site. QC là cửa cấp SẢN PHẨM (đạt / hỏng áp cho mọi phần
// của nó), nên tài khoản bị giới hạn không QC được sản phẩm còn phần ở xưởng khác.
func (r *SiteRepository) ItemOtherSites(itemID uint, site string) ([]string, error) {
	var sites []string
	err := r.db.Raw(`SELECT DISTINCT b.production_site FROM batch_items bi
		JOIN batches b ON b.id = bi.batch_id AND b.deleted_at IS NULL
		WHERE bi.order_item_id = ? AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL
		AND b.production_site <> ?`, itemID, site).Scan(&sites).Error
	sort.Strings(sites)
	return sites, err
}
