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
//   - BG: KHÔNG có phần sống ở nơi nào khác BG (gồm đơn không phần nào ở batch);
//   - một nơi X khác BG: CÓ phần sống ở X và KHÔNG có phần sống ở nơi khác X;
//   - SPLIT (đơn tách): với một nơi s khác BG, CÓ phần sống ở s và CÓ phần sống ở
//     nơi khác s (OR qua các nơi khác BG khi danh sách có hơn một).
//
// Viết bằng EXISTS / NOT EXISTS tương quan theo đơn để Postgres đổi thành semi /
// anti join: băm được thì băm (thiếu work_mem thì tràn ra đĩa, chậm dần chứ không
// rơi vực), không thì dò chỉ mục order_items(order_id) → batch_items(order_item_id)
// → batches theo từng đơn — chi phí có trần theo số dòng. Bản 0faf26a dùng
// `(id IN (tập)) IS TRUE` / `NOT IN (tập)`: nhanh khi tập băm vừa work_mem ×
// hash_mem_multiplier, vượt là Postgres dò tuyến tính tập đó cho TỪNG dòng (người
// soát 09/12: work_mem=64kB, lọc BG > 60 s); thêm DISTINCT cũng không cứu được.
// Đo 09/12, câu đếm danh sách sản phẩm (EXPLAIN ANALYZE, bản sao ffm_perf cục bộ
// 140.000 sản phẩm giả, 3% dòng huỷ): bản cũ BG / HN / SPLIT 49 / 81 / 60 ms, khi
// work_mem=64kB > 30 s / > 30 s / 3,4 s; bản này 41 / 23 / 31 ms, 64kB 90 / 39 / 40
// ms. Riêng kế hoạch chung CÓ lọc ngày (pgx từ lần thứ 6 khi plan_cache_mode=auto:
// không biết khoảng ngày nên tưởng ít dòng) Postgres dò từng dòng: cả lượt đếm +
// trang + đếm đơn 0,6–0,7 s (bản cũ 0,12–0,3 s); hết khi bật force_custom_plan.
//
// Mã nơi và trạng thái huỷ viết thẳng vào câu lệnh (hằng trong code, mã nơi đã qua
// danh sách cố định, không có chữ người dùng gõ). site rỗng → ok=false (không lọc);
// site lạ (handler đã trả 400 INVALID_PRODUCTION_SITE trước) → không ra đơn nào.
func OrderSiteFilterSQL(orderIDExpr, site string) (sql string, args []any, ok bool) {
	if site == "" {
		return "", nil, false
	}
	// has: đơn orderIDExpr có phần sống (bí danh p) thoả cond.
	has := func(p, cond string) string {
		return `EXISTS (SELECT 1 FROM order_items ` + p + `_oi
		JOIN batch_items ` + p + `_bi ON ` + p + `_bi.order_item_id = ` + p + `_oi.id AND ` + p + `_bi.deleted_at IS NULL AND ` + p + `_bi.scrapped_at IS NULL
		JOIN batches ` + p + `_b ON ` + p + `_b.id = ` + p + `_bi.batch_id AND ` + p + `_b.deleted_at IS NULL
		WHERE ` + p + `_oi.order_id = ` + orderIDExpr + ` AND ` + p + `_oi.deleted_at IS NULL
		AND ` + p + `_oi.cancellation_status NOT IN (` + sqlCodeList(liveCancelled) + `) AND ` + cond + `)`
	}
	// only: đơn có phần sống ở nơi code và không có phần sống ở nơi nào khác.
	at := func(code string) string {
		c := sqlCode(code)
		return has("x", `x_b.production_site = `+c) + ` AND NOT ` + has("y", `y_b.production_site <> `+c)
	}
	switch {
	case site == models.SiteSplit:
		var terms []string
		for _, s := range models.ProductionSites {
			if s.Code == models.DefaultProductionSite {
				continue
			}
			c := sqlCode(s.Code)
			terms = append(terms, `(`+has("x", `x_b.production_site = `+c)+` AND `+has("y", `y_b.production_site <> `+c)+`)`)
		}
		if len(terms) == 0 {
			return `1 = 0`, nil, true
		}
		return `(` + strings.Join(terms, ` OR `) + `)`, nil, true
	case site == models.DefaultProductionSite:
		return `NOT ` + has("x", `x_b.production_site <> `+sqlCode(site)), nil, true
	case models.IsKnownSite(site):
		return at(site), nil, true
	}
	return `1 = 0`, nil, true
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
