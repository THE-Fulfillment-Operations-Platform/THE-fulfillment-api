package services

import (
	"fmt"
	"sort"
	"strings"

	"github.com/xuri/excelize/v2"
	"gorm.io/gorm"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// Thao tác theo lô trên trang Batch sản xuất (anh Kiên 18/12/2026):
//   - file mẫu 2 cột "Mã batch | Link" cho luồng gắn link từ Excel (luồng xem
//     trước / xác nhận nằm ở batch_link_excel.go),
//   - xuất Excel chi tiết nhiều batch (mỗi batch một sheet + sheet Tổng hợp),
//   - xoá nhiều batch (xem trước batch nào xoá được / bị chặn, rồi xoá trong MỘT
//     transaction theo đúng cách xoá một batch).

// MaxBulkBatches giới hạn số batch mỗi lần xuất / xoá theo lô.
const MaxBulkBatches = 200

// ---------- file mẫu gắn link ----------

// BatchLinkSampleXLSX: file mẫu 2 cột cho xưởng tự điền. Chỉ có dòng tiêu đề —
// một dòng ví dụ mà người dùng quên xoá sẽ thành dòng lỗi lúc nhập.
func (s *BatchService) BatchLinkSampleXLSX() ([]byte, string, error) {
	grid := [][]string{{"Mã batch", "Link"}}
	data, err := buildTemplateXLSXWithNotes("Gắn link", grid, []float64{16, 70}, map[string]string{
		"Mã batch": "Mã batch như trên hệ thống, vd #101198 (thiếu dấu # cũng được). Mỗi batch một dòng.",
		"Link":     "Link http/https của bộ file sản xuất (thư mục Drive chứa file in + file cắt). Gắn vào cả Link in và Link cắt của batch.",
	})
	if err != nil {
		return nil, "", err
	}
	return data, "mau-gan-link-batch.xlsx", nil
}

// ---------- chung ----------

func cleanBulkIDs(ids []uint) ([]uint, error) {
	out := make([]uint, 0, len(ids))
	seen := map[uint]bool{}
	for _, id := range ids {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, apperr.BadRequest("Chưa chọn batch nào")
	}
	if len(out) > MaxBulkBatches {
		return nil, apperr.BadRequest(fmt.Sprintf("Tối đa %d batch mỗi lần", MaxBulkBatches))
	}
	return out, nil
}

// batchVisibleTo: batch thuộc nơi sản xuất của tài khoản (không giới hạn = mọi nơi).
func batchVisibleTo(a Actor, b *models.Batch) bool {
	return a.Site == "" || b.ProductionSite == a.Site
}

// ---------- xoá nhiều batch ----------

// BulkDeleteBatchRow là một batch trong hộp xác nhận xoá.
type BulkDeleteBatchRow struct {
	BatchID   uint   `json:"batch_id"`
	BatchCode string `json:"batch_code"`
	Reason    string `json:"reason,omitempty"`
}

// BulkDeleteBatchesPreview: batch sẽ xoá và batch bị chặn kèm lý do. Không ghi gì.
type BulkDeleteBatchesPreview struct {
	Deletable []BulkDeleteBatchRow `json:"deletable"`
	Blocked   []BulkDeleteBatchRow `json:"blocked"`
}

// BulkDeleteBatchesInput: danh sách batch người dùng đã xác nhận xoá.
type BulkDeleteBatchesInput struct {
	BatchIDs []uint `json:"batch_ids"`
}

// BulkDeleteBatchesResult: mã các batch đã xoá.
type BulkDeleteBatchesResult struct {
	Deleted      int      `json:"deleted"`
	DeletedCodes []string `json:"deleted_codes"`
}

// bulkDeleteBlockReason: lý do một batch KHÔNG được xoá theo lô ("" = xoá được).
// Chặt hơn xoá một batch: batch đã có file sản xuất (link in / cắt) cũng bị chặn —
// xoá theo lô chỉ dành cho batch đang chờ / tạo nhầm; batch đã có file mà vẫn cần
// xoá thì xoá từng cái ở màn chi tiết.
func bulkDeleteBlockReason(b *models.Batch, parts []repositories.BatchDeletePart, linkCount int) string {
	switch {
	case b.ClosedAt != nil:
		return "Batch đã đóng — giữ làm lịch sử sản xuất"
	case b.Status != models.StatusPending:
		return "Đã vào sản xuất (" + batchStatusLabel(b.Status) + ")"
	case len(deleteBlockingParts(parts)) > 0:
		return "Có phần đã sản xuất hoặc đã huỷ tại QC"
	case linkCount > 0:
		return "Đã có file sản xuất (link in/cắt) — xoá từng batch ở màn chi tiết nếu thật sự cần"
	}
	return ""
}

func batchStatusLabel(st models.InternalStatus) string {
	switch st {
	case models.StatusPrinted:
		return "Đã in"
	case models.StatusCut:
		return "Đã cắt"
	case models.StatusQCPassed:
		return "Đã QC"
	}
	return string(st)
}

// classifyBulkDelete chia ids thành xoá được / bị chặn bằng repo (thường hoặc
// trong transaction). lock = khoá dòng batch (chỉ dùng trong transaction).
func classifyBulkDelete(repo *repositories.Repositories, a Actor, ids []uint, lock bool) (*BulkDeleteBatchesPreview, map[uint]*models.Batch, error) {
	var rows []models.Batch
	var err error
	if lock {
		rows, err = repo.Batch.FindLiteManyForUpdate(ids)
	} else {
		rows, err = repo.Batch.FindLiteMany(ids)
	}
	if err != nil {
		return nil, nil, err
	}
	byID := map[uint]*models.Batch{}
	for i := range rows {
		if batchVisibleTo(a, &rows[i]) {
			byID[rows[i].ID] = &rows[i]
		}
	}
	found := make([]uint, 0, len(byID))
	for id := range byID {
		found = append(found, id)
	}
	parts, err := repo.Batch.PartsForDelete(found)
	if err != nil {
		return nil, nil, err
	}
	partsBy := map[uint][]repositories.BatchDeletePart{}
	for _, p := range parts {
		partsBy[p.BatchID] = append(partsBy[p.BatchID], p)
	}
	out := &BulkDeleteBatchesPreview{Deletable: []BulkDeleteBatchRow{}, Blocked: []BulkDeleteBatchRow{}}
	for _, id := range ids {
		b := byID[id]
		if b == nil {
			out.Blocked = append(out.Blocked, BulkDeleteBatchRow{BatchID: id, Reason: "Không tìm thấy batch (đã xoá hoặc không thuộc nơi sản xuất của bạn)"})
			continue
		}
		links, err := repo.Batch.LinksForBatch(id)
		if err != nil {
			return nil, nil, err
		}
		row := BulkDeleteBatchRow{BatchID: id, BatchCode: b.Code}
		if reason := bulkDeleteBlockReason(b, partsBy[id], len(links)); reason != "" {
			row.Reason = reason
			out.Blocked = append(out.Blocked, row)
			continue
		}
		out.Deletable = append(out.Deletable, row)
	}
	return out, byID, nil
}

// PreviewBulkDelete: hộp xác nhận — batch nào sẽ xoá, batch nào bị chặn và vì sao.
func (s *BatchService) PreviewBulkDelete(actor Actor, ids []uint) (*BulkDeleteBatchesPreview, error) {
	ids, err := cleanBulkIDs(ids)
	if err != nil {
		return nil, err
	}
	out, _, err := classifyBulkDelete(s.repo, actor, ids, false)
	if err != nil {
		return nil, apperr.Internal("could not check batches").Wrap(err)
	}
	return out, nil
}

// BulkDelete xoá các batch đã xác nhận trong MỘT transaction, theo đúng cách xoá
// một batch (phần batch xoá cứng, header + link xoá mềm, sản phẩm về hàng chờ gom
// batch). Khoá các batch, kiểm lại cùng luật với xem trước: chỉ cần một batch
// không còn xoá được (ai đó vừa gắn link / bấm Đã in) là huỷ CẢ lần xoá — người
// dùng xem trước lại thay vì đoán batch nào đã đi.
func (s *BatchService) BulkDelete(actor Actor, in BulkDeleteBatchesInput) (*BulkDeleteBatchesResult, error) {
	ids, err := cleanBulkIDs(in.BatchIDs)
	if err != nil {
		return nil, err
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var (
		itemIDs []uint
		parts   []repositories.BatchDeletePart
		links   []models.BatchLink
		byID    map[uint]*models.Batch
	)
	err = s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)
		check, found, err := classifyBulkDelete(txRepo, actor, ids, true)
		if err != nil {
			return err
		}
		if len(check.Blocked) > 0 {
			msgs := make([]string, 0, len(check.Blocked))
			for _, b := range check.Blocked {
				code := b.BatchCode
				if code == "" {
					code = fmt.Sprintf("ID %d", b.BatchID)
				}
				msgs = append(msgs, code+": "+b.Reason)
			}
			return apperr.Unprocessable("Không xoá batch nào — có batch không còn xoá được: " + strings.Join(msgs, "; ") + ". Hãy chọn lại.")
		}
		byID = found
		itemIDs, parts, links, err = deleteBatchesTx(txRepo, ids)
		return err
	})
	if err != nil {
		if ae, ok := apperr.As(err); ok {
			return nil, ae
		}
		return nil, apperr.Internal("could not delete batches").Wrap(err)
	}

	_, _ = recomputeOrderItemStatuses(s.repo, itemIDs, actor)

	res := &BulkDeleteBatchesResult{DeletedCodes: []string{}}
	for _, id := range ids {
		b := byID[id]
		var bParts []repositories.BatchDeletePart
		var bItems []uint
		seen := map[uint]bool{}
		for _, p := range parts {
			if p.BatchID == id {
				bParts = append(bParts, p)
				if !seen[p.OrderItemID] {
					seen[p.OrderItemID] = true
					bItems = append(bItems, p.OrderItemID)
				}
			}
		}
		var bLinks []models.BatchLink
		for _, l := range links {
			if l.BatchID == id {
				bLinks = append(bLinks, l)
			}
		}
		summary, meta := batchDeleteAudit(b.Code, bItems, bParts, bLinks)
		meta["source"] = "bulk-delete"
		bid := id
		s.audit.Log(actor, "BATCH_DELETE", "batch", &bid, summary, meta)
		res.Deleted++
		res.DeletedCodes = append(res.DeletedCodes, b.Code)
	}
	return res, nil
}

// ---------- xuất Excel nhiều batch ----------

// bulkExportLeadHeaders đứng đầu mỗi sheet; các cột còn lại là cột của file xuất
// một batch (ProductionTemplateGrid) trừ các cột đã đưa lên đầu.
var bulkExportLeadHeaders = []string{"Mã batch", "Sản phẩm", "SKU", "Số lượng", "Chất liệu"}

// Vị trí cột trong ProductionTemplateGrid đã đưa lên nhóm đầu.
const (
	tplColBatch    = 1
	tplColSKU      = 4
	tplColMaterial = 5
	tplColQuantity = 9
)

// sheetNameFor: tên sheet hợp lệ của Excel (≤31 ký tự, không : \ / ? * [ ]) và
// không trùng sheet đã có (so không phân biệt hoa thường, như Excel).
func sheetNameFor(code string, used map[string]bool) string {
	repl := strings.NewReplacer(":", "-", "\\", "-", "/", "-", "?", "", "*", "", "[", "(", "]", ")", "'", "")
	base := strings.TrimSpace(repl.Replace(code))
	if base == "" {
		base = "Batch"
	}
	if r := []rune(base); len(r) > 31 {
		base = string(r[:31])
	}
	name := base
	for n := 2; used[strings.ToLower(name)]; n++ {
		suffix := fmt.Sprintf(" (%d)", n)
		r := []rune(base)
		if len(r)+len([]rune(suffix)) > 31 {
			r = r[:31-len([]rune(suffix))]
		}
		name = string(r) + suffix
	}
	used[strings.ToLower(name)] = true
	return name
}

// bulkExportRows: các dòng dữ liệu của một batch theo cột của file nhiều batch.
func bulkExportRows(grid [][]string, productBySKU map[string]string) (header []string, rows [][]string) {
	skip := map[int]bool{tplColBatch: true, tplColSKU: true, tplColMaterial: true, tplColQuantity: true}
	header = append([]string{}, bulkExportLeadHeaders...)
	for i, h := range grid[0] {
		if !skip[i] {
			header = append(header, h)
		}
	}
	for _, r := range grid[1:] {
		row := []string{r[tplColBatch], productBySKU[models.NormalizeCode(r[tplColSKU])], r[tplColSKU], r[tplColQuantity], r[tplColMaterial]}
		for i, v := range r {
			if !skip[i] {
				row = append(row, v)
			}
		}
		rows = append(rows, row)
	}
	return header, rows
}

// BatchesDetailXLSX xuất nhiều batch vào MỘT file: sheet "Tổng hợp" gộp mọi batch
// (cột Mã batch đứng đầu), rồi mỗi batch một sheet tên = mã batch. Dữ liệu từng
// batch lấy từ cùng hàm với file xuất một batch (ProductionTemplateGrid), nên hai
// file luôn khớp nhau.
func (s *BatchService) BatchesDetailXLSX(actor Actor, ids []uint) ([]byte, string, error) {
	ids, err := cleanBulkIDs(ids)
	if err != nil {
		return nil, "", err
	}
	batches := make([]*models.Batch, 0, len(ids))
	var skuCodes []string
	grids := make([][][]string, 0, len(ids))
	for _, id := range ids {
		b, err := s.GetWithScrapHistory(id)
		if err != nil {
			return nil, "", err
		}
		if !batchVisibleTo(actor, b) {
			return nil, "", apperr.NotFound("Không tìm thấy batch")
		}
		g := ProductionTemplateGrid(b)
		for _, r := range g[1:] {
			skuCodes = append(skuCodes, r[tplColSKU])
		}
		batches = append(batches, b)
		grids = append(grids, g)
	}
	productBySKU := map[string]string{}
	if len(skuCodes) > 0 {
		skus, err := s.repo.SKU.ListByCodes(skuCodes)
		if err != nil {
			return nil, "", apperr.Internal("could not load SKU names").Wrap(err)
		}
		for i := range skus {
			productBySKU[models.NormalizeCode(skus[i].Code)] = skuProductName(&skus[i])
		}
	}

	f := excelize.NewFile()
	defer func() { _ = f.Close() }()
	const summary = "Tổng hợp"
	if err := f.SetSheetName("Sheet1", summary); err != nil {
		return nil, "", apperr.Internal("could not build workbook").Wrap(err)
	}
	used := map[string]bool{strings.ToLower(summary): true}

	var sumHeader []string
	var sumRows [][]string
	for i, b := range batches {
		header, rows := bulkExportRows(grids[i], productBySKU)
		if len(header) > len(sumHeader) {
			sumHeader = header // batch có mặt sau thêm 1 cột cuối; các dòng khác để trống
		}
		sumRows = append(sumRows, rows...)
		name := sheetNameFor(b.Code, used)
		if _, err := f.NewSheet(name); err != nil {
			return nil, "", apperr.Internal("could not add sheet").Wrap(err)
		}
		if err := writeBulkSheet(f, name, header, rows); err != nil {
			return nil, "", err
		}
	}
	if len(sumHeader) == 0 {
		sumHeader = bulkExportLeadHeaders
	}
	if err := writeBulkSheet(f, summary, sumHeader, sumRows); err != nil {
		return nil, "", err
	}
	f.SetActiveSheet(0)

	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, "", apperr.Internal("could not render workbook").Wrap(err)
	}
	name := fmt.Sprintf("batches-%d.xlsx", len(batches))
	if len(batches) == 1 {
		name = "batch-" + strings.ReplaceAll(batches[0].Code, "#", "") + ".xlsx"
	}
	return buf.Bytes(), name, nil
}

func writeBulkSheet(f *excelize.File, sheet string, header []string, rows [][]string) error {
	all := append([][]string{header}, rows...)
	for r, row := range all {
		cell, _ := excelize.CoordinatesToCellName(1, r+1)
		cells := make([]interface{}, len(row))
		for i, v := range row {
			cells[i] = v
		}
		if err := f.SetSheetRow(sheet, cell, &cells); err != nil {
			return apperr.Internal("could not write rows").Wrap(err)
		}
	}
	lastCol, _ := excelize.ColumnNumberToName(len(header))
	widths := map[string]float64{"Mã batch": 12, "Sản phẩm": 28, "SKU": 16, "Số lượng": 9, "Chất liệu": 16}
	for i, h := range header {
		col, _ := excelize.ColumnNumberToName(i + 1)
		w, ok := widths[h]
		if !ok {
			w = 18
			if strings.HasPrefix(h, "Link") || strings.HasPrefix(h, "Mock") {
				w = 40
			}
		}
		_ = f.SetColWidth(sheet, col, col, w)
	}
	if style, err := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Color: "1F2A44"},
		Fill:      excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"E9EDF5"}},
		Alignment: &excelize.Alignment{Vertical: "center"},
	}); err == nil {
		_ = f.SetCellStyle(sheet, "A1", lastCol+"1", style)
	}
	_ = f.SetPanes(sheet, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
	_ = f.AutoFilter(sheet, "A1:"+lastCol+itoa(len(all)), []excelize.AutoFilterOptions{})
	return nil
}
