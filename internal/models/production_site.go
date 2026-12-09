package models

import "strings"

// Nơi sản xuất (anh Kiên 08/12/2026: "bắn đơn sang 1 xưởng khác để chạy hàng
// cùng", "đẩy 1 số bat sang phân quyền nơi sx").
//
// Nơi sản xuất gắn trên BATCH (batches.production_site): một batch là một tấm
// vật liệu, chỉ in / cắt ở một xưởng. Đơn KHÔNG có cột riêng: một đơn có thể nằm
// ở nhiều batch (combo nhiều chất liệu, làm lại sau QC hỏng), nên đơn / sản phẩm
// "thuộc" nơi X khi có phần nằm trong một batch của nơi X (repositories/site_scope.go).
//
// Tài khoản bị giới hạn (users.production_site khác rỗng) chỉ thấy batch của nơi
// đó và đơn / sản phẩm / QC / xuất kho dính tới batch đó; rỗng = không giới hạn,
// đúng như mọi tài khoản trước khi có tính năng này.

// Mã nơi sản xuất. Batch cũ và batch mới tạo mặc định là Bắc Giang.
const (
	SiteBG = "BG"
	SiteHN = "HN"

	DefaultProductionSite = SiteBG
)

// ProductionSite là một nơi sản xuất cho ô chọn / nhãn.
type ProductionSite struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// ProductionSites là danh sách cố định. Thêm xưởng = thêm một dòng rồi deploy.
var ProductionSites = []ProductionSite{
	{Code: SiteBG, Name: "Bắc Giang"},
	{Code: SiteHN, Name: "Hà Nội"},
}

// NormalizeSite: bỏ khoảng trắng, viết hoa ("hn " → "HN").
func NormalizeSite(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// IsKnownSite: mã có trong danh sách (không nhận rỗng).
func IsKnownSite(code string) bool {
	for _, s := range ProductionSites {
		if s.Code == code {
			return true
		}
	}
	return false
}

// SiteName: tên hiển thị của mã ("HN" → "Hà Nội"); mã lạ trả lại chính nó.
func SiteName(code string) string {
	for _, s := range ProductionSites {
		if s.Code == code {
			return s.Name
		}
	}
	return code
}

// RoleCanHaveSite: chỉ vai trò thường mới gán được nơi sản xuất. OWNER /
// TECHNICIAN (luôn có mọi quyền), ADMIN (quản lý tài khoản — tự gỡ được giới hạn
// của chính mình) và SELLER (cổng seller riêng) thì không.
func RoleCanHaveSite(role Role) bool {
	return !role.HasAdminRights() && role != RoleSeller
}

// siteAllowedPerms: những quyền một tài khoản bị giới hạn nơi sản xuất còn giữ
// (nếu đã được tick). Mỗi màn ở đây có mọi endpoint lọc theo nơi ở máy chủ. Màn
// nào không nằm đây thì máy chủ tắt hẳn với tài khoản bị giới hạn (403), kể cả
// khi admin lỡ tick: Import, Chờ duyệt, Thiết kế, Tạo / xoá batch + gắn link
// (batches.manage), sửa / huỷ đơn (orders.manage), Yêu cầu huỷ, Tra cứu CS,
// Hành trình, Master Data, Ghi chú, Nhật ký.
var siteAllowedPerms = map[string]bool{
	View(FeatDashboard):    true,
	View(FeatOrders):       true,
	View(FeatBatches):      true,
	View(FeatProduction):   true,
	Manage(FeatProduction): true,
	Manage(FeatBatchScrap): true,
	View(FeatQC):           true,
	Manage(FeatQC):         true,
	View(FeatQCResults):    true,
	Manage(FeatQCResults):  true,
	View(FeatShipQueue):    true,
	Manage(FeatShipQueue):  true,
}

// SiteAllowedPerm: quyền này còn giữ được khi tài khoản bị giới hạn nơi sản xuất.
func SiteAllowedPerm(p string) bool { return siteAllowedPerms[p] }

// RestrictPermsToSite giữ lại các quyền trong danh sách cho phép (giao của quyền
// được tick và danh sách cho phép). Trả slice mới, thứ tự giữ nguyên.
func RestrictPermsToSite(perms []string) []string {
	out := make([]string, 0, len(perms))
	for _, p := range perms {
		if siteAllowedPerms[p] {
			out = append(out, p)
		}
	}
	return out
}

// UserSite là nơi sản xuất THỰC của tài khoản: rỗng khi không gán hoặc khi vai
// trò không được gán (xem RoleCanHaveSite) — giá trị lạ trong DB cũng tính là
// đã gán (giới hạn vào một nơi không có batch nào = không thấy gì), không bao giờ
// nới thành "thấy tất cả".
func UserSite(role Role, stored string) string {
	if !RoleCanHaveSite(role) {
		return ""
	}
	return NormalizeSite(stored)
}

// FillEffectiveSite: production_site trả cho CHÍNH tài khoản (login, /api/me) là
// nơi đang áp thật (UserSite) — vai trò không gán được nơi luôn "", mã được chuẩn
// hoá — để web hiện đúng nhãn "Xưởng …" như máy chủ đang lọc. Chỉ cho câu trả
// lời, không lưu lại.
func (u *User) FillEffectiveSite() {
	u.ProductionSite = UserSite(u.Role, u.ProductionSite)
}

// EffectivePermsForUser = EffectivePerms, rồi giao với danh sách cho phép nếu tài
// khoản bị giới hạn nơi sản xuất.
func EffectivePermsForUser(u *User) []string {
	perms := EffectivePerms(u.Role, u.Permissions)
	if UserSite(u.Role, u.ProductionSite) != "" {
		perms = RestrictPermsToSite(perms)
	}
	return perms
}

// ---------- Nơi sản xuất của ĐƠN (Nghĩa 09/12, #12870) ----------
//
// Đơn không lưu nơi: nơi của đơn suy từ batch đang giữ các phần CÒN SỐNG của nó
// (dòng đơn chưa huỷ, phần chưa huỷ ở QC, batch chưa xoá) — cùng định nghĩa với
// chặn xuất kho "đơn tách 2 nơi" (repositories.SiteRepository.OrderOtherSites).

// SiteSplit: nơi của đơn còn phần sống ở từ hai nơi trở lên ("tách 2 nơi"). Chỉ
// dùng cho ĐƠN (nhãn, ô lọc ?production_site=SPLIT), không phải mã của batch.
const SiteSplit = "SPLIT"

// OrderSite: nơi của đơn từ các nơi đang giữ phần còn sống của nó. Chưa phần nào
// vào batch → BG ("chưa thuộc xưởng nào thì thuộc BG", Nghĩa 09/12); một nơi →
// nơi đó; từ hai nơi → SiteSplit.
func OrderSite(liveSites []string) string {
	switch len(liveSites) {
	case 0:
		return DefaultProductionSite
	case 1:
		return liveSites[0]
	default:
		return SiteSplit
	}
}

// IsOrderSiteFilter: giá trị hợp lệ cho ô lọc Nơi SX của danh sách đơn / sản phẩm
// (một nơi trong danh sách, hoặc SiteSplit).
func IsOrderSiteFilter(code string) bool {
	return code == SiteSplit || IsKnownSite(code)
}

// SiteCodes: mã các nơi theo thứ tự danh sách ("BG", "HN").
func SiteCodes() []string {
	out := make([]string, len(ProductionSites))
	for i, s := range ProductionSites {
		out[i] = s.Code
	}
	return out
}

// OrderSiteFilterCodes: mọi giá trị hợp lệ của ô lọc Nơi SX của đơn (các nơi + SPLIT).
func OrderSiteFilterCodes() []string { return append(SiteCodes(), SiteSplit) }
