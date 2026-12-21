package handlers

import (
	"github.com/gin-gonic/gin"

	"the-fulfillment/backend/internal/response"
)

// FinishingBoard: "còn ở khu cắt" + "vừa chuyển hôm nay". GET /api/finishing?site=BG
func (h *Handlers) FinishingBoard(c *gin.Context) {
	res, err := h.svc.Finishing.Board(actor(c), c.Query("site"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// FinishingScan: quét tem sản phẩm khi bê từ khu cắt sang khu hoàn thiện.
// POST /api/finishing/scan {"code": "..."}
func (h *Handlers) FinishingScan(c *gin.Context) {
	var in struct {
		Code string `json:"code"`
	}
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Finishing.Scan(actor(c), in.Code)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// FinishingSummary: số cho khối "Chuyển hoàn thiện" ở Tổng quan. GET /api/finishing/summary
func (h *Handlers) FinishingSummary(c *gin.Context) {
	res, err := h.svc.Finishing.Summary(actor(c), c.Query("site"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}
