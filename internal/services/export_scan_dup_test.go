package services

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
)

// Anh Kiên 16/12/2026: "phần scan xuất, đơn đã đi rồi vẫn quét được, trùng nhiều
// quá". Quét xuất kho đơn đã ra khỏi kho phải bị từ chối bằng mã don_da_xuat kèm
// lúc nào / ai quét lần trước; hai lượt quét cùng lúc chỉ một lượt được ghi.

func TestExportScan_RefusesAlreadyOut(t *testing.T) {
	db := newHandoffDB(t)
	svc := newPackingService(db, newSync(t, db, newFakeProvider()))
	db.Create(&models.User{Email: "kho@t", FullName: "Kho Một", PasswordHash: "x", Role: models.RoleOps})
	var u models.User
	db.Where("email = ?", "kho@t").First(&u)
	actor := Actor{ID: u.ID, Email: u.Email, Role: models.RoleOps}
	o := seedOrderForShipping(t, db, "100201", models.StatusQCPassed)

	if _, err := svc.ShipScannedOrderWith(context.Background(), actor, "100201", exportOpts(false, "")); err != nil {
		t.Fatalf("lần quét đầu phải qua: %v", err)
	}
	_, err := svc.ShipScannedOrderWith(context.Background(), actor, "100201", exportOpts(false, ""))
	ae, ok := apperr.As(err)
	if !ok || ae.Status != http.StatusConflict || ae.Code != ErrCodeOrderAlreadyOut {
		t.Fatalf("quét lại phải 409 %s, got %v", ErrCodeOrderAlreadyOut, err)
	}
	d, ok := ae.Details.(AlreadyOutDetails)
	if !ok || d.At == nil || d.ByName != "Kho Một" || d.HandoffCode == "" || d.Note != exportNote {
		t.Fatalf("details thiếu thời điểm / người quét trước: %+v", ae.Details)
	}
	if !strings.Contains(ae.Message, "bởi Kho Một") || !strings.Contains(ae.Message, " lúc ") {
		t.Fatalf("message = %q", ae.Message)
	}
	// Đơn đã giao (tracking đẩy lên DELIVERED) cũng bị chặn.
	db.Model(&models.Order{}).Where("id = ?", o.ID).Update("seller_status", models.SellerStatusDelivered)
	_, err = svc.ShipScannedOrderWith(context.Background(), actor, "100201", exportOpts(false, ""))
	if ae, ok := apperr.As(err); !ok || ae.Code != ErrCodeOrderAlreadyOut {
		t.Fatalf("đơn DELIVERED quét lại phải %s, got %v", ErrCodeOrderAlreadyOut, err)
	}
	var n int64
	db.Model(&models.Handoff{}).Where("order_id = ?", o.ID).Count(&n)
	if n != 1 {
		t.Fatalf("%d handoff sau 3 lượt quét, muốn 1", n)
	}
}

// Hai lượt quét đã cùng qua bước kiểm trong bộ nhớ (đều thấy đơn chưa xuất):
// điều kiện trong UPDATE phải để đúng một lượt ghi được.
func TestExportScan_ConcurrentOnlyOneWins(t *testing.T) {
	db := newHandoffDB(t)
	// SQLite :memory: is per connection: keep one so both goroutines see the
	// same tables. Both still pass the in-memory check, which is the race.
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	svc := newPackingService(db, newSync(t, db, newFakeProvider()))
	o := seedOrderForShipping(t, db, "100202", models.StatusQCPassed)

	// Nạp sẵn hai bản đơn cũ (chưa xuất) như hai request đến cùng lúc.
	a, err := svc.repo.Order.FindByID(o.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := svc.repo.Order.FindByID(o.ID)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, ord := range []*models.Order{a, b} {
		wg.Add(1)
		go func(i int, ord *models.Order) {
			defer wg.Done()
			_, errs[i] = svc.shipOneNote(opsActor(), ord, exportNote)
		}(i, ord)
	}
	wg.Wait()

	ok, refused := 0, 0
	for _, e := range errs {
		if e == nil {
			ok++
		} else if ae, isApp := apperr.As(e); isApp && ae.Code == ErrCodeOrderAlreadyOut {
			refused++
		} else {
			t.Logf("lỗi khác: %v", e)
		}
	}
	var n int64
	db.Model(&models.Handoff{}).Where("order_id = ?", o.ID).Count(&n)
	if ok != 1 || refused != 1 || n != 1 {
		t.Fatalf("ok=%d refused=%d handoffs=%d, muốn 1/1/1", ok, refused, n)
	}
}
