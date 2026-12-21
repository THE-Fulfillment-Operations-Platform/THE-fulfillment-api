package services

import (
	"errors"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

func newFinishingEnv(t *testing.T) (*gorm.DB, *FinishingService) {
	t.Helper()
	db := newQCDB(t)
	if err := db.AutoMigrate(&models.FinishingTransfer{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := repositories.New(db)
	return db, &FinishingService{repo: repo, audit: &AuditService{repo: repo}}
}

// seedCutItem: đơn code, 1 sản phẩm code_1 ở trạng thái st, một phần trong batch
// ở xưởng site cùng trạng thái.
func seedCutItem(t *testing.T, db *gorm.DB, code, site string, st models.InternalStatus) *models.OrderItem {
	t.Helper()
	o := seedQCResultOrder(t, db, code, st)
	var it models.OrderItem
	db.Where("order_id = ?", o.ID).First(&it)
	b := &models.Batch{Code: "B-" + code, MaterialID: 1, Status: st, ProductionSite: site}
	if err := db.Create(b).Error; err != nil {
		t.Fatalf("seed batch: %v", err)
	}
	if err := db.Create(&models.BatchItem{BatchID: b.ID, OrderItemID: it.ID, MaterialID: 1, Status: st, Attempt: 1}).Error; err != nil {
		t.Fatalf("seed part: %v", err)
	}
	return &it
}

func wantCode(t *testing.T, name string, err error, status int, code string) *apperr.Error {
	t.Helper()
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Status != status || (code != "" && ae.Code != code) {
		t.Fatalf("%s: want %d %s, got %v", name, status, code, err)
	}
	return ae
}

func TestFinishing_ScanRecordsOnceAndReportsDuplicate(t *testing.T) {
	db, svc := newFinishingEnv(t)
	u := &models.User{Email: "cat@t", PasswordHash: "x", FullName: "Thợ Cắt", Role: models.RoleProduction, IsActive: true}
	db.Create(u)
	it := seedCutItem(t, db, "200001", "BG", models.StatusCut)
	actor := Actor{ID: u.ID, Role: models.RoleProduction}

	// Gõ tay cả hậu tố tem "-1/2" vẫn ra đúng sản phẩm.
	res, err := svc.Scan(actor, " "+it.InternalCode+"-1/2 ")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.ItemID != it.ID || res.OrderCode != "200001" || res.TransferredBy != "Thợ Cắt" || res.ProductionSite != "BG" {
		t.Fatalf("kết quả quét sai: %+v", res)
	}
	var n int64
	db.Model(&models.FinishingTransfer{}).Count(&n)
	if n != 1 {
		t.Fatalf("phải ghi đúng 1 dòng, có %d", n)
	}
	var audit int64
	db.Model(&models.AuditLog{}).Where("action = ?", "FINISHING_TRANSFER").Count(&audit)
	if audit != 1 {
		t.Fatalf("phải có 1 dòng nhật ký, có %d", audit)
	}
	// Quét lại: báo đã chuyển lúc nào, ai chuyển; không ghi thêm.
	_, err = svc.Scan(actor, it.InternalCode)
	ae := wantCode(t, "quét trùng", err, 409, FinishingAlreadyCode)
	if !strings.Contains(ae.Message, "đã chuyển sang hoàn thiện lúc") || !strings.Contains(ae.Message, "Thợ Cắt") {
		t.Fatalf("câu báo trùng thiếu giờ / người: %q", ae.Message)
	}
	db.Model(&models.FinishingTransfer{}).Count(&n)
	if n != 1 {
		t.Fatalf("quét trùng không được ghi thêm, có %d", n)
	}
	// Trạng thái sản xuất không đổi.
	var after models.OrderItem
	db.First(&after, it.ID)
	if after.InternalStatus != models.StatusCut {
		t.Fatalf("không được đổi trạng thái sản xuất: %s", after.InternalStatus)
	}
}

func TestFinishing_RejectsNotCutPastQCCancelledUnknown(t *testing.T) {
	db, svc := newFinishingEnv(t)
	a := Actor{ID: 1, Role: models.RoleOwner}
	printed := seedCutItem(t, db, "200002", "BG", models.StatusPrinted)
	_, err := svc.Scan(a, printed.InternalCode)
	ae := wantCode(t, "chưa cắt", err, 409, FinishingNotCutCode)
	if !strings.Contains(ae.Message, "chưa cắt xong") || !strings.Contains(ae.Message, "B-200002") {
		t.Fatalf("câu báo chưa cắt phải nêu batch thiếu: %q", ae.Message)
	}
	passed := seedCutItem(t, db, "200003", "BG", models.StatusQCPassed)
	_, err = svc.Scan(a, passed.InternalCode)
	wantCode(t, "đã QC", err, 409, FinishingPastQCCode)

	cancelled := seedCutItem(t, db, "200004", "BG", models.StatusCut)
	db.Model(&models.OrderItem{}).Where("id = ?", cancelled.ID).Update("cancellation_status", models.CancellationApproved)
	_, err = svc.Scan(a, cancelled.InternalCode)
	wantCode(t, "đã huỷ", err, 409, FinishingCancelled)

	// Sản phẩm CUT nhưng chưa có phần nào trong batch (dữ liệu lệch) → chưa cắt.
	o := seedQCResultOrder(t, db, "200005", models.StatusCut)
	var loose models.OrderItem
	db.Where("order_id = ?", o.ID).First(&loose)
	_, err = svc.Scan(a, loose.InternalCode)
	wantCode(t, "không batch", err, 409, FinishingNotCutCode)

	_, err = svc.Scan(a, "khong-co-ma-nay")
	wantCode(t, "mã lạ", err, 404, "")
	_, err = svc.Scan(a, "   ")
	wantCode(t, "mã rỗng", err, 400, "")
}

func TestFinishing_SiteScope(t *testing.T) {
	db, svc := newFinishingEnv(t)
	bg := seedCutItem(t, db, "200010", "BG", models.StatusCut)
	hnActor := Actor{ID: 1, Role: models.RoleProduction, Site: "HN"}
	_, err := svc.Scan(hnActor, bg.InternalCode)
	ae := wantCode(t, "sai xưởng", err, 404, "")
	if !strings.Contains(ae.Message, "không thuộc xưởng HN") {
		t.Fatalf("câu báo sai xưởng chưa rõ: %q", ae.Message)
	}
	// Sản phẩm tách 2 xưởng: tài khoản BG bị 403 kèm lý do.
	split := seedCutItem(t, db, "200011", "BG", models.StatusCut)
	b2 := &models.Batch{Code: "B-200011-HN", MaterialID: 2, Status: models.StatusCut, ProductionSite: "HN"}
	db.Create(b2)
	db.Create(&models.BatchItem{BatchID: b2.ID, OrderItemID: split.ID, MaterialID: 2, Status: models.StatusCut, Attempt: 1})
	_, err = svc.Scan(Actor{ID: 1, Role: models.RoleProduction, Site: "BG"}, split.InternalCode)
	wantCode(t, "tách xưởng", err, 403, SplitSiteCode)

	// Bảng của tài khoản HN không thấy hàng BG.
	board, err := svc.Board(hnActor, "BG")
	if err != nil {
		t.Fatalf("board: %v", err)
	}
	for _, r := range board.WaitingAtCut {
		if r.ItemID == bg.ID {
			t.Fatalf("tài khoản HN thấy hàng BG: %+v", r)
		}
	}
}

func TestFinishing_ReworkMustBeTransferredAgain(t *testing.T) {
	db, svc := newFinishingEnv(t)
	a := Actor{ID: 1, Role: models.RoleOwner}
	it := seedCutItem(t, db, "200020", "BG", models.StatusCut)
	if _, err := svc.Scan(a, it.InternalCode); err != nil {
		t.Fatalf("scan lần 1: %v", err)
	}
	// QC fail → phần cũ huỷ, làm lại (attempt 2) và cắt xong.
	now := time.Now()
	db.Model(&models.BatchItem{}).Where("order_item_id = ?", it.ID).Update("scrapped_at", &now)
	b := &models.Batch{Code: "B-200020-R", MaterialID: 1, Status: models.StatusCut, ProductionSite: "BG"}
	db.Create(b)
	db.Create(&models.BatchItem{BatchID: b.ID, OrderItemID: it.ID, MaterialID: 1, Status: models.StatusCut, Attempt: 2})

	board, _ := svc.Board(a, "")
	found := false
	for _, r := range board.WaitingAtCut {
		found = found || r.ItemID == it.ID
	}
	if !found {
		t.Fatalf("hàng làm lại đã cắt phải về lại danh sách còn ở khu cắt")
	}
	if _, err := svc.Scan(a, it.InternalCode); err != nil {
		t.Fatalf("hàng làm lại phải chuyển lại được: %v", err)
	}
	var n int64
	db.Model(&models.FinishingTransfer{}).Where("order_item_id = ?", it.ID).Count(&n)
	if n != 2 {
		t.Fatalf("phải giữ cả 2 lần chuyển, có %d", n)
	}
}

func TestFinishing_BoardListsWaitingAndToday(t *testing.T) {
	db, svc := newFinishingEnv(t)
	a := Actor{ID: 1, Role: models.RoleOwner}
	cut1 := seedCutItem(t, db, "200030", "BG", models.StatusCut)
	cut2 := seedCutItem(t, db, "200031", "HN", models.StatusCut)
	seedCutItem(t, db, "200032", "BG", models.StatusPrinted)
	db.Create(&models.StatusHistory{EntityType: models.EntityOrderItem, EntityID: cut1.ID, FromStatus: "PRINTED", ToStatus: "CUT"})

	board, err := svc.Board(a, "")
	if err != nil {
		t.Fatalf("board: %v", err)
	}
	if len(board.WaitingAtCut) != 2 || len(board.TransferredToday) != 0 {
		t.Fatalf("phải có 2 món chờ, 0 đã chuyển: %+v", board)
	}
	if board.WaitingAtCut[0].ItemID != cut1.ID || board.WaitingAtCut[0].CutAt == nil || board.WaitingAtCut[0].ProductionSite != "BG" {
		t.Fatalf("món có giờ cắt phải lên đầu kèm giờ + xưởng: %+v", board.WaitingAtCut[0])
	}
	// Lọc xưởng HN.
	hn, _ := svc.Board(a, "hn")
	if len(hn.WaitingAtCut) != 1 || hn.WaitingAtCut[0].ItemID != cut2.ID {
		t.Fatalf("lọc HN sai: %+v", hn.WaitingAtCut)
	}
	if _, err := svc.Scan(a, cut1.InternalCode); err != nil {
		t.Fatalf("scan: %v", err)
	}
	board, _ = svc.Board(a, "")
	if len(board.WaitingAtCut) != 1 || len(board.TransferredToday) != 1 || board.TransferredToday[0].ItemID != cut1.ID ||
		board.TransferredToday[0].TransferredAt == nil {
		t.Fatalf("sau quét: món phải sang danh sách vừa chuyển: %+v", board)
	}
}

func TestFinishing_OrderTimelineStep(t *testing.T) {
	db, svc := newFinishingEnv(t)
	it := seedCutItem(t, db, "200040", "BG", models.StatusCut)
	orders := &OrderService{repo: svc.repo, audit: svc.audit}
	stepAt := func() *time.Time {
		tl, err := orders.OrderTimeline(it.OrderID)
		if err != nil {
			t.Fatalf("timeline: %v", err)
		}
		for i, st := range tl.Steps {
			if st.Key == StepToFinishing {
				if tl.Steps[i-1].Key != StepCut {
					t.Fatalf("bước chuyển hoàn thiện phải đứng ngay sau bước cắt")
				}
				return st.At
			}
		}
		t.Fatalf("thiếu bước %s", StepToFinishing)
		return nil
	}
	if stepAt() != nil {
		t.Fatalf("chưa quét thì bước phải trống")
	}
	if _, err := svc.Scan(Actor{ID: 1, Role: models.RoleOwner}, it.InternalCode); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if stepAt() == nil {
		t.Fatalf("quét rồi thì bước phải có giờ")
	}
}
