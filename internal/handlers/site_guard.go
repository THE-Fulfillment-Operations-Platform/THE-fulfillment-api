package handlers

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"the-fulfillment/backend/internal/middleware"
	"the-fulfillment/backend/internal/response"
)

// ---------- Nơi sản xuất: chặn ở máy chủ (anh Kiên 08/12/2026) ----------
//
// Tài khoản bị giới hạn nơi sản xuất (models.Access.Site) chỉ thấy batch của nơi
// mình và đơn / sản phẩm có phần trong batch đó. Danh sách: handler ép Site vào
// bộ lọc. Màn theo ID: các middleware dưới đây chạy trước handler, ID sai nơi
// trả 404 như không có. Tài khoản không giới hạn đi thẳng qua, không thêm câu
// truy vấn nào.

// siteOf: nơi sản xuất của tài khoản đang gọi ("" = không giới hạn).
func siteOf(c *gin.Context) string {
	if a := middleware.CurrentAccess(c); a != nil {
		return a.Site
	}
	return ""
}

// siteGuard dựng một middleware kiểm tham số đường dẫn `param` bằng check. Tham
// số không phải số thì để handler tự báo 400 như cũ.
func siteGuard(param string, check func(c *gin.Context, id uint) error) gin.HandlerFunc {
	return func(c *gin.Context) {
		if siteOf(c) == "" {
			c.Next()
			return
		}
		raw := c.Param(param)
		if raw == "" {
			c.Next()
			return
		}
		id, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			c.Next()
			return
		}
		if err := check(c, uint(id)); err != nil {
			response.Fail(c, err)
			c.Abort()
			return
		}
		c.Next()
	}
}

// SiteGuardOrder: :param là id đơn — chỉ qua khi đơn có phần trong batch của nơi mình.
func (h *Handlers) SiteGuardOrder(param string) gin.HandlerFunc {
	return siteGuard(param, func(c *gin.Context, id uint) error {
		return h.svc.Site.CanSeeOrder(actor(c), id)
	})
}

// SiteGuardItem: :param là id dòng đơn (sản phẩm).
func (h *Handlers) SiteGuardItem(param string) gin.HandlerFunc {
	return siteGuard(param, func(c *gin.Context, id uint) error {
		return h.svc.Site.CanSeeItem(actor(c), id)
	})
}

// SiteGuardBatch: :param là id batch — batch phải thuộc nơi mình.
func (h *Handlers) SiteGuardBatch(param string) gin.HandlerFunc {
	return siteGuard(param, func(c *gin.Context, id uint) error {
		return h.svc.Site.CanSeeBatch(actor(c), id)
	})
}

// SiteGuardShipOrder: :param là id đơn, dùng cho route thuộc bước xuất kho (lấy /
// in label, chọn đơn vị gửi): như SiteGuardOrder, thêm 403 khi đơn còn phần ở
// xưởng khác.
func (h *Handlers) SiteGuardShipOrder(param string) gin.HandlerFunc {
	return siteGuard(param, func(c *gin.Context, id uint) error {
		return h.svc.Site.CanShipOrders(actor(c), []uint{id})
	})
}

// SiteGuardHandoff: :param là id phiếu bàn giao — đơn của phiếu phải thuộc nơi
// mình VÀ không còn phần ở xưởng khác (bàn giao là xuất kho).
func (h *Handlers) SiteGuardHandoff(param string) gin.HandlerFunc {
	return siteGuard(param, func(c *gin.Context, id uint) error {
		return h.svc.Site.CanShipHandoff(actor(c), id)
	})
}

// SiteGuardBasket: :param là id giỏ chờ — đơn của giỏ phải thuộc nơi mình VÀ
// không còn phần ở xưởng khác (giỏ gom hàng để đóng gói một đơn).
func (h *Handlers) SiteGuardBasket(param string) gin.HandlerFunc {
	return siteGuard(param, func(c *gin.Context, id uint) error {
		return h.svc.Site.CanShipBasket(actor(c), id)
	})
}

// DenySiteRestricted: route không dành cho tài khoản bị giới hạn nơi sản xuất
// (danh mục cửa hàng, chi tiết seller, tạo đơn bảo hành…) — 403 thẳng.
func DenySiteRestricted() gin.HandlerFunc {
	return func(c *gin.Context) {
		if siteOf(c) != "" {
			response.AbortForbidden(c, "Tài khoản xưởng "+siteOf(c)+" không dùng được chức năng này")
			return
		}
		c.Next()
	}
}
