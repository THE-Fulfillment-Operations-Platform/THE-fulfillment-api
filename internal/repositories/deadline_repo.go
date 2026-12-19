package repositories

import (
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"the-fulfillment/backend/internal/models"
)

// ---------- Hạn sản xuất / cảnh báo quá hạn (models/deadline.go) ----------

// Lọc quá hạn (?overdue=) của danh sách đơn / sản phẩm.
const (
	OverdueOnly = "overdue"  // chỉ đơn đã quá hạn
	DueSoonOnly = "due_soon" // chỉ đơn sắp quá hạn (còn ≤ 1 ngày, chưa quá)
)

// orderOpenSQL: đơn còn trong xưởng, còn tính hạn (models.OrderOpenForDeadline).
// Khớp index một phần idx_orders_open_created (seller_status IN …, created_at).
func orderOpenSQL(alias string) string {
	return alias + `.seller_status IN ('PRODUCTION', 'PACKED')
		AND ` + alias + `.review_status = 'APPROVED'
		AND ` + alias + `.cancellation_status NOT IN ('SELLER_CANCELLED', 'APPROVED')`
}

// cutoff: đơn tạo TRƯỚC mốc này đã trễ (models.LateCutoff; now mang múi giờ xưởng).
func cutoff(now time.Time, n int) time.Time { return models.LateCutoff(now, n) }

// orderAgeSQL dựng điều kiện tuổi đơn theo số ngày của NƠI của đơn. ageCond(n)
// trả điều kiện trên alias.created_at cho số ngày n. Mọi nơi cùng số ngày → một
// điều kiện thẳng trên created_at (không suy nơi). Khác nhau → OR theo nơi của đơn
// (OrderSiteFilterSQL; đơn tách 2 nơi dùng số nhỏ nhất).
func orderAgeSQL(alias string, days models.DeadlineDays, ageCond func(n int) (string, []any)) (string, []any) {
	if n, ok := days.Uniform(); ok {
		return ageCond(n)
	}
	codes := append(models.SiteCodes(), models.SiteSplit)
	terms := make([]string, 0, len(codes))
	var args []any
	for _, code := range codes {
		siteCond, siteArgs, _ := OrderSiteFilterSQL(alias+".id", code)
		c, a := ageCond(days.For(code))
		terms = append(terms, "(("+c+") AND "+siteCond+")")
		args = append(args, a...)
		args = append(args, siteArgs...)
	}
	// Mốc rộng nhất đứng trước để index created_at cắt bớt trước khi suy nơi.
	wide, wideArgs := ageCond(days.Min())
	return "(" + wide + ") AND (" + strings.Join(terms, " OR ") + ")", append(wideArgs, args...)
}

// OrderOverdueSQL: đơn alias còn trong xưởng và đã quá hạn ở thời điểm now.
func OrderOverdueSQL(alias string, days models.DeadlineDays, now time.Time) (string, []any) {
	age, args := orderAgeSQL(alias, days, func(n int) (string, []any) {
		return alias + ".created_at < ?", []any{cutoff(now, n)}
	})
	return orderOpenSQL(alias) + " AND " + age, args
}

// OrderDueSoonSQL: đơn alias còn trong xưởng, đang ở ngày cuối (ngày thứ N).
func OrderDueSoonSQL(alias string, days models.DeadlineDays, now time.Time) (string, []any) {
	age, args := orderAgeSQL(alias, days, func(n int) (string, []any) {
		return alias + ".created_at >= ? AND " + alias + ".created_at < ?",
			[]any{cutoff(now, n), cutoff(now, n).AddDate(0, 0, 1)}
	})
	return orderOpenSQL(alias) + " AND " + age, args
}

// BatchOverdueSQL: batch (bảng batches) đang giữ phần còn sống của một đơn quá hạn.
func BatchOverdueSQL(days models.DeadlineDays, now time.Time) (string, []any) {
	cond, args := OrderOverdueSQL("o", days, now)
	return "EXISTS (SELECT 1 " + liveBatchPartsFrom + " AND " + cond + ")", args
}

// DeadlineRepository: bảng production_deadlines + các câu đếm quá hạn.
type DeadlineRepository struct{ db *gorm.DB }

// Days: số ngày theo nơi (nơi chưa đặt không có trong map → mặc định).
func (r *DeadlineRepository) Days() (models.DeadlineDays, error) {
	var rows []models.ProductionDeadline
	if err := r.db.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := models.DeadlineDays{}
	for _, row := range rows {
		out[row.Site] = row.Days
	}
	return out, nil
}

// Set ghi số ngày của một nơi (thêm hoặc sửa).
func (r *DeadlineRepository) Set(site string, days int, by *uint, now time.Time) error {
	row := models.ProductionDeadline{Site: site, Days: days, UpdatedAt: now, UpdatedByID: by}
	return r.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "site"}},
		DoUpdates: clause.AssignmentColumns([]string{"days", "updated_at", "updated_by_id"}),
	}).Create(&row).Error
}

// OverdueSummary: số đếm cho banner / Tổng quan.
type OverdueSummary struct {
	OrdersOverdue  int64 `json:"orders_overdue"`
	OrdersDueSoon  int64 `json:"orders_due_soon"`
	BatchesOverdue int64 `json:"batches_overdue"`
}

// Summary đếm toàn bộ (không theo trang). site khác rỗng = tài khoản bị giới hạn
// nơi sản xuất: chỉ đơn có phần ở batch nơi đó, chỉ batch của nơi đó.
func (r *DeadlineRepository) Summary(site string, days models.DeadlineDays, now time.Time) (OverdueSummary, error) {
	var out OverdueSummary
	orders := func(cond string, args []any, dst *int64) error {
		q := r.db.Model(&models.Order{}).Where(cond, args...)
		if site != "" {
			q = q.Where(orderOnSiteSQL("orders.id"), site)
		}
		return q.Count(dst).Error
	}
	c, a := OrderOverdueSQL("orders", days, now)
	if err := orders(c, a, &out.OrdersOverdue); err != nil {
		return out, err
	}
	c, a = OrderDueSoonSQL("orders", days, now)
	if err := orders(c, a, &out.OrdersDueSoon); err != nil {
		return out, err
	}
	c, a = BatchOverdueSQL(days, now)
	q := r.db.Model(&models.Batch{}).Where(c, a...)
	if site != "" {
		q = q.Where("batches.production_site = ?", site)
	}
	err := q.Count(&out.BatchesOverdue).Error
	return out, err
}

// BatchOverdueOrders: với các batch ids, các đơn còn trong xưởng (id, created_at,
// nơi chưa suy) mà batch đang giữ phần còn sống — để điền hạn cho trang batch.
type BatchOpenOrder struct {
	BatchID   uint
	ItemID    uint
	OrderID   uint
	CreatedAt time.Time
}

func (r *DeadlineRepository) BatchOpenOrders(batchIDs []uint) ([]BatchOpenOrder, error) {
	var out []BatchOpenOrder
	if len(batchIDs) == 0 {
		return out, nil
	}
	err := r.db.Raw(`SELECT DISTINCT bi.batch_id AS batch_id, oi.id AS item_id, o.id AS order_id, o.created_at AS created_at
		FROM batch_items bi
		JOIN order_items oi ON oi.id = bi.order_item_id AND oi.deleted_at IS NULL
		JOIN orders o ON o.id = oi.order_id AND o.deleted_at IS NULL
		WHERE bi.batch_id IN ? AND bi.deleted_at IS NULL AND bi.scrapped_at IS NULL
		AND oi.cancellation_status NOT IN ('SELLER_CANCELLED', 'APPROVED')
		AND `+orderOpenSQL("o"), batchIDs).Scan(&out).Error
	return out, err
}
