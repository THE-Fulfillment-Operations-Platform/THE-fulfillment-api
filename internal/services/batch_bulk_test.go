package services

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"

	"the-fulfillment/backend/internal/models"
)

// Gắn link theo lô (anh Kiên 18/12): file có cả dòng đúng lẫn dòng sai → xem trước
// báo đúng từng loại lỗi, vẫn xác nhận được, và chỉ dòng hợp lệ được ghi.
func TestBatchLinkImport_PartialCommitSkipsErrorRows(t *testing.T) {
	db, svc, batches := newExcelFixture(t)
	b1, b2 := batches[0], batches[1]
	// b2 đã có link → dòng của nó phải hiện link cũ → mới.
	if _, err := svc.SetBatchLinkPair(Actor{ID: 1}, b2.ID, SetBatchLinkPairInput{PrintURL: "https://old/p", CutURL: "https://old/c"}); err != nil {
		t.Fatalf("seed link: %v", err)
	}
	csv := "Mã batch,Link\n" +
		b1.Code + ",https://drive/new1\n" +
		"#999999,https://drive/x\n" + // không tồn tại
		b2.Code + ",ftp://drive/bad\n" + // link sai
		b2.Code + ",https://drive/new2\n" // trùng mã trong file
	rows, err := ParseBatchLinkImportCSV(strings.NewReader(csv))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, err := svc.PreviewBatchLinkImport(Actor{ID: 1, Role: models.RoleDesigner}, rows)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	want := []string{"", BatchLinkIssueNotFound, BatchLinkIssueDuplicate, BatchLinkIssueDuplicate}
	for i, w := range want {
		if p.Rows[i].Code != w {
			t.Errorf("row %d code = %q want %q (%+v)", i+1, p.Rows[i].Code, w, p.Rows[i])
		}
	}
	if !p.CanCommit || p.Summary.Errors != 3 || p.Summary.Assign != 1 {
		t.Fatalf("summary = %+v can_commit=%v", p.Summary, p.CanCommit)
	}

	// Link sai (không trùng mã) → INVALID_URL; batch đã có link → REPLACE kèm link cũ.
	rows2, _ := ParseBatchLinkImportCSV(strings.NewReader("Mã batch,Link\n" + b1.Code + ",ftp://bad\n" + b2.Code + ",https://drive/new2\n"))
	p2, err := svc.PreviewBatchLinkImport(Actor{ID: 1, Role: models.RoleDesigner}, rows2)
	if err != nil {
		t.Fatalf("preview 2: %v", err)
	}
	if p2.Rows[0].Code != BatchLinkIssueInvalidURL {
		t.Errorf("bad scheme row = %+v", p2.Rows[0])
	}
	if p2.Rows[1].Action != BatchLinkActionReplace || p2.Rows[1].CurrentPrintURL != "https://old/p" || p2.Rows[1].NewPrintURL != "https://drive/new2" {
		t.Errorf("replace row = %+v", p2.Rows[1])
	}

	// Xác nhận: chỉ gửi dòng hợp lệ (như web làm) → chỉ b1 được ghi.
	var commit []BatchLinkImportCommitRow
	for _, r := range p.Rows {
		if r.Severity == BatchLinkRowError {
			continue
		}
		commit = append(commit, BatchLinkImportCommitRow{BatchID: r.BatchID, BatchCode: r.BatchCode,
			PrintURL: r.NewPrintURL, CutURL: r.NewCutURL, ExpectedPrintURL: r.CurrentPrintURL, ExpectedCutURL: r.CurrentCutURL})
	}
	res, err := svc.CommitBatchLinkImport(Actor{ID: 1, Role: models.RoleDesigner}, BatchLinkImportCommitInput{Rows: commit})
	if err != nil || res.Updated != 1 {
		t.Fatalf("commit: %v %+v", err, res)
	}
	var l models.BatchLink
	db.Where("batch_id = ? AND kind = ?", b2.ID, models.BatchLinkPrint).First(&l)
	if l.URL != "https://old/p" {
		t.Errorf("b2 must keep its old link, got %q", l.URL)
	}
	var l1 models.BatchLink
	db.Where("batch_id = ? AND kind = ?", b1.ID, models.BatchLinkCut).First(&l1)
	if l1.URL != "https://drive/new1" {
		t.Errorf("b1 cut link = %q", l1.URL)
	}
}

// Batch của nơi sản xuất khác: tài khoản bị giới hạn nơi thấy như không có.
func TestBatchLinkImport_OtherSiteIsNotFound(t *testing.T) {
	_, svc, batches := newExcelFixture(t)
	rows, _ := ParseBatchLinkImportCSV(strings.NewReader("Mã batch,Link\n" + batches[0].Code + ",https://d/1\n"))
	p, err := svc.PreviewBatchLinkImport(Actor{ID: 1, Role: models.RoleDesigner, Site: "HN"}, rows)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if p.Rows[0].Code != BatchLinkIssueNotFound || p.CanCommit {
		t.Fatalf("other-site row = %+v", p.Rows[0])
	}
}

func TestBatchLinkSample_HasTwoColumnsThatParse(t *testing.T) {
	_, svc, _ := newExcelFixture(t)
	data, _, err := svc.BatchLinkSampleXLSX()
	if err != nil {
		t.Fatal(err)
	}
	f, _ := excelize.OpenReader(bytes.NewReader(data))
	rec, _ := f.GetRows(f.GetSheetList()[0])
	if len(rec) != 1 || strings.Join(rec[0], "|") != "Mã batch|Link" {
		t.Fatalf("sample = %v", rec)
	}
	// Điền một dòng rồi đọc lại → đi đúng luồng file ngắn (theo mã batch).
	_ = f.SetSheetRow(f.GetSheetList()[0], "A2", &[]interface{}{"#1", "https://d/1"})
	buf, _ := f.WriteToBuffer()
	rows, err := ParseBatchLinkImportXLSX(bytes.NewReader(buf.Bytes()))
	if err != nil || len(rows) != 1 || !rows[0].ByCode || rows[0].PrintURL != "https://d/1" || rows[0].CutURL != "https://d/1" {
		t.Fatalf("parse filled sample: %v %+v", err, rows)
	}
}

// Xoá nhiều batch: chặn batch đã có file / đã vào sản xuất / nơi khác; xoá được
// thì xoá trong một transaction như xoá một batch (sản phẩm về hàng chờ).
func TestBulkDelete_BlocksAndDeletes(t *testing.T) {
	db, svc, batches := newExcelFixture(t)
	b1, b2 := batches[0], batches[1]
	actor := Actor{ID: 1, Role: models.RoleDesigner}

	// Thêm batch thứ 3 đã in.
	mat := &models.Material{Code: "PR", Name: "Printed"}
	db.Create(mat)
	printed := &models.Batch{Code: "#P-1", MaterialID: mat.ID, Status: models.StatusPrinted}
	db.Create(printed)
	// b2 có link in.
	if _, err := svc.SetBatchLink(actor, b2.ID, SetBatchLinkInput{Kind: "PRINT", URL: "https://f/p"}); err != nil {
		t.Fatal(err)
	}

	p, err := svc.PreviewBulkDelete(actor, []uint{b1.ID, b2.ID, printed.ID, 999999})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(p.Deletable) != 1 || p.Deletable[0].BatchID != b1.ID || len(p.Blocked) != 3 {
		t.Fatalf("preview = %+v", p)
	}
	reasons := map[uint]string{}
	for _, b := range p.Blocked {
		reasons[b.BatchID] = b.Reason
	}
	if !strings.Contains(reasons[b2.ID], "file sản xuất") || !strings.Contains(reasons[printed.ID], "Đã in") || !strings.Contains(reasons[999999], "Không tìm thấy") {
		t.Fatalf("reasons = %v", reasons)
	}

	// Nơi khác: tài khoản HN không thấy batch BG.
	pHN, _ := svc.PreviewBulkDelete(Actor{ID: 1, Role: models.RoleDesigner, Site: "HN"}, []uint{b1.ID})
	if len(pHN.Deletable) != 0 || len(pHN.Blocked) != 1 {
		t.Fatalf("HN preview = %+v", pHN)
	}

	// Gửi kèm một batch bị chặn → không xoá batch nào.
	if _, err := svc.BulkDelete(actor, BulkDeleteBatchesInput{BatchIDs: []uint{b1.ID, b2.ID}}); err == nil {
		t.Fatal("mixed request must be refused")
	}
	var n int64
	db.Model(&models.Batch{}).Where("id = ?", b1.ID).Count(&n)
	if n != 1 {
		t.Fatal("b1 must survive a refused bulk delete")
	}

	res, err := svc.BulkDelete(actor, BulkDeleteBatchesInput{BatchIDs: []uint{b1.ID}})
	if err != nil || res.Deleted != 1 || res.DeletedCodes[0] != b1.Code {
		t.Fatalf("delete: %v %+v", err, res)
	}
	db.Model(&models.Batch{}).Where("id = ?", b1.ID).Count(&n)
	if n != 0 {
		t.Fatal("b1 must be soft-deleted")
	}
	var parts int64
	db.Model(&models.BatchItem{}).Where("batch_id = ?", b1.ID).Count(&parts)
	if parts != 0 {
		t.Fatalf("b1 parts must be released, got %d", parts)
	}
}

// Xuất nhiều batch: sheet Tổng hợp + mỗi batch một sheet tên = mã batch.
func TestBatchesDetailXLSX_OneSheetPerBatchPlusSummary(t *testing.T) {
	_, svc, batches := newExcelFixture(t)
	b1, b2 := batches[0], batches[1]
	data, _, err := svc.BatchesDetailXLSX(Actor{ID: 1}, []uint{b1.ID, b2.ID})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	sheets := f.GetSheetList()
	if len(sheets) != 3 || sheets[0] != "Tổng hợp" || sheets[1] != b1.Code || sheets[2] != b2.Code {
		t.Fatalf("sheets = %v", sheets)
	}
	sum, _ := f.GetRows("Tổng hợp")
	if strings.Join(sum[0][:5], "|") != "Mã batch|Sản phẩm|SKU|Số lượng|Chất liệu" {
		t.Fatalf("header = %v", sum[0])
	}
	if len(sum) != 1+3 { // 2 sản phẩm b1 + 1 sản phẩm b2
		t.Fatalf("summary rows = %d", len(sum))
	}
	if sum[1][0] != b1.Code || sum[3][0] != b2.Code || sum[1][2] == "" {
		t.Fatalf("summary data = %v", sum)
	}
	one, _ := f.GetRows(b1.Code)
	if len(one) != 3 {
		t.Fatalf("b1 sheet rows = %d", len(one))
	}
	// Cột của file một batch vẫn còn (vd Mã nội bộ, Link in).
	if !strings.Contains(strings.Join(one[0], "|"), "Mã nội bộ") || !strings.Contains(strings.Join(one[0], "|"), "Link in") {
		t.Fatalf("b1 header = %v", one[0])
	}

	if _, _, err := svc.BatchesDetailXLSX(Actor{ID: 1, Site: "HN"}, []uint{b1.ID}); err == nil {
		t.Fatal("other-site batch must be refused")
	}
}

func TestSheetNameFor_ValidAndUnique(t *testing.T) {
	used := map[string]bool{}
	a := sheetNameFor("#101/2", used)
	b := sheetNameFor("#101/2", used)
	if a != "#101-2" || b != "#101-2 (2)" {
		t.Fatalf("%q %q", a, b)
	}
	long := sheetNameFor(strings.Repeat("x", 40), used)
	if len([]rune(long)) != 31 {
		t.Fatalf("len %d", len([]rune(long)))
	}
}
