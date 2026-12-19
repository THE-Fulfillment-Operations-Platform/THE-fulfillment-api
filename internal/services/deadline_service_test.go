package services

import (
	"testing"
	"time"

	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// Nhãn trễ trên danh sách batch / sản phẩm + số đếm banner (anh Kiên 19/12):
// batch giữ 2 sản phẩm trễ → "TRỄ X NGÀY · 2 SP"; sản phẩm của đơn đã xuất kho
// không tính; mặc định N = 2 ngày.
func TestDeadline_AnnotateAndSummary(t *testing.T) {
	db := newWarrantyDB(t)
	if err := db.AutoMigrate(&models.BatchLink{}, &models.ProductionDeadline{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&models.Seller{Code: "S1", Name: "S1"})
	mat := &models.Material{Code: "M1", Name: "M1"}
	db.Create(mat)
	vn := AppLocation()
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, vn)
	old := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = old })

	mkOrder := func(code string, created time.Time, st models.SellerStatus, n int) []*models.OrderItem {
		o := &models.Order{InternalCode: "O" + code, StoreOrderID: "S" + code, SellerID: 1,
			ReviewStatus: models.ReviewApproved, SellerStatus: st}
		if err := db.Create(o).Error; err != nil {
			t.Fatal(err)
		}
		db.Model(o).Update("created_at", created)
		var out []*models.OrderItem
		for i := 0; i < n; i++ {
			it := &models.OrderItem{OrderID: o.ID, InternalCode: code + "_" + string(rune('1'+i)), SKUCode: "SKU", Quantity: 1}
			if err := db.Create(it).Error; err != nil {
				t.Fatal(err)
			}
			out = append(out, it)
		}
		return out
	}
	mkBatch := func(code string, items ...*models.OrderItem) {
		b := &models.Batch{Code: code, MaterialID: mat.ID, Status: models.StatusCut}
		db.Create(b)
		for _, it := range items {
			db.Create(&models.BatchItem{BatchID: b.ID, OrderItemID: it.ID, MaterialID: mat.ID, Status: models.StatusCut, Attempt: 1})
		}
	}
	late := mkOrder("L", time.Date(2026, 12, 15, 13, 0, 0, 0, vn), models.SellerStatusProduction, 2) // trễ 4 ngày
	late2 := mkOrder("M", time.Date(2026, 12, 16, 10, 0, 0, 0, vn), models.SellerStatusPacked, 1)    // trễ 3 ngày
	gone := mkOrder("G", time.Date(2026, 12, 10, 10, 0, 0, 0, vn), models.SellerStatusShipped, 1)    // đã xuất kho
	soon := mkOrder("N", time.Date(2026, 12, 18, 10, 0, 0, 0, vn), models.SellerStatusProduction, 1) // ngày cuối
	mkBatch("#1", late[0], late[1], soon[0])
	mkBatch("#2", late2[0], gone[0])
	mkBatch("#3", gone...)
	mkBatch("#4", soon...)

	svc := newOrderService(db)
	sum, err := svc.OverdueSummary("")
	if err != nil {
		t.Fatal(err)
	}
	if sum.OrdersOverdue != 2 || sum.OrdersDueSoon != 1 || sum.BatchesOverdue != 2 || sum.Days != 2 || !sum.Uniform {
		t.Fatalf("summary %+v", sum)
	}

	bs := &BatchService{repo: svc.repo}
	rows, total, err := bs.List(repositories.BatchFilter{Page: repositories.Page{Page: 1, PageSize: 20}, Overdue: true})
	if err != nil || total != 2 {
		t.Fatalf("batch trễ: total=%d err=%v", total, err)
	}
	got := map[string]*models.DeadlineInfo{}
	for _, b := range rows {
		got[b.Code] = b.Deadline
	}
	if d := got["#1"]; d == nil || d.OverdueDays != 4 || d.OverdueItems != 2 {
		t.Fatalf("#1: %+v", d)
	}
	if d := got["#2"]; d == nil || d.OverdueDays != 3 || d.OverdueItems != 1 {
		t.Fatalf("#2: %+v", d)
	}

	items, _, err := svc.ListItems(repositories.ItemFilter{Page: repositories.Page{Page: 1, PageSize: 50}})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		d := it.Order.Deadline
		switch it.Order.InternalCode {
		case "OL", "OM":
			if d == nil || d.State != models.DeadlineOverdue {
				t.Fatalf("%s phải trễ: %+v", it.InternalCode, d)
			}
		case "ON":
			if d == nil || d.State != models.DeadlineDueSoon {
				t.Fatalf("%s phải sắp trễ: %+v", it.InternalCode, d)
			}
		case "OG":
			if d != nil {
				t.Fatalf("đơn đã xuất kho không có nhãn: %+v", d)
			}
		}
	}

	// Sửa: số ngoài khoảng bị chặn bằng mã riêng; tài khoản giới hạn nơi không sửa được.
	if _, err := svc.SetProductionDeadline(Actor{Role: models.RoleAdmin}, ProductionDeadlineInput{Site: "BG", Days: 0}); err == nil {
		t.Fatal("0 ngày phải lỗi")
	}
	if _, err := svc.SetProductionDeadline(Actor{Role: models.RoleProduction, Site: "HN"}, ProductionDeadlineInput{Site: "BG", Days: 5}); err == nil {
		t.Fatal("tài khoản giới hạn nơi không được sửa")
	}
	out, err := svc.SetProductionDeadline(Actor{Role: models.RoleAdmin}, ProductionDeadlineInput{Site: "bg", Days: 5})
	if err != nil || out[0].Days != 5 {
		t.Fatalf("sửa BG: %+v %v", out, err)
	}
	sum, _ = svc.OverdueSummary("")
	if sum.OrdersOverdue != 0 || sum.Uniform {
		t.Fatalf("BG 5 ngày thì không đơn nào trễ: %+v", sum)
	}
}
