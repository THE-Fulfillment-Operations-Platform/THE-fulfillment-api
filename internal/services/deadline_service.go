package services

import (
	"log"
	"net/http"
	"strconv"
	"time"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// ---------- Hạn sản xuất / cảnh báo quá hạn (models/deadline.go) ----------

// nowFunc: đồng hồ của phần hạn (test thay được).
var nowFunc = time.Now

// InvalidDeadlineCode: mã lỗi riêng khi số ngày không hợp lệ (web hiện đúng câu).
const InvalidDeadlineCode = "INVALID_PRODUCTION_DAYS"

func loadDeadlineDays(repo *repositories.Repositories) (models.DeadlineDays, error) {
	d, err := repo.Deadline.Days()
	if err != nil {
		return nil, apperr.Internal("Không đọc được thời gian sản xuất").Wrap(err)
	}
	return d, nil
}

// ProductionDeadlineRow: một dòng của ô Cài đặt.
type ProductionDeadlineRow struct {
	Site string `json:"site"`
	Name string `json:"name"`
	Days int    `json:"days"`
}

// ProductionDeadlines: thời gian SX của mọi nơi (nơi chưa đặt = mặc định).
func (s *OrderService) ProductionDeadlines() ([]ProductionDeadlineRow, error) {
	d, err := loadDeadlineDays(s.repo)
	if err != nil {
		return nil, err
	}
	out := make([]ProductionDeadlineRow, 0, len(models.ProductionSites))
	for _, ps := range models.ProductionSites {
		out = append(out, ProductionDeadlineRow{Site: ps.Code, Name: ps.Name, Days: d.For(ps.Code)})
	}
	return out, nil
}

// ProductionDeadlineInput: PUT /api/production-deadlines.
type ProductionDeadlineInput struct {
	Site string `json:"site"`
	Days int    `json:"days"`
}

// SetProductionDeadline đổi thời gian SX của một nơi. Chỉ tài khoản không bị
// giới hạn nơi (route đã chặn vai trò ngoài OWNER / ADMIN / Kỹ thuật viên).
func (s *OrderService) SetProductionDeadline(a Actor, in ProductionDeadlineInput) ([]ProductionDeadlineRow, error) {
	if a.Site != "" {
		return nil, apperr.Forbidden("Tài khoản giới hạn nơi sản xuất không đổi được thời gian sản xuất")
	}
	site := models.NormalizeSite(in.Site)
	if !models.IsKnownSite(site) {
		return nil, InvalidSiteError(in.Site, models.SiteCodes())
	}
	if in.Days < 1 || in.Days > models.MaxProductionDays {
		return nil, apperr.New(http.StatusBadRequest, InvalidDeadlineCode,
			"Thời gian sản xuất phải từ 1 đến "+strconv.Itoa(models.MaxProductionDays)+" ngày").
			WithDetails(map[string]any{"days": in.Days, "min": 1, "max": models.MaxProductionDays})
	}
	if err := s.repo.Deadline.Set(site, in.Days, a.IDPtr(), nowFunc()); err != nil {
		return nil, apperr.Internal("Không lưu được thời gian sản xuất").Wrap(err)
	}
	if s.audit != nil {
		s.audit.Log(a, "production_deadline.update", "PRODUCTION_SITE", nil,
			"Thời gian SX "+models.SiteName(site)+" = "+strconv.Itoa(in.Days)+" ngày", in)
	}
	return s.ProductionDeadlines()
}

// OverdueSummaryResult: số đếm + số ngày đang áp (để banner ghi "quá 3 ngày").
type OverdueSummaryResult struct {
	repositories.OverdueSummary
	Days    int                     `json:"days"` // số ngày khi mọi nơi giống nhau, nếu không = nhỏ nhất
	Uniform bool                    `json:"uniform"`
	Sites   []ProductionDeadlineRow `json:"sites"`
}

// OverdueSummary đếm toàn bộ đơn / batch quá hạn (không theo trang). site = nơi
// của tài khoản bị giới hạn ("" = mọi nơi).
func (s *OrderService) OverdueSummary(site string) (*OverdueSummaryResult, error) {
	d, err := loadDeadlineDays(s.repo)
	if err != nil {
		return nil, err
	}
	sum, err := s.repo.Deadline.Summary(site, d, deadlineNow())
	if err != nil {
		return nil, apperr.Internal("Không đếm được đơn quá hạn").Wrap(err)
	}
	out := &OverdueSummaryResult{OverdueSummary: sum}
	out.Days, out.Uniform = d.Uniform()
	if !out.Uniform {
		out.Days = d.Min()
	}
	for _, ps := range models.ProductionSites {
		out.Sites = append(out.Sites, ProductionDeadlineRow{Site: ps.Code, Name: ps.Name, Days: d.For(ps.Code)})
	}
	return out, nil
}

// prepareItemDeadline: nạp số ngày + mốc giờ vào bộ lọc (dùng cả khi không lọc,
// để điền nhãn). Trả số ngày để annotate.
//
// Không đọc được bảng thì ghi log và dùng mặc định: nhãn trễ không được làm hỏng
// cả danh sách.
func prepareDeadline(repo *repositories.Repositories) (models.DeadlineDays, time.Time, error) {
	d, err := loadDeadlineDays(repo)
	if err != nil {
		log.Printf("deadline: %v — dùng thời gian SX mặc định", err)
		d = models.DeadlineDays{}
	}
	return d, deadlineNow(), nil
}

// deadlineNow: bây giờ theo giờ xưởng (ngày lịch tính ở múi giờ này).
func deadlineNow() time.Time { return nowFunc().In(AppLocation()) }

// annotateOrderDeadlines điền Order.Deadline cho đơn còn tính hạn và đang quá /
// sắp quá hạn. Số ngày theo nơi của đơn: khi các nơi khác nhau mà đơn chưa có
// ProductionSite thì suy nơi (một câu gộp).
func annotateOrderDeadlines(repo *repositories.Repositories, orders []*models.Order, d models.DeadlineDays, now time.Time) error {
	if _, uniform := d.Uniform(); !uniform {
		need := false
		for _, o := range orders {
			if o != nil && o.ProductionSite == "" {
				need = true
				break
			}
		}
		if need {
			if err := annotateOrderSites(repo, orders); err != nil {
				return err
			}
		}
	}
	for _, o := range orders {
		if o == nil || !models.OrderOpenForDeadline(o) {
			continue
		}
		site := o.ProductionSite
		if site == "" {
			site = models.DefaultProductionSite
		}
		info := models.ComputeDeadline(o.CreatedAt, now, d.For(site))
		if info.State != "" {
			o.Deadline = &info
		}
	}
	return nil
}

// annotateBatchDeadlines điền Batch.Deadline cho batch trễ: giữ phần còn sống của
// đơn quá hạn. Số ngày trễ = của đơn trễ nhất; OverdueItems = số sản phẩm trễ.
func annotateBatchDeadlines(repo *repositories.Repositories, batches []models.Batch, d models.DeadlineDays, now time.Time) error {
	ids := make([]uint, len(batches))
	for i := range batches {
		ids[i] = batches[i].ID
	}
	rows, err := repo.Deadline.BatchOpenOrders(ids)
	if err != nil {
		return apperr.Internal("Không đọc được đơn của batch").Wrap(err)
	}
	if len(rows) == 0 {
		return nil
	}
	orders := map[uint]*models.Order{}
	ptrs := []*models.Order{}
	for _, r := range rows {
		if orders[r.OrderID] == nil {
			o := &models.Order{}
			o.ID = r.OrderID
			o.CreatedAt = r.CreatedAt
			orders[r.OrderID] = o
			ptrs = append(ptrs, o)
		}
	}
	if _, uniform := d.Uniform(); !uniform {
		if err := annotateOrderSites(repo, ptrs); err != nil {
			return err
		}
	}
	byBatch := map[uint]*models.DeadlineInfo{}
	for _, r := range rows {
		o := orders[r.OrderID]
		site := o.ProductionSite
		if site == "" {
			site = models.DefaultProductionSite
		}
		info := models.ComputeDeadline(o.CreatedAt, now, d.For(site))
		if info.State != models.DeadlineOverdue {
			continue
		}
		cur := byBatch[r.BatchID]
		if cur == nil {
			cp := info
			byBatch[r.BatchID] = &cp
			cur = &cp
		} else if info.OverdueDays > cur.OverdueDays {
			n := cur.OverdueItems
			*cur = info
			cur.OverdueItems = n
		}
		cur.OverdueItems++
	}
	for i := range batches {
		batches[i].Deadline = byBatch[batches[i].ID]
	}
	return nil
}
