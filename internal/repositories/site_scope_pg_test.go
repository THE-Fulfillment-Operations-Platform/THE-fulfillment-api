package repositories

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

// Lọc theo nơi sản xuất trên Postgres THẬT. Chỉ chạy khi có FFM_PG_TEST_DSN (xem
// openHandoverPG): XOÁ SẠCH schema public của DB *_test cục bộ đó.
func TestSiteScopeRepoPostgres(t *testing.T) {
	db := openHandoverPG(t)
	migrateSitePG(t, db)
	checkSiteScopeRepo(t, db)
}

func migrateSitePG(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(
		&models.Seller{}, &models.Material{}, &models.SKU{}, &models.SKUMaterial{},
		&models.Order{}, &models.OrderItem{},
		&models.Batch{}, &models.BatchItem{}, &models.BatchLink{}, &models.Note{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

// Nơi sản xuất của ĐƠN (nhãn + ô lọc ?production_site=, Nghĩa 09/12 #12870) trên
// Postgres thật — các ca lấy từ phép thử của người soát 09/12: batch đã xoá, phần đã
// xoá, dòng chờ huỷ (REQUESTED), một dòng 2 NVL ở 2 nơi, dòng huỷ / xoá mềm, tấm huỷ
// ở QC rồi làm lại nơi khác, đơn đã xoá. Nhãn phải khớp chặn xuất kho đơn tách
// (OrderOtherSites); ô lọc khớp nhãn ở danh sách đơn, danh sách sản phẩm và cả ba
// file xuất; tài khoản HN không bị nới và vẫn thấy nhãn của CẢ đơn.
func TestOrderSitePostgres(t *testing.T) {
	db := openHandoverPG(t)
	migrateSitePG(t, db)
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	must(db.Create(&models.Seller{Code: "S1", Name: "S1"}).Error, "seller")
	m1 := &models.Material{Code: "M1", Name: "M1"}
	m2 := &models.Material{Code: "M2", Name: "M2"}
	must(db.Create(m1).Error, "m1")
	must(db.Create(m2).Error, "m2")

	nb := 0
	newBatch := func(site string, mat uint) *models.Batch {
		nb++
		b := &models.Batch{Code: fmt.Sprintf("#R%03d", nb), MaterialID: mat, Status: models.StatusPending, ProductionSite: site}
		must(db.Create(b).Error, "batch")
		return b
	}
	bBG := newBatch("BG", m1.ID)
	bHN := newBatch("HN", m1.ID)
	bHN2 := newBatch("HN", m2.ID)
	bHNdel := newBatch("HN", m1.ID)
	must(db.Delete(bHNdel).Error, "xoá batch")

	ni := 0
	newOrder := func(code string) *models.Order {
		o := &models.Order{InternalCode: code, StoreOrderID: "SO-" + code, SellerID: 1,
			ReviewStatus: models.ReviewApproved, SellerStatus: models.SellerStatusProduction}
		must(db.Create(o).Error, "order")
		return o
	}
	newItem := func(o *models.Order, cs models.CancellationStatus) *models.OrderItem {
		ni++
		if cs == "" {
			cs = models.CancellationNone
		}
		it := &models.OrderItem{OrderID: o.ID, InternalCode: fmt.Sprintf("%s_%d", o.InternalCode, ni), SKUCode: "SKU-1",
			Quantity: 1, DesignStatus: models.DesignReady, CancellationStatus: cs}
		must(db.Create(it).Error, "item")
		return it
	}
	part := func(b *models.Batch, it *models.OrderItem, mat uint, attempt int, scrapped bool) *models.BatchItem {
		bi := &models.BatchItem{BatchID: b.ID, OrderItemID: it.ID, MaterialID: mat, Attempt: attempt, Status: models.StatusPending}
		if scrapped {
			now := time.Now()
			bi.ScrappedAt = &now
		}
		must(db.Create(bi).Error, "part")
		return bi
	}

	want := map[string]string{}
	oA := newOrder("A") // HN thuần
	part(bHN, newItem(oA, ""), m1.ID, 1, false)
	want["A"] = "HN"
	oB := newOrder("B") // BG thuần
	part(bBG, newItem(oB, ""), m1.ID, 1, false)
	want["B"] = "BG"
	oC := newOrder("C") // chưa vào batch
	newItem(oC, "")
	want["C"] = "BG"
	oD := newOrder("D") // 2 dòng: BG + HN
	part(bBG, newItem(oD, ""), m1.ID, 1, false)
	part(bHN, newItem(oD, ""), m1.ID, 1, false)
	want["D"] = "SPLIT"
	oE := newOrder("E") // 1 dòng 2 NVL: BG (M1) + HN (M2)
	itE := newItem(oE, "")
	part(bBG, itE, m1.ID, 1, false)
	part(bHN2, itE, m2.ID, 1, false)
	want["E"] = "SPLIT"
	oF := newOrder("F") // phần HN nằm trong batch đã xoá
	part(bHNdel, newItem(oF, ""), m1.ID, 1, false)
	want["F"] = "BG"
	oG := newOrder("G") // phần HN đã xoá
	must(db.Delete(part(bHN, newItem(oG, ""), m1.ID, 1, false)).Error, "xoá phần")
	want["G"] = "BG"
	oH := newOrder("H") // dòng HN đang chờ huỷ (REQUESTED) — vẫn là việc
	part(bHN, newItem(oH, models.CancellationRequested), m1.ID, 1, false)
	want["H"] = "HN"
	oI := newOrder("I") // dòng HN seller huỷ, dòng BG sống
	part(bHN, newItem(oI, models.CancellationSeller), m1.ID, 1, false)
	part(bBG, newItem(oI, ""), m1.ID, 1, false)
	want["I"] = "BG"
	oJ := newOrder("J") // dòng HN xoá mềm, dòng BG sống
	itJ := newItem(oJ, "")
	part(bHN, itJ, m1.ID, 1, false)
	must(db.Delete(itJ).Error, "xoá dòng")
	part(bBG, newItem(oJ, ""), m1.ID, 1, false)
	want["J"] = "BG"
	oK := newOrder("K") // HN huỷ ở QC, làm lại ở BG
	itK := newItem(oK, "")
	part(bHN, itK, m1.ID, 1, true)
	part(bBG, itK, m1.ID, 2, false)
	want["K"] = "BG"
	oL := newOrder("L") // BG huỷ ở QC, làm lại ở HN
	itL := newItem(oL, "")
	part(bBG, itL, m1.ID, 1, true)
	part(bHN, itL, m1.ID, 2, false)
	want["L"] = "HN"
	oM := newOrder("M") // phần HN duy nhất đã huỷ ở QC, chưa làm lại
	part(bHN, newItem(oM, ""), m1.ID, 1, true)
	want["M"] = "BG"
	oN := newOrder("N") // 2 dòng cùng HN (2 batch)
	part(bHN, newItem(oN, ""), m1.ID, 1, false)
	part(bHN2, newItem(oN, ""), m2.ID, 1, false)
	want["N"] = "HN"
	oO := newOrder("O") // đơn đã xoá có phần HN: không lên danh sách nào
	part(bHN, newItem(oO, ""), m1.ID, 1, false)
	must(db.Delete(oO).Error, "xoá đơn")
	oP := newOrder("P") // dòng HN duy nhất đã đồng ý huỷ
	part(bHN, newItem(oP, models.CancellationApproved), m1.ID, 1, false)
	want["P"] = "BG"

	repo := New(db)
	all := []*models.Order{oA, oB, oC, oD, oE, oF, oG, oH, oI, oJ, oK, oL, oM, oN, oP}
	codeOf := map[uint]string{}
	ids := make([]uint, len(all))
	for i, o := range all {
		ids[i] = o.ID
		codeOf[o.ID] = o.InternalCode
	}

	// Nhãn = OrderSite(OrderLiveSites), và khớp chặn xuất kho đơn tách đang chạy.
	live, err := repo.Site.OrderLiveSites(ids)
	must(err, "OrderLiveSites")
	for _, o := range all {
		got := models.OrderSite(live[o.ID])
		if got != want[o.InternalCode] {
			t.Errorf("nhãn đơn %s = %s %v, muốn %s", o.InternalCode, got, live[o.ID], want[o.InternalCode])
		}
		otherHN, err := repo.Site.OrderOtherSites(o.ID, models.SiteHN)
		must(err, "OrderOtherSites HN")
		otherBG, err := repo.Site.OrderOtherSites(o.ID, models.SiteBG)
		must(err, "OrderOtherSites BG")
		block := models.SiteBG
		switch {
		case len(otherHN) > 0 && len(otherBG) > 0:
			block = models.SiteSplit
		case len(otherBG) > 0:
			block = models.SiteHN
		}
		if block != got {
			t.Errorf("đơn %s: nhãn %s nhưng chặn xuất kho suy ra %s", o.InternalCode, got, block)
		}
	}

	codes := func(ids []uint) string {
		set := map[string]bool{}
		for _, id := range ids {
			c, ok := codeOf[id]
			if !ok {
				c = fmt.Sprintf("?%d", id)
			}
			set[c] = true
		}
		out := make([]string, 0, len(set))
		for c := range set {
			out = append(out, c)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	page := Page{Page: 1, PageSize: 100}
	orderList := func(f OrderFilter) string {
		t.Helper()
		f.Page = page
		rows, total, err := repo.Order.List(f)
		must(err, "order list")
		if int(total) != len(rows) {
			t.Errorf("đếm đơn %d khác số dòng %d (%+v)", total, len(rows), f)
		}
		ids := make([]uint, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		return codes(ids)
	}
	itemOrders := func(rows []models.OrderItem) []uint {
		ids := make([]uint, len(rows))
		for i, r := range rows {
			ids[i] = r.OrderID
		}
		return ids
	}
	itemList := func(f ItemFilter) (string, []uint) {
		t.Helper()
		f.Page = page
		rows, total, err := repo.OrderItem.List(f)
		must(err, "item list")
		if int(total) != len(rows) {
			t.Errorf("đếm sản phẩm %d khác số dòng %d (%+v)", total, len(rows), f)
		}
		return codes(itemOrders(rows)), itemOrders(rows)
	}

	for _, c := range []struct {
		site   string
		orders string // danh sách đơn (gồm cả đơn chỉ còn dòng đã huỷ)
		items  string // danh sách sản phẩm: dòng đã huỷ không lên (mặc định)
		hn     string // tài khoản HN: chỉ trong phần HN thấy (luật thấy giữ nguyên)
		hnItem string
	}{
		{"BG", "B,C,F,G,I,J,K,M,P", "B,C,F,G,I,J,K,M", "I,K,M,P", "K,M"},
		{"HN", "A,H,L,N", "A,H,L,N", "A,H,L,N", "A,H,L,N"},
		{"SPLIT", "D,E", "D,E", "D,E", "D,E"},
	} {
		if got := orderList(OrderFilter{ProductionSite: c.site}); got != c.orders {
			t.Errorf("đơn ?production_site=%s: %s, muốn %s", c.site, got, c.orders)
		}
		if got, _ := itemList(ItemFilter{ProductionSite: c.site}); got != c.items {
			t.Errorf("sản phẩm ?production_site=%s: %s, muốn %s", c.site, got, c.items)
		}
		if got := orderList(OrderFilter{Site: models.SiteHN, ProductionSite: c.site}); got != c.hn {
			t.Errorf("HN, đơn ?production_site=%s: %s, muốn %s", c.site, got, c.hn)
		}
		if got, _ := itemList(ItemFilter{Site: models.SiteHN, ProductionSite: c.site}); got != c.hnItem {
			t.Errorf("HN, sản phẩm ?production_site=%s: %s, muốn %s", c.site, got, c.hnItem)
		}

		// Ba file xuất dùng chung bộ lọc: Xuất Excel (ListForExport), Xuất theo mẫu
		// import (ListAll), Hành trình (ListAllCapped).
		exp, total, err := repo.OrderItem.ListForExport(ItemFilter{ProductionSite: c.site}, 1000)
		must(err, "ListForExport")
		if got := codes(itemOrders(exp)); got != c.items || int(total) != len(exp) {
			t.Errorf("Xuất Excel ?production_site=%s: %s (%d/%d), muốn %s", c.site, got, len(exp), total, c.items)
		}
		tpl, err := repo.OrderItem.ListAll(ItemFilter{ProductionSite: c.site})
		must(err, "ListAll")
		if got := codes(itemOrders(tpl)); got != c.items {
			t.Errorf("Xuất theo mẫu import ?production_site=%s: %s, muốn %s", c.site, got, c.items)
		}
		jr, _, err := repo.Order.ListAllCapped(OrderFilter{ProductionSite: c.site}, 1000)
		must(err, "ListAllCapped")
		jids := make([]uint, len(jr))
		for i, o := range jr {
			jids[i] = o.ID
		}
		if got := codes(jids); got != c.orders {
			t.Errorf("Xuất hành trình ?production_site=%s: %s, muốn %s", c.site, got, c.orders)
		}
	}

	// Tài khoản HN chỉ thấy dòng của mình, nhưng nhãn là của CẢ đơn: đơn tách vẫn
	// "SPLIT" (không thành "HN"), đơn có tấm HN đã huỷ ở QC là "BG".
	_, hnOrderIDs := itemList(ItemFilter{Site: models.SiteHN})
	hnLive, err := repo.Site.OrderLiveSites(hnOrderIDs)
	must(err, "OrderLiveSites HN")
	for _, id := range hnOrderIDs {
		if got := models.OrderSite(hnLive[id]); got != want[codeOf[id]] {
			t.Errorf("HN thấy đơn %s nhãn %s, muốn %s", codeOf[id], got, want[codeOf[id]])
		}
	}
	if got := codes(hnOrderIDs); got != "A,D,E,H,K,L,M,N" {
		t.Errorf("HN thấy sản phẩm của đơn %s — luật thấy của HN không được đổi", got)
	}

	// Giá trị lạ lọt tới tầng repo (handler đã trả 400 trước): không ra đơn nào.
	if got := orderList(OrderFilter{ProductionSite: "XX"}); got != "" {
		t.Errorf("?production_site=XX ở repo: %s, muốn rỗng", got)
	}
}
