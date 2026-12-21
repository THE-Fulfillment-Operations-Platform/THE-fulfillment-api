package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
	"the-fulfillment/backend/internal/response"
	"the-fulfillment/backend/internal/services"
)

// CreateBatch creates a production batch for one material. POST /api/batches
func (h *Handlers) CreateBatch(c *gin.Context) {
	var in services.CreateBatchInput
	if !bindJSON(c, &in) {
		return
	}
	batches, skipped, err := h.svc.Batch.Create(actor(c), in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	// `batches` is the full answer (one flat batch per sheet); `batch` is the
	// first of them, kept so a client built for the single-batch shape still works.
	response.Created(c, gin.H{"batches": batches, "batch": batches[0], "skipped_item_ids": skipped})
}

// ListBatches lists batches with filters (material, status, priority, date).
// GET /api/batches
func (h *Handlers) ListBatches(c *gin.Context) {
	f := batchFilterFrom(c)
	if err := checkBatchStages(f); err != nil {
		response.Fail(c, err)
		return
	}
	rows, total, err := h.svc.Batch.List(f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.List(c, rows, metaFor(f.Page, total))
}

// BatchStageCounts đếm batch theo chặng dưới cùng bộ lọc của GET /api/batches
// (trừ status / stage / open). GET /api/batches/stage-counts
func (h *Handlers) BatchStageCounts(c *gin.Context) {
	f := batchFilterFrom(c)
	if f.ProductionSite != "" && !models.IsKnownSite(f.ProductionSite) {
		response.Fail(c, services.InvalidSiteError(f.ProductionSite, models.SiteCodes()))
		return
	}
	out, err := h.svc.Batch.StageCounts(f)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, out)
}

// BatchFilterOptions trả chất liệu / seller / ưu tiên đang có trong batch, kèm số
// batch. GET /api/batches/filter-options
func (h *Handlers) BatchFilterOptions(c *gin.Context) {
	out, err := h.svc.Batch.FilterOptionsForSite(siteOf(c))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, out)
}

// checkBatchStages: ?stage= lạ thì 400 nêu rõ giá trị hợp lệ, thay vì âm thầm trả
// danh sách rỗng (web cũ/mới lệch nhau thì thấy ngay).
func checkBatchStages(f repositories.BatchFilter) error {
	for _, s := range f.Stages {
		if !repositories.IsBatchStage(s) {
			return badRequest("stage không hợp lệ: " + s + " (hợp lệ: " + strings.Join(repositories.AllBatchStages, ", ") + ")")
		}
	}
	if f.Sort != "" && f.Sort != "newest" && f.Sort != repositories.BatchSortOldest {
		return badRequest("sort không hợp lệ: " + f.Sort + " (newest | oldest)")
	}
	if f.ProductionSite != "" && !models.IsKnownSite(f.ProductionSite) {
		return services.InvalidSiteError(f.ProductionSite, models.SiteCodes())
	}
	return nil
}

// batchFilterFrom reads the batch list's query string (GET /api/batches).
func batchFilterFrom(c *gin.Context) repositories.BatchFilter {
	return repositories.BatchFilter{
		Page:       pageFrom(c),
		MaterialID: uintQueryPtr(c, "material_id"),
		// ?status= nhận một hoặc nhiều giá trị (?status=A,B hoặc ?status=A&status=B),
		// OR với nhau: trạng thái thật hoặc token FILES_READY / FILES_MISSING /
		// HANDED_OVER / HANDOVER_PENDING (repositories/status_filter.go). Một giá trị
		// là trạng thái thật thì y như trước (status=PENDING = mọi batch PENDING).
		Statuses: stringListQuery(c, "status"),
		Priority: c.Query("priority"),
		// Nửa mở [date_from, date_to): date_to là cận trên LOẠI TRỪ (web gửi đầu
		// phút / đầu ngày kế tiếp theo giờ máy, utils/dateRange apiInstantBefore).
		DateFrom:   timeQueryPtr(c, "date_from"),
		DateBefore: timeQueryPtr(c, "date_to"),
		// ?code= — mã nội bộ đơn ("100047") hoặc mã tem item ("100047_1/1"):
		// trả về (các) batch đang sản xuất đơn đó.
		Code: c.Query("code"),
		// ?seller_id= / ?store_order= — batch chứa hàng của seller đó / của đơn
		// có mã đơn shop khớp (chứa chuỗi, không phân biệt hoa thường).
		// seller_id nhận nhiều id (?seller_id=3,7 hoặc lặp khoá): batch có hàng của
		// BẤT KỲ seller nào trong đó.
		SellerIDs:  uintListQuery(c, "seller_id"),
		StoreOrder: c.Query("store_order"),
		// ?sku= — batch CHỨA dòng có mã SKU chứa chuỗi này (không phân biệt hoa thường).
		SKU: c.Query("sku"),
		// ?batch= ĐÚNG mã batch, có/không dấu # (từ 23/11 không còn khớp chuỗi con,
		// repositories/batch_code_match.go); ?q= ô tìm chung (batch / mã đơn / mã
		// đơn shop / seller), vẫn khớp chuỗi con.
		BatchCode: c.Query("batch"),
		Q:         c.Query("q"),
		// ?open=1 — chỉ batch còn việc (bảng sản xuất dùng), bỏ batch đã đóng vì
		// toàn bộ hàng bị huỷ ở QC.
		ExcludeClosed: c.Query("open") == "1" || c.Query("open") == "true",
		// ?files=ready|missing — tách "Chờ xử lý" theo đã đủ link in + cắt hay chưa.
		Files: c.Query("files"),
		// ?handover=done|pending — tách "Đã QC" theo đã bàn giao hết hay chưa. Đi kèm status=QC_PASSED.
		// files / handover là tham số kiểu cũ (lựa chọn đơn), AND với ?status=.
		Handover: c.Query("handover"),
		// ?handed_over_from / ?handed_over_to — batch ĐÃ XUẤT KHO HẾT mà phần còn
		// sống rời xưởng sau cùng trong khoảng đó, nửa mở (repositories BatchFilter.
		// HandedOverFrom). Ngày trơn = 00:00 giờ xưởng (VN). Ô "Đã xuất kho" ở Tổng quan.
		HandedOverFrom:   timeQueryPtr(c, "handed_over_from"),
		HandedOverBefore: timeQueryPtr(c, "handed_over_to"),
		// ?stage=A,B — chặng suy ra, loại trừ nhau (repositories/batch_stage.go), OR với
		// nhau. Bảng sản xuất: mỗi cột một chặng.
		Stages: stringListQuery(c, "stage"),
		// ?sort=oldest — cũ nhất trước (cột còn việc của bảng); mặc định mới nhất trước.
		Sort: strings.TrimSpace(c.Query("sort")),
		// ?overdue=1 — chỉ batch trễ (giữ phần của đơn quá hạn chưa xuất kho).
		Overdue: c.Query("overdue") == "1" || c.Query("overdue") == "true",
		// ?finishing=at_cut|transferred — batch có sản phẩm còn ở khu cắt / đã sang
		// hoàn thiện (anh Kiên 22/12).
		Finishing: repositories.NormalizeFinishingFilter(c.Query("finishing")),
		// ?production_site=BG|HN — ô lọc "Nơi SX".
		ProductionSite: models.NormalizeSite(c.Query("production_site")),
		// Tài khoản bị giới hạn nơi sản xuất: ép, không lấy từ URL.
		Site: siteOf(c),
	}
}

// GetBatch returns batch detail (items, SKU, mockup, files, status). GET /api/batches/:id
// BatchTimeline returns when the batch was created / printed / cut / QC'd and by whom.
// GET /api/batches/:id/timeline
func (h *Handlers) BatchTimeline(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	t, err := h.svc.Batch.BatchTimeline(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, t)
}

func (h *Handlers) GetBatch(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	// GetWithScrapHistory: batch đã đóng không còn phần nào sống, nên bản Get
	// thường trả về một batch trông như trống rỗng. Màn chi tiết của một tấm vừa
	// huỷ phải kể được nó đã làm ra những gì.
	b, err := h.svc.Batch.GetWithScrapHistory(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, b)
}

// ExportProductionTemplate streams a batch's legacy-compatible production
// template as an .xlsx download (columns split cleanly in Excel on any locale).
// GET /api/batches/:id/production-template.xlsx
func (h *Handlers) ExportProductionTemplate(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	data, filename, err := h.svc.Batch.ProductionTemplateXLSX(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Data(http.StatusOK, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", data)
}

// DownloadBatchAssetsZip streams a batch asset bundle as a ZIP download.
// GET /api/batches/:id/assets.zip
func (h *Handlers) DownloadBatchAssetsZip(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	batch, err := h.svc.Batch.GetWithScrapHistory(id)
	if err != nil {
		response.Fail(c, err)
		return
	}
	// assets=design → design-only bundle (front/back, no mockup/print/cut) named
	// per the INTERNALCODE_SKU_QUANTITY rule, in a Batch_<code>.zip. Anything else keeps the
	// full production bundle (backward compatible with the existing board button).
	designOnly := c.Query("assets") == "design"
	filename := "batch-" + strings.ReplaceAll(batch.Code, "#", "") + "-assets.zip"
	if designOnly {
		filename = services.BatchZipName(batch)
	}
	c.Header("Content-Disposition", "attachment; filename=\""+filename+"\"")
	c.Header("Content-Type", "application/zip")
	if err := h.svc.Batch.StreamBatchAssetsZip(c.Request.Context(), c.Writer, id, designOnly); err != nil {
		failZipStream(c, err)
	}
}

// SetBatchLink attaches/updates a batch's print or cut link (shared by every
// design in the batch). PATCH /api/batches/:id/links
func (h *Handlers) SetBatchLink(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.SetBatchLinkInput
	if !bindJSON(c, &in) {
		return
	}
	link, err := h.svc.Batch.SetBatchLink(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, link)
}

// DeleteBatch removes a not-yet-produced batch (for a split parent: the whole
// child tree), releasing its items back to the batching pool. Batches already
// printed/cut/QC'd are refused — that is the scrap/close flow's territory —
// unless every produced part belongs to an approved-cancelled order item (see
// BatchService.Delete).
// DELETE /api/batches/:id
func (h *Handlers) DeleteBatch(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	if err := h.svc.Batch.Delete(actor(c), id); err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, gin.H{"deleted": true})
}

// RemoveBatchItems bỏ một hoặc vài sản phẩm CHƯA sản xuất ra khỏi batch, trả
// chúng về hàng chờ Tạo batch (anh Kiên 01/12). Delete thu nhỏ: cùng cửa chặn
// "chưa sản xuất", không bỏ hết được (bỏ hết = Xoá batch) — xem
// BatchService.RemoveItems.
// POST /api/batches/:id/remove-items  {batch_item_ids: [...]}
func (h *Handlers) RemoveBatchItems(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.RemoveBatchItemsInput
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Batch.RemoveItems(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// UpdateBatchStatus moves a batch through Pending/Đã in/Đã cắt/Đã QC.
// PATCH /api/batches/:id/status
func (h *Handlers) UpdateBatchStatus(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.UpdateStatusInput
	if !bindJSON(c, &in) {
		return
	}
	b, err := h.svc.Batch.UpdateStatus(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, b)
}

// ScrapBatch huỷ một batch đã sản xuất: ghi bỏ mọi phần còn sống kèm lý do,
// đóng batch và trả sản phẩm về hàng chờ làm lại. Ngược lại với DeleteBatch —
// cái đó chỉ chạy khi chưa ai đụng vào và xoá sạch dấu vết.
// POST /api/batches/:id/scrap
func (h *Handlers) ScrapBatch(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.ScrapBatchInput
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Batch.Scrap(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// AutoCreateBatches batches the whole design-ready pool in one deliberate
// action: the system groups by material, splits by quota and generates codes —
// nobody picks rows or types names. POST /api/batches/auto
func (h *Handlers) AutoCreateBatches(c *gin.Context) {
	res, err := h.svc.Batch.AutoCreateBatches(actor(c))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// SetBatchLinkPair saves a batch's print + cut links as one atomic package.
// PUT /api/batches/:id/links
func (h *Handlers) SetBatchLinkPair(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var in services.SetBatchLinkPairInput
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Batch.SetBatchLinkPair(actor(c), id, in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// ExportBatchLinksXLSX streams the designer worksheet: one row per open PENDING
// batch, with immutable Batch ID + code + current links.
// GET /api/batches/links/export.xlsx
func (h *Handlers) ExportBatchLinksXLSX(c *gin.Context) {
	data, filename, err := h.svc.Batch.ExportBatchLinksXLSX()
	if err != nil {
		response.Fail(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Data(http.StatusOK, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", data)
}

// PreviewBatchLinkImport parses the uploaded batch-links sheet and returns the
// dry-run comparison without writing anything.
// POST /api/batches/links/import/preview (multipart: file=<xlsx|xlsm|csv>)
func (h *Handlers) PreviewBatchLinkImport(c *gin.Context) {
	src, _, f, ok := spreadsheetUpload(c)
	if !ok {
		return
	}
	defer f.Close()

	var rows []services.BatchLinkImportRow
	var err error
	if src == "XLSX" {
		rows, err = services.ParseBatchLinkImportXLSX(f)
	} else {
		rows, err = services.ParseBatchLinkImportCSV(f)
	}
	if err != nil {
		response.Fail(c, err)
		return
	}
	preview, err := h.svc.Batch.PreviewBatchLinkImport(actor(c), rows)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, preview)
}

// CommitBatchLinkImport applies a previewed batch-links import as one
// all-or-nothing transaction. POST /api/batches/links/import/commit
func (h *Handlers) CommitBatchLinkImport(c *gin.Context) {
	var in services.BatchLinkImportCommitInput
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Batch.CommitBatchLinkImport(actor(c), in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// SetBatchProductionSite chuyển nơi sản xuất cho một hoặc nhiều batch (admin).
// PATCH /api/batches/production-site  { batch_ids: [..], production_site: "HN" }
func (h *Handlers) SetBatchProductionSite(c *gin.Context) {
	var in services.SetBatchSiteInput
	if err := c.ShouldBindJSON(&in); err != nil {
		response.Fail(c, badRequest("Dữ liệu không hợp lệ"))
		return
	}
	res, err := h.svc.Batch.SetProductionSite(actor(c), in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// ---------- Thao tác theo lô (anh Kiên 18/12/2026) ----------

// parseIDList đọc "1,2,3" thành danh sách id; phần tử không phải số → false.
func parseIDList(raw string) ([]uint, bool) {
	var ids []uint
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return nil, false
		}
		ids = append(ids, uint(n))
	}
	return ids, true
}

// BatchLinkSampleXLSX: file mẫu 2 cột "Mã batch | Link".
// GET /api/batches/links/sample.xlsx
func (h *Handlers) BatchLinkSampleXLSX(c *gin.Context) {
	data, filename, err := h.svc.Batch.BatchLinkSampleXLSX()
	if err != nil {
		response.Fail(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Data(http.StatusOK, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", data)
}

// ExportBatchesDetailXLSX: nhiều batch trong một file — sheet "Tổng hợp" + mỗi
// batch một sheet. GET /api/batches/export-detail.xlsx?ids=1,2,3
func (h *Handlers) ExportBatchesDetailXLSX(c *gin.Context) {
	ids, ok := parseIDList(c.Query("ids"))
	if !ok {
		response.Fail(c, badRequest("Danh sách batch không hợp lệ"))
		return
	}
	// ?split=1 — mỗi batch một file "batch-<mã>.xlsx", gói zip (anh Kiên 22/12).
	if c.Query("split") == "1" && len(ids) > 1 {
		data, filename, err := h.svc.Batch.BatchesDetailZip(actor(c), ids)
		if err != nil {
			response.Fail(c, err)
			return
		}
		c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
		c.Data(http.StatusOK, "application/zip", data)
		return
	}
	data, filename, err := h.svc.Batch.BatchesDetailXLSX(actor(c), ids)
	if err != nil {
		response.Fail(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Data(http.StatusOK, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", data)
}

// PreviewBulkDeleteBatches: batch nào xoá được, batch nào bị chặn (kèm lý do).
// Không ghi gì. POST /api/batches/bulk-delete/preview {batch_ids}
func (h *Handlers) PreviewBulkDeleteBatches(c *gin.Context) {
	var in services.BulkDeleteBatchesInput
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Batch.PreviewBulkDelete(actor(c), in.BatchIDs)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

// BulkDeleteBatches xoá các batch đã xác nhận trong một transaction; một batch
// không còn xoá được thì không xoá batch nào. POST /api/batches/bulk-delete {batch_ids}
func (h *Handlers) BulkDeleteBatches(c *gin.Context) {
	var in services.BulkDeleteBatchesInput
	if !bindJSON(c, &in) {
		return
	}
	res, err := h.svc.Batch.BulkDelete(actor(c), in)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}
