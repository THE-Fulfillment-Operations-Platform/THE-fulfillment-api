package models

import "time"

// ---------- Hạn sản xuất / cảnh báo quá hạn (anh Kiên 19/12/2026) ----------
//
// "thêm phần cảnh báo đơn quá hạn … đơn và bat quá hạn"; chốt qua Zalo 19/12:
// "đơn cần được xử lý trong 2 ngày kể từ ngày up đơn lên hệ thống … tạo Rule là
// SX trong 2 ngày — sang ngày thứ 3 là cần warning".
//
// Mỗi nơi sản xuất (BG, HN) có một "thời gian sản xuất" N ngày (bảng
// production_deadlines, chỉnh ở Cài đặt; chưa đặt = DefaultProductionDays = 2).
//
// Tính theo NGÀY LỊCH giờ xưởng (DB_TIMEZONE, mặc định Asia/Ho_Chi_Minh): ngày
// up đơn (orders.created_at) là ngày thứ 1. Hạn = 00:00 của ngày thứ N+1; từ
// lúc đó đơn TRỄ. Ví dụ N = 2, up 16/12 → 16 và 17 là trong hạn, 00:00 18/12
// trễ. "Sắp trễ" = đang ở ngày thứ N (ngày cuối). Số ngày hiện trên nhãn "TRỄ X
// NGÀY" = số ngày từ ngày up tới hôm nay (như ảnh mẫu anh Kiên: up 15/12, xem
// 19/12 → "TRỄ 4 NGÀY").
//
// ĐƠN trễ: đơn còn trong xưởng — đã duyệt (review APPROVED), chưa huỷ, chưa
// xuất kho (seller_status PRODUCTION hoặc PACKED: đóng gói xong mà chưa bàn giao
// THE vẫn là "chưa đi"). N lấy theo nơi của đơn (OrderSite); đơn tách 2 nơi lấy
// N nhỏ nhất (chặt nhất).
//
// LÔ (batch) trễ — đúng mẫu anh Kiên gửi ("Đang có 3 batch trễ — chứa sản phẩm
// thuộc đơn đã quá 3 ngày mà chưa xuất kho"): batch đang giữ phần CÒN SỐNG (chưa
// huỷ ở QC, dòng đơn chưa huỷ) của ít nhất một đơn quá hạn. Batch không có hạn
// riêng; batch đã QC xong mà đơn vẫn chưa xuất kho thì vẫn trễ.

// DefaultProductionDays: thời gian sản xuất khi nơi đó chưa được đặt.
const DefaultProductionDays = 2

// MaxProductionDays: chặn số nhập nhầm (300 thay vì 3).
const MaxProductionDays = 60

// DayStart: 00:00 của ngày chứa t, theo múi giờ của t.
func DayStart(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// LateCutoff: đơn tạo TRƯỚC mốc này (created_at < mốc) đã trễ ở thời điểm now
// (now mang múi giờ xưởng). = 00:00 của (hôm nay − N + 1).
func LateCutoff(now time.Time, days int) time.Time {
	return DayStart(now).AddDate(0, 0, 1-days)
}

// ProductionDeadline: thời gian sản xuất của một nơi. Bảng nhỏ (một dòng / nơi).
type ProductionDeadline struct {
	Site        string    `json:"site" gorm:"primaryKey;size:8"`
	Days        int       `json:"days" gorm:"not null;default:3"`
	UpdatedAt   time.Time `json:"updated_at"`
	UpdatedByID *uint     `json:"updated_by_id"`
}

// DeadlineDays: số ngày theo mã nơi. Nơi thiếu = DefaultProductionDays.
type DeadlineDays map[string]int

// For: số ngày của một nơi. SiteSplit (đơn tách 2 nơi) lấy số nhỏ nhất trong các
// nơi; mã lạ / thiếu / không hợp lệ = DefaultProductionDays.
func (d DeadlineDays) For(site string) int {
	if site == SiteSplit {
		min := 0
		for _, s := range ProductionSites {
			n := d.For(s.Code)
			if min == 0 || n < min {
				min = n
			}
		}
		if min == 0 {
			return DefaultProductionDays
		}
		return min
	}
	if n, ok := d[site]; ok && n >= 1 && n <= MaxProductionDays {
		return n
	}
	return DefaultProductionDays
}

// Uniform: mọi nơi cùng một số ngày (khi đó truy vấn không cần suy nơi của đơn).
func (d DeadlineDays) Uniform() (int, bool) {
	first := 0
	for i, s := range ProductionSites {
		n := d.For(s.Code)
		if i == 0 {
			first = n
		} else if n != first {
			return 0, false
		}
	}
	return first, true
}

// Min: số ngày nhỏ nhất trong các nơi (mốc cắt rộng nhất).
func (d DeadlineDays) Min() int { return d.For(SiteSplit) }

// Trạng thái hạn.
const (
	DeadlineOverdue = "OVERDUE"  // đã quá hạn
	DeadlineDueSoon = "DUE_SOON" // còn ≤ 1 ngày
)

// DeadlineInfo: hạn của một đơn / batch, chỉ cho câu trả lời (không lưu).
type DeadlineInfo struct {
	Days        int       `json:"days"`
	DueAt       time.Time `json:"due_at"`
	State       string    `json:"state,omitempty"`        // OVERDUE | DUE_SOON | ""
	OverdueDays int       `json:"overdue_days,omitempty"` // làm tròn lên: quá 2 giờ = 1 ngày
	// OverdueItems: số sản phẩm (dòng đơn) trễ batch đang giữ — "TRỄ 3 NGÀY · 2 SP"
	// (chỉ batch điền).
	OverdueItems int `json:"overdue_items,omitempty"`
}

// ComputeDeadline: hạn theo ngày lịch ở múi giờ của now (xem đầu file). start
// là lúc đơn vào hệ thống.
func ComputeDeadline(start, now time.Time, days int) DeadlineInfo {
	up := DayStart(start.In(now.Location()))
	due := up.AddDate(0, 0, days)
	info := DeadlineInfo{Days: days, DueAt: due}
	switch {
	case !now.Before(due):
		info.State = DeadlineOverdue
		info.OverdueDays = calendarDays(up, DayStart(now))
	case !now.Before(due.AddDate(0, 0, -1)):
		info.State = DeadlineDueSoon
	}
	return info
}

// calendarDays: số ngày lịch từ a tới b (cả hai là 00:00 cùng múi giờ; an toàn
// với ngày 23/25 giờ).
func calendarDays(a, b time.Time) int {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return int(time.Date(by, bm, bd, 0, 0, 0, 0, time.UTC).Sub(time.Date(ay, am, ad, 0, 0, 0, 0, time.UTC)) / (24 * time.Hour))
}

// OrderOpenForDeadline: đơn còn trong xưởng, còn tính hạn (cùng điều kiện với
// repositories.orderOpenSQL).
func OrderOpenForDeadline(o *Order) bool {
	if o == nil || o.ReviewStatus != ReviewApproved {
		return false
	}
	if o.CancellationStatus == CancellationSeller || o.CancellationStatus == CancellationApproved {
		return false
	}
	return o.SellerStatus == SellerStatusProduction || o.SellerStatus == SellerStatusPacked
}
