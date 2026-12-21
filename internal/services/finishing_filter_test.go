package services

import (
	"archive/zip"
	"bytes"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"

	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// Lọc trạng thái hoàn thiện (anh Kiên 22/12): ?finishing=at_cut | transferred ở danh
// sách Đơn hàng (dòng đơn) và Batch sản xuất, lọc bằng SQL ở server.
func TestFinishingFilter_ItemsAndBatches(t *testing.T) {
	db, svc := newFinishingEnv(t)
	repo := repositories.New(db)
	cutWaiting := seedCutItem(t, db, "300001", "BG", models.StatusCut)
	cutMoved := seedCutItem(t, db, "300002", "BG", models.StatusCut)
	printed := seedCutItem(t, db, "300003", "BG", models.StatusPrinted)
	hnWaiting := seedCutItem(t, db, "300004", "HN", models.StatusCut)
	if _, err := svc.Scan(Actor{ID: 1, Role: models.RoleProduction}, cutMoved.InternalCode); err != nil {
		t.Fatalf("scan: %v", err)
	}

	itemIDs := func(mode, site string) []uint {
		t.Helper()
		rows, total, err := repo.OrderItem.List(repositories.ItemFilter{
			Page: repositories.Page{Page: 1, PageSize: 50}, Finishing: mode, Site: site,
		})
		if err != nil {
			t.Fatalf("list items %s: %v", mode, err)
		}
		if int(total) != len(rows) {
			t.Fatalf("total %d != rows %d", total, len(rows))
		}
		var ids []uint
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		return ids
	}
	eq := func(name string, got []uint, want ...uint) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %v want %v", name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: got %v want %v", name, got, want)
			}
		}
	}
	eq("at_cut", itemIDs(repositories.FinishingAtCut, ""), cutWaiting.ID, hnWaiting.ID)
	eq("at_cut HN", itemIDs(repositories.FinishingAtCut, "HN"), hnWaiting.ID)
	eq("transferred", itemIDs(repositories.FinishingTransferred, ""), cutMoved.ID)
	eq("không lọc", itemIDs("", ""), cutWaiting.ID, cutMoved.ID, printed.ID, hnWaiting.ID)

	// QC fail → làm lại (attempt 2): lần chuyển cũ không còn tính, món lại ở khu cắt.
	db.Model(&models.BatchItem{}).Where("order_item_id = ?", cutMoved.ID).Update("scrapped_at", time.Now())
	var old models.BatchItem
	db.Where("order_item_id = ?", cutMoved.ID).First(&old)
	db.Create(&models.BatchItem{BatchID: old.BatchID, OrderItemID: cutMoved.ID, MaterialID: 2, Status: models.StatusCut, Attempt: 2})
	eq("at_cut sau làm lại", itemIDs(repositories.FinishingAtCut, ""), cutWaiting.ID, cutMoved.ID, hnWaiting.ID)
	eq("transferred sau làm lại", itemIDs(repositories.FinishingTransferred, ""))
	if _, err := svc.Scan(Actor{ID: 1, Role: models.RoleProduction}, cutMoved.InternalCode); err != nil {
		t.Fatalf("scan lại: %v", err)
	}
	eq("transferred lần 2", itemIDs(repositories.FinishingTransferred, ""), cutMoved.ID)

	batchCodes := func(mode string) string {
		t.Helper()
		rows, _, err := repo.Batch.List(repositories.BatchFilter{Page: repositories.Page{Page: 1, PageSize: 50}, Finishing: mode})
		if err != nil {
			t.Fatalf("list batches %s: %v", mode, err)
		}
		var codes []string
		for _, b := range rows {
			codes = append(codes, b.Code)
		}
		sort.Strings(codes)
		return strings.Join(codes, ",")
	}
	if got := batchCodes(repositories.FinishingAtCut); got != "B-300001,B-300004" {
		t.Fatalf("batch at_cut = %s", got)
	}
	if got := batchCodes(repositories.FinishingTransferred); got != "B-300002" {
		t.Fatalf("batch transferred = %s", got)
	}
	if got := batchCodes(""); got != "B-300001,B-300002,B-300003,B-300004" {
		t.Fatalf("batch không lọc = %s", got)
	}
	if repositories.NormalizeFinishingFilter("abc") != "" || repositories.NormalizeFinishingFilter("at_cut") != "at_cut" {
		t.Fatal("giá trị lạ phải bỏ qua")
	}
}

// Khối "Chuyển hoàn thiện" ở Tổng quan: đếm còn ở khu cắt, quá 4 tiếng, đã chuyển hôm nay.
func TestFinishingSummary_Counts(t *testing.T) {
	db, svc := newFinishingEnv(t)
	old := seedCutItem(t, db, "310001", "BG", models.StatusCut)
	fresh := seedCutItem(t, db, "310002", "BG", models.StatusCut)
	moved := seedCutItem(t, db, "310003", "HN", models.StatusCut)
	seedCutItem(t, db, "310004", "BG", models.StatusPrinted)
	hist := func(id uint, at time.Time) {
		h := &models.StatusHistory{EntityType: models.EntityOrderItem, EntityID: id, FromStatus: "PRINTED", ToStatus: "CUT"}
		db.Create(h)
		db.Model(h).Update("created_at", at.UTC()) // SQLite so chuỗi: cùng múi với mốc UTC; Postgres so thời điểm thật
	}
	hist(old.ID, time.Now().Add(-5*time.Hour))
	hist(fresh.ID, time.Now().Add(-30*time.Minute))
	if _, err := svc.Scan(Actor{ID: 1, Role: models.RoleProduction}, moved.InternalCode); err != nil {
		t.Fatalf("scan: %v", err)
	}
	c, err := svc.Summary(Actor{ID: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.AtCut != 2 || c.AtCutStale != 1 || c.TransferredToday != 1 {
		t.Fatalf("mọi xưởng: %+v", c)
	}
	// Tài khoản xưởng HN: chỉ thấy hàng HN, tham số site không nới ra được.
	c, err = svc.Summary(Actor{ID: 1, Site: "HN"}, "BG")
	if err != nil {
		t.Fatal(err)
	}
	if c.AtCut != 0 || c.AtCutStale != 0 || c.TransferredToday != 1 {
		t.Fatalf("HN: %+v", c)
	}
	c, _ = svc.Summary(Actor{ID: 1}, "BG")
	if c.AtCut != 2 || c.TransferredToday != 0 {
		t.Fatalf("lọc BG: %+v", c)
	}
}

// Xuất "mỗi batch một file": zip gồm batch-<mã>.xlsx, mỗi file y hệt file xuất một batch.
func TestBatchesDetailZip_OneFilePerBatch(t *testing.T) {
	_, svc, batches := newExcelFixture(t)
	b1, b2 := batches[0], batches[1]
	data, name, err := svc.BatchesDetailZip(Actor{ID: 1}, []uint{b1.ID, b2.ID})
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	if name != "2 batch.zip" {
		t.Fatalf("tên zip = %q", name)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("số file = %d", len(zr.File))
	}
	for i, b := range []*models.Batch{b1, b2} {
		want := "batch-" + strings.ReplaceAll(b.Code, "#", "") + ".xlsx"
		if zr.File[i].Name != want {
			t.Fatalf("file %d = %q, muốn %q", i, zr.File[i].Name, want)
		}
		rc, _ := zr.File[i].Open()
		f, err := excelize.OpenReader(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		single, _, _ := svc.BatchesDetailXLSX(Actor{ID: 1}, []uint{b.ID})
		g, _ := excelize.OpenReader(bytes.NewReader(single))
		if strings.Join(f.GetSheetList(), "|") != strings.Join(g.GetSheetList(), "|") {
			t.Fatalf("sheet khác file một batch: %v vs %v", f.GetSheetList(), g.GetSheetList())
		}
		for _, sh := range g.GetSheetList() {
			a, _ := f.GetRows(sh)
			w, _ := g.GetRows(sh)
			if len(a) != len(w) || strings.Join(a[0], "|") != strings.Join(w[0], "|") {
				t.Fatalf("sheet %s khác", sh)
			}
		}
	}
	// Một batch: trả thẳng xlsx.
	_, one, err := svc.BatchesDetailZip(Actor{ID: 1}, []uint{b1.ID})
	if err != nil || !strings.HasSuffix(one, ".xlsx") {
		t.Fatalf("một batch: %q %v", one, err)
	}
	// Xưởng khác: từ chối như file gộp.
	if _, _, err := svc.BatchesDetailZip(Actor{ID: 1, Site: "HN"}, []uint{b1.ID, b2.ID}); err == nil {
		t.Fatal("batch xưởng khác phải bị từ chối")
	}
}
