package services

import (
	"reflect"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"

	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// "Xuất Excel" of the Đơn hàng / Sản phẩm screen: headers in the order the factory
// asked for, a real date cell for Xuất kho (giờ VN), code columns as text.
func TestItemsExport_HeadersAndHandedOverDateCell(t *testing.T) {
	fx := newJourneyFixture(t)
	if err := fx.db.AutoMigrate(&models.SKU{}, &models.SKUMaterial{}, &models.BatchLink{}, &models.BatchItem{}, &models.Batch{}, &models.Material{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 14:05 in Hanoi = 07:05 UTC.
	handed := time.Date(2026, 11, 20, 7, 5, 0, 0, time.UTC)
	fx.seed(t, journeySeed{code: "102583", store: "ST-1", tracking: "9400111899223197428490",
		handedAt: &handed, qty: []int{2}})
	fx.seed(t, journeySeed{code: "102584", store: "ST-2", status: models.SellerStatusProduction, qty: []int{1}})

	data, filename, err := fx.svc.ItemsExportXLSX(repositories.ItemFilter{})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if filename == "" || len(filename) < 5 || filename[len(filename)-5:] != ".xlsx" {
		t.Fatalf("filename = %q", filename)
	}
	f, sheet, rows := readJourneyExport(t, data)
	if len(rows) != 3 {
		t.Fatalf("want header + 2 rows, got %d", len(rows))
	}
	want := []string{"Mã sản phẩm", "Mã đơn shop", "Seller", "SKU", "Sản phẩm", "Số lượng", "NVL",
		"Batch", "Ngày tạo (giờ VN)", "Trạng thái", "Khâu cuối", "Giờ khâu cuối (giờ VN)", "File SX", "Mã vận đơn",
		"Xuất kho (giờ VN)"}
	if !reflect.DeepEqual(rows[0][:len(want)], want) {
		t.Fatalf("headers = %v\nwant     %v", rows[0], want)
	}
	h := rows[0]
	handedCol, _ := excelize.ColumnNumberToName(colIndex(t, h, "Xuất kho (giờ VN)") + 1)

	// Find the rows by item code (order is "newest first").
	byCode := map[string]int{}
	for i, r := range rows[1:] {
		byCode[r[0]] = i + 2
	}
	r1, ok := byCode["102583_1"]
	if !ok {
		t.Fatalf("item 102583_1 missing: %v", rows)
	}
	got, err := f.GetCellValue(sheet, handedCol+itoa(r1))
	if err != nil || got != "20/11/2026 14:05" {
		t.Fatalf("Xuất kho = %q (%v), want 20/11/2026 14:05 (giờ VN)", got, err)
	}
	if raw, _ := f.GetCellValue(sheet, handedCol+itoa(r1), excelize.Options{RawCellValue: true}); raw == "" || raw == got {
		t.Fatalf("Xuất kho must be a numeric Excel date serial, raw = %q", raw)
	}
	// Not handed over: the cell is empty.
	r2 := byCode["102584_1"]
	if v, _ := f.GetCellValue(sheet, handedCol+itoa(r2)); v != "" {
		t.Fatalf("Xuất kho of an order still in the workshop = %q, want empty", v)
	}
	// Khâu cuối: the handed-over order reads "Xuất kho" at its handed_over_at (no
	// history row in this fixture); the order still in the workshop, approved and
	// not batched, reads "Đã duyệt" with a blank time (no history to tell).
	stepCol := colIndex(t, h, "Khâu cuối")
	stepAtCol, _ := excelize.ColumnNumberToName(colIndex(t, h, "Giờ khâu cuối (giờ VN)") + 1)
	if rows[r1-1][stepCol] != "Xuất kho" {
		t.Fatalf("Khâu cuối = %q, want Xuất kho", rows[r1-1][stepCol])
	}
	if v, _ := f.GetCellValue(sheet, stepAtCol+itoa(r1)); v != "20/11/2026 14:05" {
		t.Fatalf("Giờ khâu cuối = %q, want 20/11/2026 14:05", v)
	}
	if rows[r2-1][stepCol] != "Đã duyệt" {
		t.Fatalf("Khâu cuối (in workshop) = %q, want Đã duyệt", rows[r2-1][stepCol])
	}
	if v, _ := f.GetCellValue(sheet, stepAtCol+itoa(r2)); v != "" {
		t.Fatalf("Giờ khâu cuối without history = %q, want empty", v)
	}
	// Long tracking number survives as text.
	tc := colIndex(t, h, "Mã vận đơn")
	if rows[r1-1][tc] != "9400111899223197428490" {
		t.Fatalf("tracking = %q", rows[r1-1][tc])
	}
}

func TestItemsExport_EmptyAndCap(t *testing.T) {
	fx := newJourneyFixture(t)
	if _, _, err := fx.svc.ItemsExportXLSX(repositories.ItemFilter{}); err == nil {
		t.Fatalf("empty result must be a friendly error, not an empty file")
	}
}

// itemLastStep: the furthest stepper stage the product finished, at the FIRST
// time it got there (anh Kiên 30/11).
func TestItemLastStep(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 11, 30, h, m, 0, 0, time.UTC) }
	hist := func(to string, ts time.Time) models.StatusHistory {
		return models.StatusHistory{Base: models.Base{CreatedAt: ts}, ToStatus: to}
	}
	approved := &models.Order{Base: models.Base{CreatedAt: at(1, 0)}, ReviewStatus: models.ReviewApproved,
		SellerStatus: models.SellerStatusProduction}
	orderHist := []models.StatusHistory{hist(string(models.ReviewApproved), at(1, 5))}
	prod := []models.StatusHistory{
		hist(string(models.StatusPrinted), at(2, 0)),
		hist(string(models.StatusCut), at(3, 0)),
		hist(string(models.StatusQCPassed), at(4, 0)),
		hist(string(models.StatusCut), at(4, 30)), // QC fail → back to cut
		hist(string(models.StatusQCPassed), at(5, 0)),
	}
	handedAt := at(9, 0)
	cases := []struct {
		name      string
		it        models.OrderItem
		oh, ih    []models.StatusHistory
		wantLabel string
		wantAt    *time.Time
	}{
		{"qc uses the first QC", models.OrderItem{Order: approved, InternalStatus: models.StatusQCPassed}, orderHist, prod, "Đã QC", ptrTime(at(4, 0))},
		{"sent back to cut", models.OrderItem{Order: approved, InternalStatus: models.StatusCut}, orderHist, prod[:4], "Đã cắt", ptrTime(at(3, 0))},
		{"printed", models.OrderItem{Order: approved, InternalStatus: models.StatusPrinted}, orderHist, prod[:1], "Đã in", ptrTime(at(2, 0))},
		{"cut without history", models.OrderItem{Order: approved, InternalStatus: models.StatusCut}, orderHist, nil, "Đã cắt", nil},
		{"batched", models.OrderItem{Order: approved, InternalStatus: models.StatusPending, BatchItems: []models.BatchItem{
			{Base: models.Base{CreatedAt: at(1, 40)}}, {Base: models.Base{CreatedAt: at(1, 30)}}}}, orderHist, nil, "Batch", ptrTime(at(1, 30))},
		{"approved only", models.OrderItem{Order: approved, InternalStatus: models.StatusPending}, orderHist, nil, "Đã duyệt", ptrTime(at(1, 5))},
		{"pending review", models.OrderItem{Order: &models.Order{Base: models.Base{CreatedAt: at(0, 30)}, ReviewStatus: models.ReviewPending}}, nil, nil, "Nhập đơn", ptrTime(at(0, 30))},
		{"handed off from history", models.OrderItem{Order: &models.Order{ReviewStatus: models.ReviewApproved, SellerStatus: models.SellerStatusShipped, HandedOverAt: &handedAt},
			InternalStatus: models.StatusQCPassed}, []models.StatusHistory{hist(string(models.SellerStatusHandedOff), at(8, 0))}, prod, "Xuất kho", ptrTime(at(8, 0))},
		{"handed off without history", models.OrderItem{Order: &models.Order{ReviewStatus: models.ReviewApproved, SellerStatus: models.SellerStatusHandedOff, HandedOverAt: &handedAt}}, nil, nil, "Xuất kho", &handedAt},
	}
	for _, c := range cases {
		label, got := itemLastStep(&c.it, c.oh, c.ih)
		if label != c.wantLabel {
			t.Errorf("%s: label = %q, want %q", c.name, label, c.wantLabel)
		}
		if (got == nil) != (c.wantAt == nil) || (got != nil && !got.Equal(*c.wantAt)) {
			t.Errorf("%s: at = %v, want %v", c.name, got, c.wantAt)
		}
	}
}

// ?label=yes|no (anh Kiên 30/11): đơn đã / chưa up label ngoài. Link toàn dấu
// cách tính là chưa up.
func TestItemsFilter_ExternalLabel(t *testing.T) {
	fx := newJourneyFixture(t)
	if err := fx.db.AutoMigrate(&models.SKU{}, &models.SKUMaterial{}, &models.BatchLink{}, &models.BatchItem{}, &models.Batch{}, &models.Material{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	withLabel := fx.seed(t, journeySeed{code: "200001", store: "L-1", status: models.SellerStatusProduction, qty: []int{1, 1}})
	blank := fx.seed(t, journeySeed{code: "200002", store: "L-2", status: models.SellerStatusProduction, qty: []int{1}})
	fx.seed(t, journeySeed{code: "200003", store: "L-3", status: models.SellerStatusProduction, qty: []int{1}})
	if err := fx.db.Model(withLabel).Update("external_label_url", "https://example.com/l.pdf").Error; err != nil {
		t.Fatal(err)
	}
	if err := fx.db.Model(blank).Update("external_label_url", "   ").Error; err != nil {
		t.Fatal(err)
	}
	codes := func(label string) map[string]bool {
		t.Helper()
		data, _, err := fx.svc.ItemsExportXLSX(repositories.ItemFilter{ExternalLabel: label})
		if err != nil {
			t.Fatalf("export label=%q: %v", label, err)
		}
		_, _, rows := readJourneyExport(t, data)
		out := map[string]bool{}
		for _, r := range rows[1:] {
			out[r[0]] = true
		}
		return out
	}
	if got := codes("yes"); len(got) != 2 || !got["200001_1"] || !got["200001_2"] {
		t.Fatalf("label=yes = %v, want both lines of 200001", got)
	}
	if got := codes("no"); len(got) != 2 || !got["200002_1"] || !got["200003_1"] {
		t.Fatalf("label=no = %v, want 200002_1 + 200003_1", got)
	}
	if got := codes(""); len(got) != 4 {
		t.Fatalf("no filter = %v, want all 4 lines", got)
	}
}
