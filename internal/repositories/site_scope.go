package repositories

import (
	"sort"
	"strings"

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

// ---------- Nơi sản xuất của ĐƠN (Nghĩa 09/12, #12870) ----------

// liveCancelled: dòng đơn đã huỷ — không còn là việc, không giữ đơn ở nơi nào.
// "Phần CÒN SỐNG" của đơn = dòng đơn chưa xoá / chưa huỷ, phần chưa xoá / chưa
// huỷ ở QC, batch chưa xoá — cùng định nghĩa với OrderOtherSites (chặn xuất kho
// đơn tách 2 nơi), dùng cho cả nhãn (OrderLiveSites) lẫn ô lọc (OrderSiteFilterSQL).
var liveCancelled = []models.CancellationStatus{models.CancellationSeller, models.CancellationApproved}

// OrderSiteFilterSQL: điều kiện WHERE cho ô lọc Nơi SX (?production_site=) của danh
// sách đơn / sản phẩm, trên đơn id = orderIDExpr, khớp đúng models.OrderSite:
//   - BG: không còn phần sống ở nơi nào khác BG (gồm đơn chưa vào batch);
//   - một nơi X khác BG: có phần sống ở X và không phải đơn tách;
//   - SPLIT (đơn tách): có phần sống a ở nơi khác BG và phần sống b ở nơi khác a.
//
// Mọi tập đơn ở đây đều xoay quanh phần ở nơi KHÁC BG nên nhỏ (BG là nơi mặc
// định). Câu con không tương quan với dòng danh sách, và phép "thuộc tập" bọc
// trong `(… IN …) IS TRUE` / `NOT IN` để Postgres KHÔNG kéo nó thành phép nối mà
// tính tập một lần rồi tra bảng băm (hashed SubPlan). Đo 09/12 trên 144.000 sản
// phẩm giả, có lọc ngày, ép kế hoạch chung (pgx chạy prepared statement: từ lần
// thứ 6 Postgres dùng kế hoạch chung không biết khoảng ngày): bản kéo thành phép
// nối mất 0,5 s đến 70 s mỗi câu, bản này 140–180 ms (riêng câu đếm có lọc; cả
// yêu cầu /api/items trang 1 ~310–345 ms so với ~280 ms không lọc). Bản EXISTS
// tương quan theo đơn nhanh ở 5 lần đầu rồi chậm lên ~1 s; COUNT(DISTINCT) theo
// đơn chậm sẵn.
//
// Mã nơi và trạng thái huỷ viết thẳng vào câu lệnh (hằng trong code, mã nơi đã qua
// danh sách cố định, không có chữ người dùng gõ). ok=false khi site không phải
// giá trị lọc hợp lệ (caller bỏ qua).
func OrderSiteFilterSQL(orderIDExpr, site string) (sql string, args []any, ok bool) {
	liveParts := func(p string) string {
		return `FROM order_items ` + p + `_oi
		JOIN batch_items ` + p + `_bi ON ` + p + `_bi.order_item_id = ` + p + `_oi.id AND ` + p + `_bi.deleted_at IS NULL AND ` + p + `_bi.scrapped_at IS NULL
		JOIN batches ` + p + `_b ON ` + p + `_b.id = ` + p + `_bi.batch_id AND ` + p + `_b.deleted_at IS NULL
		WHERE ` + p + `_oi.deleted_at IS NULL AND ` + p + `_oi.cancellation_status NOT IN (` + sqlCodeList(liveCancelled) + `)`
	}
	bg := sqlCode(models.DefaultProductionSite)
	// Đơn có phần sống ở nơi khác BG.
	notBG := `SELECT a_oi.order_id ` + liveParts("a") + ` AND a_b.production_site <> ` + bg
	// Đơn tách: phần a ở nơi khác BG, phần b (cùng đơn) ở nơi khác a.
	split := notBG + ` AND EXISTS (SELECT 1 ` + liveParts("b") + `
		AND b_oi.order_id = a_oi.order_id AND b_b.production_site <> a_b.production_site)`
	switch {
	case site == models.SiteSplit:
		return `(` + orderIDExpr + ` IN (` + split + `)) IS TRUE`, nil, true
	case site == models.DefaultProductionSite:
		return orderIDExpr + ` NOT IN (` + notBG + `)`, nil, true
	case models.IsKnownSite(site):
		at := `SELECT a_oi.order_id ` + liveParts("a") + ` AND a_b.production_site = ` + sqlCode(site)
		return `(` + orderIDExpr + ` IN (` + at + `)) IS TRUE AND ` + orderIDExpr + ` NOT IN (` + split + `)`, nil, true
	}
	return "", nil, false
}

// sqlCode: một mã hằng (nơi sản xuất, trạng thái) thành chuỗi SQL '…'. Chỉ nhận
// chữ hoa, số, gạch dưới — mã lạ là lỗi lập trình, không bao giờ là chữ người
// dùng (caller đã lọc qua danh sách cố định), nên panic thay vì trả SQL hỏng.
func sqlCode(code string) string {
	for _, r := range code {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			panic("sqlCode: mã không hợp lệ " + code)
		}
	}
	return "'" + code + "'"
}

func sqlCodeList[T ~string](codes []T) string {
	out := make([]string, len(codes))
	for i, c := range codes {
		out[i] = sqlCode(string(c))
	}
	return strings.Join(out, ",")
}

// OrderLiveSites: với mỗi đơn trong orderIDs, các nơi đang giữ phần còn sống của
// đơn (xếp tăng) — MỘT câu lệnh gộp cho cả trang, không truy vấn từng đơn. Đơn
// không có phần sống nào thì không có trong map (models.OrderSite → BG).
func (r *SiteRepository) OrderLiveSites(orderIDs []uint) (map[uint][]string, error) {
	out := make(map[uint][]string, len(orderIDs))
	if len(orderIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		OrderID        uint
		ProductionSite string
	}
	err := r.db.Raw(`SELECT ls_oi.order_id, ls_b.production_site
		FROM order_items ls_oi
		JOIN batch_items ls_bi ON ls_bi.order_item_id = ls_oi.id AND ls_bi.deleted_at IS NULL AND ls_bi.scrapped_at IS NULL
		JOIN batches ls_b ON ls_b.id = ls_bi.batch_id AND ls_b.deleted_at IS NULL
		WHERE ls_oi.order_id IN ? AND ls_oi.deleted_at IS NULL
		AND ls_oi.cancellation_status NOT IN ?
		GROUP BY ls_oi.order_id, ls_b.production_site`, orderIDs, liveCancelled).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	// Mã nơi lấy nguyên như ô lọc (OrderSiteFilterSQL) để nhãn và lọc không lệch;
	// cột batches.production_site NOT NULL, ghi qua danh sách nơi cố định.
	for _, row := range rows {
		out[row.OrderID] = append(out[row.OrderID], row.ProductionSite)
	}
	for id, sites := range out {
		sort.Strings(sites)
		out[id] = dedupSorted(sites)
	}
	return out, nil
}

// dedupSorted bỏ phần tử lặp liền nhau của một slice đã xếp.
func dedupSorted(s []string) []string {
	if len(s) < 2 {
		return s
	}
	out := s[:1]
	for _, v := range s[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	return out
}
