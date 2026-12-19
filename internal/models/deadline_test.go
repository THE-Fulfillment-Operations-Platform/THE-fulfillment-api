package models

import (
	"testing"
	"time"
)

func TestComputeDeadline_Bien(t *testing.T) {
	vn := time.FixedZone("ICT", 7*3600)
	at := func(d, h, m, sec int) time.Time { return time.Date(2026, 12, d, h, m, sec, 0, vn) }
	start := at(16, 8, 0, 0) // up đơn 16/12, N = 2: 16 và 17 trong hạn, 00:00 18/12 trễ
	cases := []struct {
		name  string
		now   time.Time
		state string
		late  int
	}{
		{"cùng ngày up", at(16, 23, 0, 0), "", 0},
		{"ngày thứ 2 (cuối) = sắp trễ", at(17, 0, 0, 0), DeadlineDueSoon, 0},
		{"giây cuối ngày thứ 2 chưa trễ", at(17, 23, 59, 59), DeadlineDueSoon, 0},
		{"00:00 ngày thứ 3 = trễ", at(18, 0, 0, 0), DeadlineOverdue, 2},
		{"19/12 trễ 3 ngày", at(19, 10, 0, 0), DeadlineOverdue, 3},
	}
	for _, c := range cases {
		got := ComputeDeadline(start, c.now, 2)
		if got.State != c.state || got.OverdueDays != c.late {
			t.Errorf("%s: state=%q late=%d, muốn %q %d", c.name, got.State, got.OverdueDays, c.state, c.late)
		}
		if !got.DueAt.Equal(at(18, 0, 0, 0)) {
			t.Errorf("%s: due_at %v", c.name, got.DueAt)
		}
	}
	// Ảnh mẫu anh Kiên: N = 3, up 15/12, xem 19/12 → "TRỄ 4 NGÀY".
	if g := ComputeDeadline(at(15, 13, 24, 0), at(19, 9, 0, 0), 3); g.State != DeadlineOverdue || g.OverdueDays != 4 {
		t.Errorf("mẫu: %+v", g)
	}
	// Up lúc 23:30 giờ VN (16:30 UTC) vẫn là ngày 16 theo giờ xưởng.
	if g := ComputeDeadline(at(16, 23, 30, 0).UTC(), at(18, 0, 0, 0), 2); g.State != DeadlineOverdue {
		t.Errorf("múi giờ: %+v", g)
	}
	if LateCutoff(at(19, 12, 0, 0), 2) != at(18, 0, 0, 0) {
		t.Error("LateCutoff")
	}
}

func TestDeadlineDays_For(t *testing.T) {
	d := DeadlineDays{}
	if d.For(SiteBG) != DefaultProductionDays || d.For("XX") != DefaultProductionDays {
		t.Fatal("thiếu phải ra mặc định")
	}
	if n, ok := d.Uniform(); !ok || n != 2 {
		t.Fatal("mặc định phải đồng nhất 2")
	}
	d = DeadlineDays{SiteBG: 5, SiteHN: 2}
	if d.For(SiteSplit) != 2 || d.Min() != 2 {
		t.Fatal("đơn tách 2 nơi lấy số nhỏ nhất")
	}
	if _, ok := d.Uniform(); ok {
		t.Fatal("5/2 không đồng nhất")
	}
	if (DeadlineDays{SiteBG: 0}).For(SiteBG) != DefaultProductionDays || (DeadlineDays{SiteBG: 999}).For(SiteBG) != DefaultProductionDays {
		t.Fatal("số ngoài khoảng phải về mặc định")
	}
}

func TestOrderOpenForDeadline(t *testing.T) {
	open := func(st SellerStatus, rv ReviewStatus, cs CancellationStatus) bool {
		return OrderOpenForDeadline(&Order{SellerStatus: st, ReviewStatus: rv, CancellationStatus: cs})
	}
	if !open(SellerStatusProduction, ReviewApproved, CancellationNone) || !open(SellerStatusPacked, ReviewApproved, CancellationRequested) {
		t.Fatal("đơn đang SX / đã đóng gói chưa xuất kho phải tính hạn")
	}
	for _, st := range []SellerStatus{SellerStatusHandedOff, SellerStatusShipped, SellerStatusDelivered} {
		if open(st, ReviewApproved, CancellationNone) {
			t.Fatalf("%s đã xuất kho, không tính", st)
		}
	}
	if open(SellerStatusProduction, ReviewPending, CancellationNone) || open(SellerStatusProduction, ReviewApproved, CancellationApproved) || open(SellerStatusProduction, ReviewApproved, CancellationSeller) {
		t.Fatal("chưa duyệt / đã huỷ không tính")
	}
}
