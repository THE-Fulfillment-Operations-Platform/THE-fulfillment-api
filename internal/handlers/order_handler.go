package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"the-fulfillment/backend/internal/middleware"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
	"the-fulfillment/backend/internal/response"
	"the-fulfillment/backend/internal/services"
)

// ListOrders lists orders with filters (store, sku, status, date). GET /api/orders
func (h *Handlers) ListOrders(c *gin.Context) {
	p := pageFrom(c)
	f, ok := orderFilterOrFail(c)
	if !ok {
		return
	}
	f.Page = p
	rows, total, err := h.svc.Order.ListOrders(f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.List(c, rows, metaFor(p, total))
}

// orderFilterFrom reads the order-list query parameters (everything but the
// page). Shared by the list and the journey Excel export, so "xuất đúng tập đơn
// đang lọc" holds by construction: the two can never read a filter differently.
func orderFilterFrom(c *gin.Context) repositories.OrderFilter {
	return repositories.OrderFilter{
		// Tài khoản bị giới hạn nơi sản xuất: chỉ đơn có phần ở batch nơi mình (ép).
		Site: siteOf(c),
		// ?production_site=BG|HN|SPLIT — ô lọc Nơi SX (nơi suy từ batch), AND với Site.
		ProductionSite: orderSiteQuery(c),
		// ?with_site=1 — kèm production_site(s) của từng đơn (một câu lệnh gộp nữa).
		WithSite:     c.Query("with_site") == "1" || c.Query("with_site") == "true",
		SellerID:     uintQueryPtr(c, "seller_id"),
		StoreID:      uintQueryPtr(c, "store_id"),
		SKUCode:      c.Query("sku"),
		SellerStatus: c.Query("status"),
		StoreOrderID: c.Query("store_order_id"),
		// Nửa mở [date_from, date_to): date_to là cận trên LOẠI TRỪ, như
		// handed_over_to (web gửi đầu phút / đầu ngày kế tiếp, apiInstantBefore).
		DateFrom:   timeQueryPtr(c, "date_from"),
		DateBefore: timeQueryPtr(c, "date_to"),
		// Customer-support lookup: one box (?search=) or a named field when the
		// operator knows what they are holding.
		Search:         c.Query("search"),
		InternalCode:   c.Query("internal_code"),
		TrackingNumber: c.Query("tracking_number"),
		ShippingName:   c.Query("shipping_name"),
		ShippingPhone:  c.Query("shipping_phone"),
		TrackingStatus: c.Query("tracking_status"),
		HasTracking:    boolQueryPtr(c, "has_tracking"),
		HandedOver:     boolQueryPtr(c, "handed_over"),
		HandedOverFrom: timeQueryPtr(c, "handed_over_from"),
		HandedOverTo:   timeQueryPtr(c, "handed_over_to"),
	}
}

// orderSiteQuery đọc ?production_site= của danh sách đơn / sản phẩm: BG, HN hoặc
// SPLIT (không phân biệt hoa thường). Rỗng = không lọc. Giá trị lạ giữ nguyên để
// checkOrderSiteFilter trả 400 (orderFilterOrFail / itemFilterOrFail), không âm thầm
// bỏ lọc.
func orderSiteQuery(c *gin.Context) string {
	return models.NormalizeSite(c.Query("production_site"))
}

// checkOrderSiteFilter: nil khi ô lọc Nơi SX rỗng hoặc hợp lệ; còn lại 400
// INVALID_PRODUCTION_SITE (như /api/batches).
func checkOrderSiteFilter(site string) error {
	if site == "" || models.IsOrderSiteFilter(site) {
		return nil
	}
	return services.InvalidSiteError(site, models.OrderSiteFilterCodes())
}

// orderFilterOrFail / itemFilterOrFail: orderFilterFrom / itemFilterFrom kèm kiểm
// các tham số phải báo lỗi thay vì bỏ qua (?production_site= lạ). false = đã trả
// lỗi, handler dừng. Mọi handler nhận bộ lọc từ URL dùng hai hàm này.
func orderFilterOrFail(c *gin.Context) (repositories.OrderFilter, bool) {
	f := orderFilterFrom(c)
	if err := checkOrderSiteFilter(f.ProductionSite); err != nil {
		response.Fail(c, err)
		return f, false
	}
	return f, true
}

func itemFilterOrFail(c *gin.Context) (repositories.ItemFilter, bool) {
	f := itemFilterFrom(c)
	if err := checkOrderSiteFilter(f.ProductionSite); err != nil {
		response.Fail(c, err)
		return f, false
	}
	return f, true
}

// GetOrder returns full order detail. GET /api/orders/:id
func (h *Handlers) GetOrder(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	o, err := h.svc.Order.GetOperationalOrder(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, o)
}

// OrderTimeline returns when each stage of the order finished and who did it.
// GET /api/orders/:id/timeline
func (h *Handlers) OrderTimeline(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	t, err := h.svc.Order.OrderTimeline(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, t)
}

// CreateOrderDirect manually creates a single order (convenience/TODO path).
// POST /api/orders
func (h *Handlers) CreateOrderDirect(c *gin.Context) {
	var in services.DirectOrderInput
	if !bindJSON(c, &in) {
		return
	}
	o, err := h.svc.Order.CreateOrderDirect(actor(c), in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.Created(c, o)
}

// UpdateOrder edits an order (shipping/note/items) as an internal manager.
// PUT /api/orders/:id
func (h *Handlers) UpdateOrder(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.UpdateOrderInput
	if !bindJSON(c, &in) {
		return
	}
	o, err := h.svc.Order.UpdateOrder(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, o)
}

// CancelOrder is an internal (OPS/ADMIN/OWNER) manual cancellation with a reason.
// POST /api/orders/:id/cancel
func (h *Handlers) CancelOrder(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	o, err := h.svc.Order.CancelOrder(actor(c), id, bindNote(c).Reason)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, o)
}

// DeleteOrder soft-deletes an order (ADMIN/OWNER only). DELETE /api/orders/:id
func (h *Handlers) DeleteOrder(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	if err := h.svc.Order.DeleteOrder(actor(c), id); err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, gin.H{"deleted": true, "id": id})
}

// BulkDeleteOrders soft-deletes many orders in one request (ADMIN/OWNER only).
// Orders already in production come back in `skipped` with a reason instead of
// being deleted.
// POST /api/orders/bulk-delete  { "ids": [1,2,3] }
func (h *Handlers) BulkDeleteOrders(c *gin.Context) {
	var in struct {
		IDs []uint `json:"ids" binding:"required,min=1"`
	}
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Order.DeleteOrders(actor(c), in.IDs)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// UpdateOrderTracking sets tracking number/status/carrier/url on an order.
// PATCH /api/orders/:id/tracking
func (h *Handlers) UpdateOrderTracking(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.UpdateTrackingInput
	if !bindJSON(c, &in) {
		return
	}
	o, err := h.svc.Order.UpdateTracking(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, o)
}

// SellerUpdateOrder lets a seller edit their own order while still in review.
// PUT /api/seller/orders/:id
func (h *Handlers) SellerUpdateOrder(c *gin.Context) {
	sellerID, ok := sellerIDFrom(c)
	if !ok {
		return
	}
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.UpdateOrderInput
	if !bindJSON(c, &in) {
		return
	}
	o, err := h.svc.Order.SellerUpdateOrder(actor(c), sellerID, id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, o)
}

// ---------- Items ----------

func itemFilterFrom(c *gin.Context) repositories.ItemFilter {
	// Cancelled lines are hidden from every work list, but a caller asking for the
	// cancelled orders is asking for history: keeping them hidden there would make
	// the "Đã huỷ" filter answer "không có đơn nào" for every cancelled order,
	// since cancelling an order cancels all of its lines.
	reviewStatus := c.Query("review_status")
	includeCancelled := c.Query("include_cancelled") == "true" ||
		reviewStatus == string(models.ReviewCancelled)
	return repositories.ItemFilter{
		Page: pageFrom(c),
		// Tài khoản bị giới hạn nơi sản xuất: chỉ sản phẩm có phần ở batch nơi mình (ép).
		Site: siteOf(c),
		// ?production_site=BG|HN|SPLIT — ô lọc Nơi SX theo nơi của đơn cha, AND với Site.
		ProductionSite: orderSiteQuery(c),
		// ?with_site=1 — kèm production_site(s) của đơn cha (chỉ màn Đơn hàng bật).
		WithSite: c.Query("with_site") == "1" || c.Query("with_site") == "true",
		// ?seller_id= nhận nhiều id (?seller_id=3,7 hoặc lặp khoá): sản phẩm của
		// đơn thuộc BẤT KỲ seller nào trong đó. Một id = y như trước.
		SellerIDs:    uintListQuery(c, "seller_id"),
		StoreID:      uintQueryPtr(c, "store_id"),
		StoreOrderID: strings.TrimSpace(c.Query("store_order_id")),
		SKUCode:      c.Query("sku"),
		InternalCode: strings.TrimSpace(c.Query("internal_code")),
		Search:       strings.TrimSpace(c.Query("q")),
		// ?status= nhận một hoặc nhiều giá trị (?status=A,B hoặc lặp khoá), OR với
		// nhau: trạng thái nội bộ (QC_PASSED = "Đã QC" như chip, xem baseQuery) hoặc
		// token FILES_READY / FILES_MISSING / PACKED / HANDED_OVER
		// (repositories/status_filter.go). Một trạng thái thật = y như trước.
		// handed_over / packed / files bên dưới là tham số kiểu cũ, AND với ?status=.
		InternalStatuses: stringListQuery(c, "status"),
		Warranty:         warrantyFilter(c.Query("warranty")),
		// ?overdue=1|overdue|due_soon — đơn quá hạn / sắp quá hạn (deadline_repo.go).
		Overdue: overdueFilter(c.Query("overdue")),
		// ?finishing=at_cut|transferred — còn ở khu cắt / đã sang hoàn thiện (anh Kiên 22/12).
		Finishing:        repositories.NormalizeFinishingFilter(c.Query("finishing")),
		WarrantyEligible: services.WarrantyPolicy.PressableScope(actor(c).Role),
		HandedOver:       c.Query("handed_over") == "1" || c.Query("handed_over") == "true",
		Packed:           c.Query("packed") == "1" || c.Query("packed") == "true",
		// ?files=ready|missing — tách "Chờ xử lý" theo đã có file SX hay chưa (màn
		// Đơn hàng/Sản phẩm, cùng nghĩa với ?files= của màn Batch).
		Files: itemFilesFilter(c.Query("files")),
		// ?label=yes|no — đơn đã / chưa up label ngoài (link label của file import).
		ExternalLabel:    itemLabelFilter(c.Query("label")),
		DesignStatus:     c.Query("design_status"),
		ReviewStatus:     reviewStatus,
		IncludeCancelled: includeCancelled,
		// ?batch= = MÃ batch người dùng thấy (#102909 / 102909), khớp đúng mã — ô
		// Batch ID của màn Đơn hàng gửi tham số này. ?batch_id= = id nội bộ (1909),
		// giữ cho tương thích và cho cú gõ rõ "id 1909" ở ô đó.
		BatchID:    uintQueryPtr(c, "batch_id"),
		BatchCode:  strings.TrimSpace(c.Query("batch")),
		MaterialID: uintQueryPtr(c, "material_id"),
		// Nửa mở [date_from, date_to): date_to là cận trên LOẠI TRỪ (web gửi đầu
		// phút / đầu ngày kế tiếp theo giờ máy, utils/dateRange apiInstantBefore).
		DateFrom:   timeQueryPtr(c, "date_from"),
		DateBefore: timeQueryPtr(c, "date_to"),
		// Khoảng đơn xuất kho, nửa mở [handed_over_from, handed_over_to) — như
		// /api/orders. Ngày trơn YYYY-MM-DD = 00:00 giờ xưởng (VN): ô "Đã xuất kho" ở
		// Tổng quan gửi ngày VN, cận trên là ngày KẾ TIẾP.
		HandedOverFrom:   timeQueryPtr(c, "handed_over_from"),
		HandedOverBefore: timeQueryPtr(c, "handed_over_to"),
		SortBy:           c.Query("sort"),
		SortDir:          c.Query("order"),
		// ?with_seller=1 — kèm seller của đơn. Mặc định tắt vì đó là một round
		// trip nữa tới DB ở đầu kia internet, và phần lớn màn đọc /api/items
		// (hàng chờ thiết kế, chọn hàng gom batch) không in tên seller. Màn Đơn
		// hàng thì có cột Seller và bộ lọc theo seller nên nó tự bật.
		WithSeller: c.Query("with_seller") == "1" || c.Query("with_seller") == "true",
		// ?with_files=1 — kèm cờ production_files_ready ("Đã có file SX") cho từng
		// dòng: một câu lệnh nữa, nên chỉ màn Đơn hàng/Sản phẩm bật.
		WithFilesReady: c.Query("with_files") == "1" || c.Query("with_files") == "true",
		// ?channel=<id>|unknown — Đơn vị gửi của đơn; unknown = chưa rõ (NULL).
		Channel: repositories.ParseChannelFilter(c.Query("channel")),
	}
}

// ListItems lists order items with filters. GET /api/items
func (h *Handlers) ListItems(c *gin.Context) {
	f, ok := itemFilterOrFail(c)
	if !ok {
		return
	}
	// warranty_eligible = "this caller can press Bảo hành on this order now" (role,
	// eligibility and the chain's unfinished-warranty guard, all from WarrantyPolicy),
	// so the role list and rules stay in the policy and are not copied into the web.
	rows, total, err := h.svc.Order.ListItemsAs(actor(c).Role, f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.List(c, rows, metaFor(f.Page, total))
}

// ExportItemsXLSX streams every item matching the orders screen's filters (same
// query params as GET /api/items, no paging) as .xlsx. GET /api/items/export.xlsx
func (h *Handlers) ExportItemsXLSX(c *gin.Context) {
	f, ok := itemFilterOrFail(c)
	if !ok {
		return
	}
	data, filename, err := h.svc.Order.ItemsExportXLSX(f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Data(http.StatusOK, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", data)
}

// GetItem returns a single item. GET /api/items/:id
func (h *Handlers) GetItem(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	it, err := h.svc.Order.GetItem(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, it)
}

// ActionCounts backs the sidebar badges: one request and one query instead of the
// four list endpoints the sidebar used to poll.
// GET /api/action-counts
func (h *Handlers) ActionCounts(c *gin.Context) {
	if a := actor(c); a.Site != "" {
		// Tài khoản bị giới hạn nơi sản xuất không có màn Chờ duyệt / Yêu cầu huỷ;
		// ghi chú chỉ đếm cái gắn với đơn / batch nơi mình.
		counts, err := h.svc.Order.ActionCountsForSite(a.Site)
		if err != nil {
			response.Fail(c, err)
			return
		}
		response.OK(c, counts)
		return
	}
	counts, err := h.svc.Order.ActionCounts(actor(c).Role)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, counts)
}

// ---------- Design queue ----------

// DesignQueue lists items needing design. GET /api/design-queue
func (h *Handlers) DesignQueue(c *gin.Context) {
	f, ok := itemFilterOrFail(c)
	if !ok {
		return
	}
	rows, total, err := h.svc.Order.DesignQueue(f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.List(c, rows, metaFor(f.Page, total))
}

// DesignDownloadableItems lists every design-queue item that already has a design
// file, matching ?q= (internal_code/sku_code), ?material_id= and ?batch=. It backs
// the "Tải ZIP" dialog's pick-list, so the filtering runs over the whole queue on
// the server rather than a single loaded page. GET /api/design-queue/downloadable
func (h *Handlers) DesignDownloadableItems(c *gin.Context) {
	f, ok := itemFilterOrFail(c)
	if !ok {
		return
	}
	rows, err := h.svc.Order.DesignDownloadableItems(f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, rows)
}

// DownloadDesignAssetsZip streams ONLY the original design files (front/back, no
// mockup/print/cut) of the design queue as a ZIP. Everything lands in one folder
// named per DesignAssetsFolder — "Batch_<code>" when ?batch= narrows the queue,
// else "Design_<date>". An optional ?item_ids=1,2,3 restricts the export to the
// ticked rows; omitting it bundles the whole queue matching ?q=/?material_id=/
// ?batch= (the same filters as the pick-list). GET /api/design-queue/assets.zip
func (h *Handlers) DownloadDesignAssetsZip(c *gin.Context) {
	batch := strings.TrimSpace(c.Query("batch"))
	q := services.DesignZipQuery{
		IDs:        parseUintCSV(c.Query("item_ids")),
		Batch:      batch,
		Search:     strings.TrimSpace(c.Query("q")),
		MaterialID: uintQueryPtr(c, "material_id"),
	}
	folder := services.DesignAssetsFolder(batch, time.Now())
	c.Header("Content-Disposition", `attachment; filename="`+folder+`.zip"`)
	c.Header("Content-Type", "application/zip")
	if err := h.svc.Order.StreamDesignAssetsZip(c.Request.Context(), c.Writer, q, folder); err != nil {
		failZipStream(c, err)
	}
}

// parseUintCSV turns "1,2,3" into []uint, silently dropping blanks and non-numeric
// tokens. Returns nil for an empty string so callers treat it as "no filter".
func parseUintCSV(s string) []uint {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []uint
	for _, tok := range strings.Split(s, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if v, err := strconv.ParseUint(tok, 10, 64); err == nil {
			out = append(out, uint(v))
		}
	}
	return out
}

// UpdateItemDesign saves print/cut/mockup files and (optionally) sets design ready.
// PATCH /api/items/:id/design
func (h *Handlers) UpdateItemDesign(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.UpdateDesignInput
	if !bindJSON(c, &in) {
		return
	}
	it, err := h.svc.Order.UpdateItemDesign(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, it)
}

// BulkSetDesignReady marks many design-queue items ready at once, so a designer can
// clear a whole material's orders without opening each. POST /api/design-queue/set-ready
func (h *Handlers) BulkSetDesignReady(c *gin.Context) {
	var in struct {
		ItemIDs []uint `json:"item_ids" binding:"required,min=1"`
	}
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Order.BulkSetDesignReady(actor(c), in.ItemIDs)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// DesignQueueMaterials lists the materials that have items in the design queue, with
// counts, so the NVL filter only offers materials that actually have work.
// GET /api/design-queue/materials
func (h *Handlers) DesignQueueMaterials(c *gin.Context) {
	f, ok := itemFilterOrFail(c)
	if !ok {
		return
	}
	rows, err := h.svc.Order.DesignQueueMaterials(f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, rows)
}

// DesignQueueSKUs lists the SKU codes that have items in the design queue, with
// counts, so the SKU filter only offers SKUs that actually have work.
// GET /api/design-queue/skus
func (h *Handlers) DesignQueueSKUs(c *gin.Context) {
	f, ok := itemFilterOrFail(c)
	if !ok {
		return
	}
	rows, err := h.svc.Order.DesignQueueSKUs(f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, rows)
}

// MaterialBuckets returns design-ready unbatched item counts per material.
// GET /api/design-queue/material-buckets
func (h *Handlers) MaterialBuckets(c *gin.Context) {
	buckets, err := h.svc.Order.MaterialBuckets()
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, buckets)
}

// DesignReadyItemsForMaterial lists design-ready, unbatched items for a material.
// GET /api/design-queue/material/:materialId/items
func (h *Handlers) DesignReadyItemsForMaterial(c *gin.Context) {
	materialID, ok := uintParam(c, "materialId")
	if !ok {
		return
	}
	p := pageFrom(c)
	rows, total, err := h.svc.Order.DesignReadyItemsForMaterial(materialID, p, c.Query("sort"), c.Query("order"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.List(c, rows, metaFor(p, total))
}

// ---------- Seller view ----------

// SellerOrders returns the seller-scoped, sanitized order list (high-level
// status only). GET /api/seller/orders
func (h *Handlers) SellerOrders(c *gin.Context) {
	claims := middleware.CurrentClaims(c)
	if claims == nil || claims.SellerID == nil {
		response.AbortForbidden(c, "Seller account required")
		return
	}
	p := pageFrom(c)
	f := repositories.OrderFilter{
		Page:         p,
		StoreOrderID: c.Query("store_order_id"),
		DateFrom:     timeQueryPtr(c, "date_from"),
		DateTo:       timeQueryPtr(c, "date_to"),
	}
	// The seller's status filter spans two columns: PRODUCTION…SHIPPED are
	// production phases, while CANCELLED is a review state. Sellers still owe money
	// on orders cancelled mid-production, so they must be able to pull that list up
	// — filtering it as a seller_status would silently match nothing.
	if status := c.Query("status"); status == string(models.ReviewCancelled) {
		f.ReviewStatus = status
	} else {
		f.SellerStatus = status
	}
	rows, total, err := h.svc.Order.SellerOrders(*claims.SellerID, f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.List(c, rows, metaFor(p, total))
}

// SellerOrderDetail returns one sanitized order for the seller. GET /api/seller/orders/:id
func (h *Handlers) SellerOrderDetail(c *gin.Context) {
	claims := middleware.CurrentClaims(c)
	if claims == nil || claims.SellerID == nil {
		response.AbortForbidden(c, "Seller account required")
		return
	}
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	v, err := h.svc.Order.SellerOrderDetail(*claims.SellerID, id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, v)
}

// SellerOrderHistory returns the sanitized order timeline for the seller.
// GET /api/seller/orders/:id/history
func (h *Handlers) SellerOrderHistory(c *gin.Context) {
	claims := middleware.CurrentClaims(c)
	if claims == nil || claims.SellerID == nil {
		response.AbortForbidden(c, "Seller account required")
		return
	}
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	// Ownership is checked inside the service, not here: the history text can name
	// the destination and the cancellation reason, so enumerating order ids must
	// not reveal another seller's order even by the shape of the reply.
	events, err := h.svc.Order.SellerOrderHistory(*claims.SellerID, id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, events)
}

// WarrantyInfo says whether the Bảo hành button works for an order.
// GET /api/orders/:id/warranty-info
func (h *Handlers) WarrantyInfo(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	info, err := h.svc.Order.WarrantyInfo(actor(c), id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, info)
}

// ListWarranties lists the warranty orders under an order.
// GET /api/orders/:id/warranties
func (h *Handlers) ListWarranties(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	rows, err := h.svc.Order.ListWarranties(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, rows)
}

// CreateWarranty creates a warranty order from a delivered / returned order.
// POST /api/orders/:id/warranty
func (h *Handlers) CreateWarranty(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.CreateWarrantyInput
	if !bindJSON(c, &in) {
		return
	}
	o, err := h.svc.Order.CreateWarranty(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.Created(c, o)
}

// warrantyFilter whitelists ?warranty= for the item list: eligible | child | root.
// Anything else means "no filter".
func warrantyFilter(v string) string {
	switch v {
	case "eligible", "child", "root":
		return v
	}
	return ""
}

// itemFilesFilter whitelists ?files= for the item list: ready | missing.
// Anything else means "no filter".
func itemLabelFilter(v string) string {
	switch v {
	case "yes", "no":
		return v
	}
	return ""
}

func itemFilesFilter(v string) string {
	switch v {
	case "ready", "missing":
		return v
	}
	return ""
}

// overdueFilter: ?overdue= của danh sách sản phẩm. Giá trị lạ = không lọc.
func overdueFilter(v string) string {
	switch v {
	case "1", "true", repositories.OverdueOnly:
		return repositories.OverdueOnly
	case repositories.DueSoonOnly:
		return repositories.DueSoonOnly
	}
	return ""
}

// ProductionDeadlines: thời gian SX theo nơi. GET /api/production-deadlines
func (h *Handlers) ProductionDeadlines(c *gin.Context) {
	rows, err := h.svc.Order.ProductionDeadlines()
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, rows)
}

// SetProductionDeadline: PUT /api/production-deadlines {site, days}
func (h *Handlers) SetProductionDeadline(c *gin.Context) {
	var in services.ProductionDeadlineInput
	if !bindJSON(c, &in) {
		return
	}
	rows, err := h.svc.Order.SetProductionDeadline(actor(c), in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, rows)
}

// OverdueSummary: số đơn / batch quá hạn cho banner + Tổng quan, đếm toàn bộ
// theo nơi của tài khoản. GET /api/overdue-summary
func (h *Handlers) OverdueSummary(c *gin.Context) {
	out, err := h.svc.Order.OverdueSummary(siteOf(c))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, out)
}
