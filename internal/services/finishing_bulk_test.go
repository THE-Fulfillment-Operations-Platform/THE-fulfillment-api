package services

import (
	"strings"
	"testing"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

func TestFinishingBulk_TransfersGoodSkipsBadWithReason(t *testing.T) {
	db, svc := newFinishingEnv(t)
	oneConn(t, db)
	u := &models.User{Email: "kien@t", PasswordHash: "x", FullName: "Anh Kiên", Role: models.RoleProduction, IsActive: true}
	db.Create(u)
	a := Actor{ID: u.ID, Role: models.RoleProduction}
	good1 := seedCutItem(t, db, "300001", "BG", models.StatusCut)
	good2 := seedCutItem(t, db, "300002", "HN", models.StatusCut)
	printed := seedCutItem(t, db, "300003", "BG", models.StatusPrinted)
	passed := seedCutItem(t, db, "300004", "BG", models.StatusQCPassed)
	already := seedCutItem(t, db, "300005", "BG", models.StatusCut)
	if _, err := svc.Scan(a, already.InternalCode); err != nil {
		t.Fatalf("scan trước: %v", err)
	}

	res, err := svc.BulkTransfer(a, []uint{good1.ID, good2.ID, printed.ID, passed.ID, already.ID, good1.ID, 999999})
	if err != nil {
		t.Fatalf("bulk: %v", err)
	}
	if res.Requested != 6 || res.Transferred != 2 || len(res.Failed) != 4 {
		t.Fatalf("đếm sai: %+v", res)
	}
	want := map[uint]string{printed.ID: FinishingNotCutCode, passed.ID: FinishingPastQCCode, already.ID: FinishingAlreadyCode, 999999: "NOT_FOUND"}
	for _, f := range res.Failed {
		if want[f.ItemID] != f.Code || f.Message == "" {
			t.Fatalf("lý do sai cho %d: %+v", f.ItemID, f)
		}
	}
	if res.Items[0].TransferredBy != "Anh Kiên" {
		t.Fatalf("thiếu người thao tác: %+v", res.Items[0])
	}
	// Ghi lịch sử chuyển: đúng 3 dòng (1 quét trước + 2 hàng loạt), có người chuyển.
	var rows []models.FinishingTransfer
	db.Find(&rows)
	if len(rows) != 3 {
		t.Fatalf("phải có 3 dòng chuyển, có %d", len(rows))
	}
	for _, r := range rows {
		if r.TransferredByID == nil || *r.TransferredByID != u.ID {
			t.Fatalf("dòng chuyển thiếu người: %+v", r)
		}
	}
	var audit int64
	db.Model(&models.AuditLog{}).Where("action = ?", "FINISHING_TRANSFER").Count(&audit)
	if audit != 3 {
		t.Fatalf("phải có 3 dòng nhật ký, có %d", audit)
	}
	// Không đổi trạng thái sản xuất.
	var after models.OrderItem
	db.First(&after, good1.ID)
	if after.InternalStatus != models.StatusCut {
		t.Fatalf("không được đổi trạng thái: %s", after.InternalStatus)
	}
	// Chạy lại: mọi tem đã chuyển → 0 thành công, không ghi thêm.
	res, err = svc.BulkTransfer(a, []uint{good1.ID, good2.ID})
	if err != nil || res.Transferred != 0 || len(res.Failed) != 2 {
		t.Fatalf("chạy lại phải 0: %+v %v", res, err)
	}
}

func TestFinishingBulk_SiteScopeAndLimits(t *testing.T) {
	db, svc := newFinishingEnv(t)
	oneConn(t, db)
	bg := seedCutItem(t, db, "300010", "BG", models.StatusCut)
	hn := seedCutItem(t, db, "300011", "HN", models.StatusCut)
	res, err := svc.BulkTransfer(Actor{ID: 1, Role: models.RoleProduction, Site: "HN"}, []uint{bg.ID, hn.ID})
	if err != nil {
		t.Fatalf("bulk: %v", err)
	}
	if res.Transferred != 1 || res.Items[0].ItemID != hn.ID || len(res.Failed) != 1 || res.Failed[0].ItemID != bg.ID ||
		!strings.Contains(res.Failed[0].Message, "không thuộc xưởng HN") {
		t.Fatalf("phân quyền xưởng sai: %+v", res)
	}
	var n int64
	db.Model(&models.FinishingTransfer{}).Where("order_item_id = ?", bg.ID).Count(&n)
	if n != 0 {
		t.Fatal("tài khoản HN đã chuyển được hàng BG")
	}
	_, err = svc.BulkTransfer(Actor{ID: 1, Role: models.RoleOwner}, nil)
	wantCode(t, "rỗng", err, 400, "")
	many := make([]uint, FinishingBulkLimit+1)
	for i := range many {
		many[i] = uint(i + 1)
	}
	_, err = svc.BulkTransfer(Actor{ID: 1, Role: models.RoleOwner}, many)
	wantCode(t, "quá giới hạn", err, 400, "")
}

// oneConn: sqlite ":memory:" mỗi kết nối là một DB riêng; ép 1 kết nối để
// transaction thấy đúng bảng (và lộ ra nếu có truy vấn lọt ra ngoài transaction: treo).
func oneConn(t *testing.T, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
}
