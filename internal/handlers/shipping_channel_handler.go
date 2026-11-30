package handlers

import (
	"github.com/gin-gonic/gin"

	"the-fulfillment/backend/internal/response"
	"the-fulfillment/backend/internal/services"
)

// ---------- "Đơn vị gửi" (shipping channels) ----------

// ListShippingChannels returns every live channel, active or not, in screen
// order. ?with_counts=1 adds order_count (live orders per channel) for the
// settings screen. GET /api/shipping-channels
func (h *Handlers) ListShippingChannels(c *gin.Context) {
	withCounts := c.Query("with_counts") == "1" || c.Query("with_counts") == "true"
	rows, err := h.svc.ShippingChannel.List(withCounts)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, rows)
}

// CreateShippingChannel adds a channel. POST /api/shipping-channels
func (h *Handlers) CreateShippingChannel(c *gin.Context) {
	var in services.ShippingChannelInput
	if !bindJSON(c, &in) {
		return
	}
	saved, err := h.svc.ShippingChannel.Create(actor(c), in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.Created(c, saved)
}

// UpdateShippingChannel edits a channel. PUT /api/shipping-channels/:id
func (h *Handlers) UpdateShippingChannel(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.ShippingChannelInput
	if !bindJSON(c, &in) {
		return
	}
	saved, err := h.svc.ShippingChannel.Update(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, saved)
}

// DeleteShippingChannel removes a channel no order uses (used ones can only be
// deactivated). DELETE /api/shipping-channels/:id
func (h *Handlers) DeleteShippingChannel(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	if err := h.svc.ShippingChannel.Delete(actor(c), id); err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, gin.H{"deleted": true})
}

// SetOrderShippingChannel states an order's channel ({"shipping_channel_id": 3})
// or hands it back to the label-link rule ({"auto": true}) — the pick on the
// "Quét in label" screen and on the order page. PUT /api/orders/:id/shipping-channel
func (h *Handlers) SetOrderShippingChannel(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.SetShippingChannelInput
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Order.SetShippingChannel(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}
