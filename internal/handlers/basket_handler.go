package handlers

import (
	"github.com/gin-gonic/gin"

	"the-fulfillment/backend/internal/response"
	"the-fulfillment/backend/internal/services"
)

// ListBaskets returns every waiting basket in use. GET /api/baskets
func (h *Handlers) ListBaskets(c *gin.Context) {
	res, err := h.svc.Basket.List()
	if err != nil {
		response.Fail(c, err)
		return
	}
	// Tài khoản bị giới hạn nơi sản xuất: chỉ giỏ của đơn có phần ở batch nơi mình.
	if a := actor(c); a.Site != "" {
		kept := res[:0]
		for _, b := range res {
			if h.svc.Site.CanSeeOrder(a, b.OrderID) == nil {
				kept = append(kept, b)
			}
		}
		res = kept
	}
	response.OK(c, res)
}

// BasketForOrder tells whether an order sits in a basket or needs one — shown
// next to the product at the QC station. GET /api/baskets/order/:id
func (h *Handlers) BasketForOrder(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	res, err := h.svc.Basket.ForOrder(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// LookupBasket resolves a scan at the basket screen (basket label, order code or
// product tem). POST /api/baskets/lookup
func (h *Handlers) LookupBasket(c *gin.Context) {
	var in struct {
		Code string `json:"code"`
	}
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Basket.Lookup(in.Code)
	if err != nil {
		response.Fail(c, err)
		return
	}
	// Tài khoản bị giới hạn nơi sản xuất: mã của đơn nơi khác = như không có;
	// đơn còn phần ở xưởng khác thì 403 (giỏ là bước đóng gói).
	if a := actor(c); a.Site != "" && res != nil {
		var orderID uint
		if res.Basket != nil {
			orderID = res.Basket.OrderID
		} else if res.Order != nil {
			orderID = res.Order.OrderID
		}
		if orderID != 0 {
			if err := h.svc.Site.CanShipOrders(a, []uint{orderID}); err != nil {
				response.Fail(c, err)
				return
			}
		}
	}
	response.OK(c, res)
}

// CreateBasket puts an order into the lowest free basket (or returns the one it
// already has). POST /api/baskets
func (h *Handlers) CreateBasket(c *gin.Context) {
	var in struct {
		OrderID uint `json:"order_id" binding:"required"`
	}
	if !bindJSON(c, &in) {
		return
	}
	if err := h.svc.Site.CanShipOrders(actor(c), []uint{in.OrderID}); err != nil {
		response.Fail(c, err)
		return
	}
	b, created, err := h.svc.Basket.Create(actor(c), in.OrderID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	res := gin.H{"basket": b, "created": created}
	if created {
		response.Created(c, res)
		return
	}
	response.OK(c, res)
}

// ReleaseBasket confirms the order was bundled and frees the basket number.
// POST /api/baskets/:id/release
func (h *Handlers) ReleaseBasket(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.ReleaseInput
	if c.Request.ContentLength > 0 && !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Basket.Release(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}
