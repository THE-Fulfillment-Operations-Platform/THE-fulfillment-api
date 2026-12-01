package services

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// "Bỏ khỏi batch" (anh Kiên 01/12): batch có 2 mã lỗi file, muốn bỏ ra để dàn
// file sản xuất mà không phải xoá cả batch rồi gom lại. Các test dưới khoá lời
// hứa của BatchService.RemoveItems: undo một phần của lệnh gom (không phải huỷ),
// chỉ cho phần chưa sản xuất, không bỏ hết, sản phẩm về đúng hàng chờ NVL.

var removeDesigner = Actor{ID: 1, Email: "designer@t", Role: models.RoleDesigner}

const (
	removeTestPrintURL = "https://files.example.com/print-1.pdf"
	removeTestCutURL   = "https://files.example.com/cut-1.dxf"
)

// removeFixture gom n sản phẩm vào MỘT batch PENDING trên DB đủ bảng cho hàng
// chờ Tạo batch (newQCDB có sellers — DesignReadyItemsForMaterial preload seller).
func removeFixture(t *testing.T, n int) (*gorm.DB, *BatchService, *models.Batch, []uint, map[uint]models.BatchItem) {
	t.Helper()
	db := newQCDB(t)
	svc := newBatchService(db)
	batch, ids, parts := createDeleteFixture(t, db, svc, removeDesigner, n)
	return db, svc, batch, ids, parts
}

func setBothLinks(t *testing.T, svc *BatchService, batchID uint) {
	t.Helper()
	for kind, url := range map[string]string{"PRINT": removeTestPrintURL, "CUT": removeTestCutURL} {
		if _, err := svc.SetBatchLink(removeDesigner, batchID, SetBatchLinkInput{Kind: kind, URL: url}); err != nil {
			t.Fatalf("set %s link: %v", kind, err)
		}
	}
}

func partCount(t *testing.T, db *gorm.DB, batchID uint) int64 {
	t.Helper()
	var n int64
	if err := db.Unscoped().Model(&models.BatchItem{}).Where("batch_id = ?", batchID).Count(&n).Error; err != nil {
		t.Fatalf("count parts: %v", err)
	}
	return n
}

func poolIDs(t *testing.T, repo *repositories.Repositories, materialID uint) []uint {
	t.Helper()
	rows, _, err := repo.OrderItem.DesignReadyItemsForMaterial(materialID, repositories.Page{Page: 1, PageSize: 100}, "", "")
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	out := make([]uint, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func auditCount(t *testing.T, db *gorm.DB, action string) int64 {
	t.Helper()
	var n int64
	db.Model(&models.AuditLog{}).Where("action = ?", action).Count(&n)
	return n
}

// mustRefuse kiểm lệnh bị từ chối đúng mã HTTP, câu báo chứa đủ các mẩu chữ, và
// không để lại dấu vết: số phần, trạng thái sản phẩm, nhật ký đều như trước.
func mustRefuse(t *testing.T, db *gorm.DB, err error, status int, batchID uint, wantParts int64, contains ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("RemoveItems phải từ chối")
	}
	ae, ok := apperr.As(err)
	if !ok || ae.Status != status {
		t.Fatalf("want HTTP %d, got %v", status, err)
	}
	for _, s := range contains {
		if !strings.Contains(ae.Message, s) {
			t.Fatalf("câu báo phải chứa %q, got %q", s, ae.Message)
		}
	}
	if n := partCount(t, db, batchID); n != wantParts {
		t.Fatalf("bị từ chối thì không được xoá phần nào: còn %d, want %d", n, wantParts)
	}
	if n := auditCount(t, db, "BATCH_REMOVE_ITEMS"); n != 0 {
		t.Fatalf("bị từ chối thì không ghi nhật ký BATCH_REMOVE_ITEMS, got %d", n)
	}
}

// TestBatchRemoveItems_OneOfN_BackToPool là ca của anh Kiên: bỏ 1 mã khỏi batch
// 3 mã đã nộp bộ file. Phần bị xoá thật; batch còn 2 mã, STT liền 1..2; sản phẩm
// về PENDING, mất link của batch, hiện lại ở Tạo batch (danh sách + thẻ NVL) và
// gom lại được ngay; không có rework_count, không ghi bỏ, không ghi chú; kết quả
// mang cờ nhắc nộp lại bộ file.
func TestBatchRemoveItems_OneOfN_BackToPool(t *testing.T) {
	db, svc, batch, ids, parts := removeFixture(t, 3)
	repo := repositories.New(db)
	setBothLinks(t, svc, batch.ID)
	if got := poolIDs(t, repo, 1); len(got) != 0 {
		t.Fatalf("trước khi bỏ, hàng chờ phải rỗng, got %v", got)
	}
	gone := parts[ids[1]]

	res, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{gone.ID}})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if res.Removed != 1 || res.Remaining != 2 || res.BatchCode != batch.Code ||
		len(res.ItemCodes) != 1 || res.ItemCodes[0] != "100001_2" || len(res.OrderItemIDs) != 1 || res.OrderItemIDs[0] != ids[1] {
		t.Fatalf("kết quả sai: %+v", res)
	}
	if !res.ProductionFilesStale || res.Warning != batchFilesStaleWarning {
		t.Fatalf("batch đã có bộ file → phải nhắc nộp lại, got stale=%v warning=%q", res.ProductionFilesStale, res.Warning)
	}

	// Phần xoá THẬT (như Delete) — dòng xoá mềm sẽ chặn lần gom sau ở unique index.
	var left int64
	db.Unscoped().Model(&models.BatchItem{}).Where("id = ?", gone.ID).Count(&left)
	if left != 0 {
		t.Fatal("phần bị bỏ phải bị xoá thật, không xoá mềm")
	}
	if n := partCount(t, db, batch.ID); n != 2 {
		t.Fatalf("batch phải còn 2 phần, got %d", n)
	}

	// Batch sống, còn PENDING, link GIỮ NGUYÊN; STT đánh lại liền mạch.
	got, err := svc.Get(batch.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != models.StatusPending || got.ClosedAt != nil || len(got.Links) != 2 {
		t.Fatalf("batch phải còn PENDING, chưa đóng, đủ 2 link; got %s closed=%v links=%d", got.Status, got.ClosedAt, len(got.Links))
	}
	if len(got.Items) != 2 || got.Items[0].Sequence != 1 || got.Items[1].Sequence != 2 {
		t.Fatalf("STT phải liền 1..2 sau khi bỏ, got %+v", got.Items)
	}
	grid := ProductionTemplateGrid(got)
	if len(grid) != 3 || grid[1][8] != "1" || grid[2][8] != "2" {
		t.Fatalf("Excel sản xuất phải còn 2 dòng, STT 1..2; got %v", grid)
	}

	// Sản phẩm bị bỏ: PENDING, mất link của batch, không bị tính là làm lại.
	var item models.OrderItem
	db.First(&item, ids[1])
	if item.InternalStatus != models.StatusPending || item.PrintFileURL != "" || item.CutFileURL != "" || item.ReworkCount != 0 {
		t.Fatalf("sản phẩm bị bỏ sai: status=%s print=%q cut=%q rework=%d", item.InternalStatus, item.PrintFileURL, item.CutFileURL, item.ReworkCount)
	}
	// Hai sản phẩm còn lại vẫn mang link của batch.
	var kept []models.OrderItem
	db.Find(&kept, []uint{ids[0], ids[2]})
	for _, it := range kept {
		if it.PrintFileURL != removeTestPrintURL || it.CutFileURL != removeTestCutURL {
			t.Fatalf("sản phẩm còn trong batch phải giữ link, %d có print=%q cut=%q", it.ID, it.PrintFileURL, it.CutFileURL)
		}
	}
	var notes int64
	db.Model(&models.Note{}).Count(&notes)
	if notes != 0 {
		t.Fatalf("bỏ khỏi batch không mở ghi chú nào, got %d", notes)
	}
	var hist int64
	db.Model(&models.StatusHistory{}).
		Where("entity_type = ? AND entity_id = ? AND to_status = ?", models.EntityBatchItem, gone.ID, "REMOVED").Count(&hist)
	if hist != 1 {
		t.Fatalf("lịch sử phần phải có 1 dòng REMOVED, got %d", hist)
	}

	// Hiện lại ở Tạo batch: danh sách của NVL và thẻ NVL.
	if got := poolIDs(t, repo, 1); len(got) != 1 || got[0] != ids[1] {
		t.Fatalf("hàng chờ Tạo batch phải có đúng sản phẩm vừa bỏ, got %v", got)
	}
	buckets, err := repo.OrderItem.MaterialBuckets()
	if err != nil {
		t.Fatalf("buckets: %v", err)
	}
	if len(buckets) != 1 || buckets[0].MaterialID != 1 || buckets[0].ItemCount != 1 {
		t.Fatalf("thẻ NVL ở Tạo batch = %+v, want 1 thẻ · 1 item", buckets)
	}

	// Gom lại được ngay, phần mới là lần 1 (không đụng unique index).
	again, skipped, err := svc.Create(removeDesigner, CreateBatchInput{MaterialID: 1, OrderItemIDs: []uint{ids[1]}})
	if err != nil || len(skipped) != 0 || len(again) != 1 || len(again[0].Items) != 1 || again[0].Items[0].Attempt != 1 {
		t.Fatalf("gom lại sau khi bỏ: err=%v skipped=%v batches=%d", err, skipped, len(again))
	}
}

// TestBatchRemoveItems_Several: bỏ 3/5 mã một lần — một transaction, một nhật ký,
// cả ba về hàng chờ và về PENDING qua roll-up (kể cả một dòng mang trạng thái
// lệch, như TestBatchDelete_AllPendingAsBefore); batch không có bộ file thì không
// nhắc gì.
func TestBatchRemoveItems_Several(t *testing.T) {
	db, svc, batch, ids, parts := removeFixture(t, 5)
	repo := repositories.New(db)
	pick := []uint{parts[ids[4]].ID, parts[ids[0]].ID, parts[ids[2]].ID}
	if err := db.Model(&models.OrderItem{}).Where("id = ?", ids[2]).Update("internal_status", models.StatusPrinted).Error; err != nil {
		t.Fatalf("stale status: %v", err)
	}

	res, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: append(pick, pick[0])}) // trùng id = bấm đúp
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if res.Removed != 3 || res.Remaining != 2 || res.ProductionFilesStale || res.Warning != "" {
		t.Fatalf("kết quả sai: %+v", res)
	}
	if n := partCount(t, db, batch.ID); n != 2 {
		t.Fatalf("batch phải còn 2 phần, got %d", n)
	}
	want := []uint{ids[0], ids[2], ids[4]}
	if got := poolIDs(t, repo, 1); !sameUintSet(got, want) {
		t.Fatalf("hàng chờ = %v, want %v", got, want)
	}
	for _, id := range want {
		if st := itemStatuses(t, db, want)[id]; st != models.StatusPending {
			t.Fatalf("sản phẩm %d bị bỏ phải về PENDING, got %s", id, st)
		}
	}
	got, _ := svc.Get(batch.ID)
	if len(got.Items) != 2 || got.Items[0].OrderItemID != ids[1] || got.Items[0].Sequence != 1 ||
		got.Items[1].OrderItemID != ids[3] || got.Items[1].Sequence != 2 {
		t.Fatalf("còn lại phải là sản phẩm 2 và 4 với STT 1, 2; got %+v", got.Items)
	}
	if n := auditCount(t, db, "BATCH_REMOVE_ITEMS"); n != 1 {
		t.Fatalf("bỏ nhiều mã một lần = 1 dòng nhật ký, got %d", n)
	}
}

// TestBatchRemoveItems_RefusesProducedParts: phần đã chạm tới (đã in dù header
// còn PENDING, đã huỷ ở QC) hoặc batch đã vào sản xuất → từ chối, chỉ sang trạm
// QC, không đụng gì. Một mã hỏng trong lựa chọn chặn cả lệnh (không bỏ nửa vời).
func TestBatchRemoveItems_RefusesProducedParts(t *testing.T) {
	t.Run("part printed under a PENDING header", func(t *testing.T) {
		db, svc, batch, ids, parts := removeFixture(t, 3)
		produce(t, db, parts[ids[0]], models.StatusPrinted)
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID, parts[ids[1]].ID}})
		mustRefuse(t, db, err, http.StatusUnprocessableEntity, batch.ID, 3, "100001_1", "Đã in", "QC không đạt → Làm lại")
		if st := itemStatuses(t, db, ids); st[ids[1]] != models.StatusPending {
			t.Fatalf("mã hợp lệ đi cùng lệnh bị từ chối cũng không được đụng, got %s", st[ids[1]])
		}
	})
	t.Run("part scrapped at QC", func(t *testing.T) {
		db, svc, batch, ids, parts := removeFixture(t, 3)
		if err := db.Model(&models.BatchItem{}).Where("id = ?", parts[ids[2]].ID).Update("scrapped_at", time.Now()).Error; err != nil {
			t.Fatalf("scrap: %v", err)
		}
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[2]].ID}})
		mustRefuse(t, db, err, http.StatusUnprocessableEntity, batch.ID, 3, "đã huỷ ở QC", "QC không đạt → Làm lại")
	})
	t.Run("batch header past PENDING", func(t *testing.T) {
		db, svc, batch, ids, parts := removeFixture(t, 3)
		advanceBatch(t, db, batch.ID, models.StatusCut)
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID}})
		mustRefuse(t, db, err, http.StatusUnprocessableEntity, batch.ID, 3, "đã vào sản xuất", "Đã cắt", "QC không đạt → Làm lại")
	})
	t.Run("closed batch", func(t *testing.T) {
		db, svc, batch, ids, parts := removeFixture(t, 3)
		db.Model(&models.Batch{}).Where("id = ?", batch.ID).Update("closed_at", time.Now())
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID}})
		mustRefuse(t, db, err, http.StatusUnprocessableEntity, batch.ID, 3, "đã đóng")
	})
	t.Run("part of another batch / cancelled line", func(t *testing.T) {
		db, svc, batch, ids, parts := removeFixture(t, 3)
		// Dòng đơn đã duyệt huỷ không hiện ở bảng chi tiết → không phải thứ người
		// dùng vừa chọn; id lạ (batch khác, đã bị bỏ) cũng vậy.
		setCancellation(t, db, ids[0], models.CancellationApproved)
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID, 999}})
		mustRefuse(t, db, err, http.StatusConflict, batch.ID, 3, "100001_1", "#999", "tải lại")
	})
	t.Run("nothing selected", func(t *testing.T) {
		db, svc, batch, _, _ := removeFixture(t, 2)
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{})
		mustRefuse(t, db, err, http.StatusBadRequest, batch.ID, 2, "Chưa chọn")
	})
}

// TestBatchRemoveItems_RefusesEmptyingTheBatch: bỏ hết = xoá batch → từ chối, chỉ
// sang "Xoá batch". "Hết" là hết sản phẩm ĐANG HIỆN ở bảng: còn lại chỉ phần của
// dòng đơn đã duyệt huỷ (ẩn khỏi bảng) cũng là rỗng — và Xoá batch xử lý được ca đó.
func TestBatchRemoveItems_RefusesEmptyingTheBatch(t *testing.T) {
	t.Run("every live part selected", func(t *testing.T) {
		db, svc, batch, ids, parts := removeFixture(t, 2)
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID, parts[ids[1]].ID}})
		mustRefuse(t, db, err, http.StatusUnprocessableEntity, batch.ID, 2, "rỗng", "Xoá batch")
	})
	t.Run("only an approved-cancelled part would remain", func(t *testing.T) {
		db, svc, batch, ids, parts := removeFixture(t, 2)
		setCancellation(t, db, ids[1], models.CancellationApproved)
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID}})
		mustRefuse(t, db, err, http.StatusUnprocessableEntity, batch.ID, 2, "Xoá batch")
		// Đường được chỉ tới phải đi được.
		if err := svc.Delete(removeDesigner, batch.ID); err != nil {
			t.Fatalf("Xoá batch phải xử lý được ca này: %v", err)
		}
	})
}

// TestBatchRemoveItems_ComboOnlyThisMaterial: sản phẩm combo gỗ + mica nằm ở hai
// batch. Bỏ khỏi batch gỗ chỉ mất phần gỗ; phần mica và batch mica nguyên vẹn;
// sản phẩm hiện lại ở Tạo batch của GỖ, không phải của mica.
func TestBatchRemoveItems_ComboOnlyThisMaterial(t *testing.T) {
	db := newQCDB(t)
	svc := newBatchService(db)
	repo := repositories.New(db)
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("seed %s: %v", what, err)
		}
	}
	wood := &models.Material{Code: "WOOD", Name: "Gỗ"}
	mica := &models.Material{Code: "MICA", Name: "Mica"}
	must(db.Create(wood).Error, "gỗ")
	must(db.Create(mica).Error, "mica")
	sku := &models.SKU{Code: "COMBO-1", Name: "Đèn combo", IsCombo: true}
	must(db.Create(sku).Error, "sku")
	must(db.Create(&models.SKUMaterial{SKUID: sku.ID, MaterialID: wood.ID, QuantityPerUnit: 1}).Error, "sku-gỗ")
	must(db.Create(&models.SKUMaterial{SKUID: sku.ID, MaterialID: mica.ID, QuantityPerUnit: 1}).Error, "sku-mica")
	order := &models.Order{InternalCode: "100077", StoreOrderID: "Etsy-77", SellerID: 1,
		SellerStatus: models.SellerStatusProduction, ReviewStatus: models.ReviewApproved}
	must(db.Create(order).Error, "order")
	var ids []uint
	for i, code := range []string{"100077_1/2", "100077_2/2"} {
		it := &models.OrderItem{OrderID: order.ID, LineNo: i + 1, InternalCode: code, SKUID: &sku.ID, SKUCode: sku.Code,
			Quantity: 1, InternalStatus: models.StatusPending, DesignStatus: models.DesignReady}
		must(db.Create(it).Error, code)
		ids = append(ids, it.ID)
	}
	woodAll, _, err := svc.Create(removeDesigner, CreateBatchInput{MaterialID: wood.ID, OrderItemIDs: ids})
	woodBatch := firstBatch(t, woodAll, err)
	micaAll, _, err := svc.Create(removeDesigner, CreateBatchInput{MaterialID: mica.ID, OrderItemIDs: ids})
	micaBatch := firstBatch(t, micaAll, err)
	var woodPart models.BatchItem
	db.Where("batch_id = ? AND order_item_id = ?", woodBatch.ID, ids[0]).First(&woodPart)

	if _, err := svc.RemoveItems(removeDesigner, woodBatch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{woodPart.ID}}); err != nil {
		t.Fatalf("remove combo wood part: %v", err)
	}

	var partsOfItem []models.BatchItem
	db.Where("order_item_id = ?", ids[0]).Find(&partsOfItem)
	if len(partsOfItem) != 1 || partsOfItem[0].MaterialID != mica.ID || partsOfItem[0].BatchID != micaBatch.ID {
		t.Fatalf("chỉ được mất phần gỗ; phần còn lại = %+v", partsOfItem)
	}
	if n := partCount(t, db, micaBatch.ID); n != 2 {
		t.Fatalf("batch mica không được mất phần nào, got %d", n)
	}
	if b := loadBatch(t, db, micaBatch.ID); b.Status != models.StatusPending {
		t.Fatalf("batch mica không đổi, got %s", b.Status)
	}
	if got := poolIDs(t, repo, wood.ID); len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("Tạo batch của GỖ phải có sản phẩm vừa bỏ, got %v", got)
	}
	if got := poolIDs(t, repo, mica.ID); len(got) != 0 {
		t.Fatalf("Tạo batch của MICA không được có gì (phần mica còn sống), got %v", got)
	}
	buckets, _ := repo.OrderItem.MaterialBuckets()
	if len(buckets) != 1 || buckets[0].MaterialID != wood.ID || buckets[0].ItemCount != 1 {
		t.Fatalf("thẻ NVL = %+v, want một thẻ Gỗ · 1 item", buckets)
	}
	// Gom lại vào gỗ được.
	if _, skipped, err := svc.Create(removeDesigner, CreateBatchInput{MaterialID: wood.ID, OrderItemIDs: []uint{ids[0]}}); err != nil || len(skipped) != 0 {
		t.Fatalf("gom lại phần gỗ: err=%v skipped=%v", err, skipped)
	}
}

// TestBatchRemoveItems_RollsUpTheBatchAndLeavesSiblingSheets: batch phẳng — lớp
// mẹ/con đã bỏ 24/09, "batch anh em" bây giờ là các tấm sinh ra từ cùng một lần
// gom. Bỏ mã ở tấm 1 không đụng tấm 2, 3. Và header được tính lại từ phần còn
// lại trong cùng transaction: header còn PENDING (lệch) mà phần còn lại đều đã in
// thì bỏ phần PENDING cuối cùng đưa header lên "Đã in".
func TestBatchRemoveItems_RollsUpTheBatchAndLeavesSiblingSheets(t *testing.T) {
	db := newQCDB(t)
	svc := newBatchService(db)
	_, ids := seedSplit(t, db, 2, 5) // định mức 2, 5 sản phẩm → 3 tấm
	sheets, _, err := svc.Create(removeDesigner, CreateBatchInput{MaterialID: 1, OrderItemIDs: ids})
	if err != nil || len(sheets) != 3 {
		t.Fatalf("want 3 tấm, got %d (%v)", len(sheets), err)
	}
	var first []models.BatchItem
	db.Where("batch_id = ?", sheets[0].ID).Order("id").Find(&first)
	if len(first) != 2 {
		t.Fatalf("tấm 1 phải có 2 phần, got %d", len(first))
	}
	// Phần thứ hai của tấm 1 đã in, header vẫn PENDING (dữ liệu lệch như prod).
	produce(t, db, first[1], models.StatusPrinted)

	if _, err := svc.RemoveItems(removeDesigner, sheets[0].ID, RemoveBatchItemsInput{BatchItemIDs: []uint{first[0].ID}}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if b := loadBatch(t, db, sheets[0].ID); b.Status != models.StatusPrinted {
		t.Fatalf("header phải được tính lại theo phần còn lại (Đã in), got %s", b.Status)
	}
	var derived int64
	db.Model(&models.StatusHistory{}).Where("entity_type = ? AND entity_id = ? AND to_status = ?",
		models.EntityBatch, sheets[0].ID, models.StatusPrinted).Count(&derived)
	if derived != 1 {
		t.Fatalf("roll-up header phải ghi lịch sử, got %d", derived)
	}
	for _, s := range sheets[1:] {
		b := loadBatch(t, db, s.ID)
		if b.Status != models.StatusPending || partCount(t, db, s.ID) != int64(len(s.Items)) {
			t.Fatalf("tấm %s không được đổi (status %s)", s.Code, b.Status)
		}
	}
}

// TestBatchRemoveItems_Permission: route chặn theo quyền "Thao tác" màn Batch
// (routes/access_test); service kiểm lại để gọi thẳng cũng không lách được. QC /
// sản xuất mặc định không có quyền; tick riêng thì có.
func TestBatchRemoveItems_Permission(t *testing.T) {
	db, svc, batch, ids, parts := removeFixture(t, 3)
	in := RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID}}
	for _, actor := range []Actor{
		{ID: 3, Role: models.RoleProduction},
		{ID: 4, Role: models.RoleQC},
		{ID: 5, Role: models.RoleDesigner, Perms: map[string]bool{models.View(models.FeatBatches): true}}, // bị gỡ tick Thao tác
	} {
		_, err := svc.RemoveItems(actor, batch.ID, in)
		mustRefuse(t, db, err, http.StatusForbidden, batch.ID, 3)
	}
	qcWithTick := Actor{ID: 4, Role: models.RoleQC, Perms: map[string]bool{models.Manage(models.FeatBatches): true}}
	if _, err := svc.RemoveItems(qcWithTick, batch.ID, in); err != nil {
		t.Fatalf("tài khoản được tick Thao tác màn Batch phải bỏ được: %v", err)
	}
	for _, role := range []models.Role{models.RoleOwner, models.RoleAdmin, models.RoleOps} {
		if !(Actor{Role: role}).Can(models.Manage(models.FeatBatches)) {
			t.Fatalf("%s mặc định phải có quyền như Xoá batch", role)
		}
	}
}

// TestBatchRemoveItems_ConcurrentDoubleSubmit: hai lần gửi cùng lúc (bấm đúp, hai
// người cùng màn) chỉ một lần thắng; lần sau nhận 409 "tải lại", không xoá thêm
// gì, chỉ một dòng nhật ký. Cùng kiểu test song song của carrier_ship_test (một
// kết nối — SQLite khoá cả file khi ghi; Postgres xếp hàng ở FOR UPDATE).
func TestBatchRemoveItems_ConcurrentDoubleSubmit(t *testing.T) {
	db, svc, batch, ids, parts := removeFixture(t, 3)
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	in := RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID}}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.RemoveItems(removeDesigner, batch.ID, in)
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
			continue
		}
		if ae, isApp := apperr.As(err); !isApp || ae.Status != http.StatusConflict {
			t.Fatalf("lần tới sau phải nhận 409, got %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("đúng một lần thắng, got %d", ok)
	}
	if n := partCount(t, db, batch.ID); n != 2 {
		t.Fatalf("chỉ một phần bị xoá, còn %d", n)
	}
	if n := auditCount(t, db, "BATCH_REMOVE_ITEMS"); n != 1 {
		t.Fatalf("một dòng nhật ký, got %d", n)
	}
}

// TestBatchRemoveItems_RacesBoardAdvance: bỏ mã chạy đua với "Đã in" ở bảng sản
// xuất. Ai tới trước cũng được, nhưng không bao giờ có chuyện mã đã bỏ vẫn bị in,
// hay mã đã in vẫn bị bỏ.
func TestBatchRemoveItems_RacesBoardAdvance(t *testing.T) {
	db, svc, batch, ids, parts := removeFixture(t, 3)
	setBothLinks(t, svc, batch.ID)
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	target := parts[ids[0]]

	var wg sync.WaitGroup
	var removeErr, printErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, removeErr = svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{target.ID}})
	}()
	go func() {
		defer wg.Done()
		_, printErr = svc.UpdateStatus(Actor{ID: 3, Role: models.RoleProduction}, batch.ID, UpdateStatusInput{Status: string(models.StatusPrinted)})
	}()
	wg.Wait()
	if printErr != nil {
		t.Fatalf("Đã in phải chạy được dù trước hay sau: %v", printErr)
	}
	st := itemStatuses(t, db, ids)
	var stillThere int64
	db.Model(&models.BatchItem{}).Where("id = ?", target.ID).Count(&stillThere)
	if removeErr == nil {
		if stillThere != 0 || st[ids[0]] != models.StatusPending {
			t.Fatalf("bỏ thắng: phần phải mất và sản phẩm PENDING, got part=%d status=%s", stillThere, st[ids[0]])
		}
		if st[ids[1]] != models.StatusPrinted || st[ids[2]] != models.StatusPrinted {
			t.Fatalf("mã còn lại phải được in, got %v", st)
		}
	} else {
		if stillThere != 1 || st[ids[0]] != models.StatusPrinted {
			t.Fatalf("in thắng: phần phải còn và đã in, got part=%d status=%s", stillThere, st[ids[0]])
		}
		if ae, ok := apperr.As(removeErr); !ok || !strings.Contains(ae.Message, "đã vào sản xuất") {
			t.Fatalf("bỏ tới sau phải được báo batch đã vào sản xuất, got %v", removeErr)
		}
	}
}

// TestBatchRemoveItems_Audit: một dòng BATCH_REMOVE_ITEMS ghi ai làm, batch nào,
// mã nào, link đang có — đủ để tháng sau tra "ai bỏ mã X khỏi batch Y".
func TestBatchRemoveItems_Audit(t *testing.T) {
	db, svc, batch, ids, parts := removeFixture(t, 4)
	setBothLinks(t, svc, batch.ID)
	if _, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[1]].ID, parts[ids[3]].ID}}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	var log models.AuditLog
	if err := db.Where("action = ?", "BATCH_REMOVE_ITEMS").First(&log).Error; err != nil {
		t.Fatalf("thiếu nhật ký: %v", err)
	}
	if log.ActorID == nil || *log.ActorID != removeDesigner.ID || log.ActorEmail != removeDesigner.Email ||
		log.EntityType != "batch" || log.EntityID == nil || *log.EntityID != batch.ID {
		t.Fatalf("nhật ký phải ghi người làm + batch: %+v", log)
	}
	for _, s := range []string{batch.Code, "100001_2", "100001_4", "Bỏ 2 sản phẩm"} {
		if !strings.Contains(log.Summary, s) {
			t.Fatalf("tóm tắt phải chứa %q, got %q", s, log.Summary)
		}
	}
	var meta struct {
		BatchCode       string   `json:"batch_code"`
		ItemCodes       []string `json:"item_codes"`
		ReleasedItemIDs []uint   `json:"released_item_ids"`
		Remaining       int      `json:"remaining"`
		Stale           bool     `json:"production_files_stale"`
		Links           []struct {
			Kind string `json:"kind"`
			URL  string `json:"url"`
		} `json:"links"`
		Parts []struct {
			BatchItemID uint   `json:"batch_item_id"`
			Status      string `json:"status"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(log.Metadata, &meta); err != nil {
		t.Fatalf("metadata: %v", err)
	}
	if meta.BatchCode != batch.Code || len(meta.ItemCodes) != 2 || len(meta.ReleasedItemIDs) != 2 ||
		meta.Remaining != 2 || !meta.Stale || len(meta.Links) != 2 || len(meta.Parts) != 2 {
		t.Fatalf("metadata thiếu: %+v", meta)
	}
	for _, p := range meta.Parts {
		if p.Status != string(models.StatusPending) || (p.BatchItemID != parts[ids[1]].ID && p.BatchItemID != parts[ids[3]].ID) {
			t.Fatalf("phần trong nhật ký sai: %+v", p)
		}
	}
}
