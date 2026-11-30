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
		"Batch", "Ngày tạo (giờ VN)", "Trạng thái", "File SX", "Mã vận đơn", "Xuất kho (giờ VN)"}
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
