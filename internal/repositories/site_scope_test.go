package repositories

import (
	"reflect"
	"sort"
	"testing"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

// Nơi sản xuất (anh Kiên 08/12): các truy vấn lọc theo nơi phải đúng trên sqlite
// (test thường) lẫn Postgres thật (TestSiteScopeRepoPostgres, prod dùng Postgres).
func TestSiteScopeRepo(t *testing.T) {
	db := newQueueTestDB(t)
	if err := db.AutoMigrate(&models.Note{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	checkSiteScopeRepo(t, db)
}

func checkSiteScopeRepo(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, s := range []*models.Seller{{Code: "S1", Name: "S1"}, {Code: "S2", Name: "S2"}} {
		if err := db.Create(s).Error; err != nil {
			t.Fatalf("seller: %v", err)
		}
	}
	if err := db.Create(&models.Material{Code: "M1", Name: "M1"}).Error; err != nil {
		t.Fatalf("material: %v", err)
	}

	// Đơn BG, đơn HN (seller 2), đơn tách 2 nơi (2 sản phẩm), đơn chưa vào batch.
	bgItem := seedQueueItem(t, db, "700001_1/1", models.DesignReady)
	hnItem := seedQueueItem(t, db, "700002_1/1", models.DesignReady)
	splitBG := seedQueueItem(t, db, "700003_1/2", models.DesignReady)
	splitHN := &models.OrderItem{OrderID: splitBG.OrderID, InternalCode: "700003_2/2", SKUCode: "SKU-1", Quantity: 1, DesignStatus: models.DesignReady}
	if err := db.Create(splitHN).Error; err != nil {
		t.Fatalf("split item: %v", err)
	}
	loose := seedQueueItem(t, db, "700004_1/1", models.DesignReady)
	if err := db.Model(&models.Order{}).Where("id = ?", hnItem.OrderID).Update("seller_id", 2).Error; err != nil {
		t.Fatalf("seller 2: %v", err)
	}
	bg := batchItems(t, db, "#S-BG", bgItem, splitBG)
	hn := batchItems(t, db, "#S-HN", hnItem, splitHN)
	partOf := func(it *models.OrderItem) uint {
		var bi models.BatchItem
		if err := db.Where("order_item_id = ?", it.ID).First(&bi).Error; err != nil {
			t.Fatalf("batch item: %v", err)
		}
		return bi.ID
	}
	biSplitBG, biSplitHN := partOf(splitBG), partOf(splitHN)

	// Batch tạo không ghi nơi → DEFAULT của cột = BG (đúng như batch cũ trên prod).
	var stored models.Batch
	if err := db.First(&stored, bg.ID).Error; err != nil || stored.ProductionSite != models.SiteBG {
		t.Fatalf("batch mới phải mặc định BG, được %q (err %v)", stored.ProductionSite, err)
	}

	site := &SiteRepository{db: db}
	changed, err := site.SetBatchesSite([]uint{hn.ID}, models.SiteHN)
	if err != nil || len(changed) != 1 || changed[0].Code != "#S-HN" || changed[0].ProductionSite != models.SiteBG {
		t.Fatalf("chuyển #S-HN: %+v, %v (phải trả 1 batch, nơi cũ BG)", changed, err)
	}
	if again, err := site.SetBatchesSite([]uint{hn.ID, bg.ID}, models.SiteBG); err != nil || len(again) != 1 || again[0].Code != "#S-HN" {
		t.Fatalf("chuyển cả hai về BG: chỉ #S-HN thực sự đổi, được %+v, %v", again, err)
	}
	if _, err := site.SetBatchesSite([]uint{hn.ID}, models.SiteHN); err != nil {
		t.Fatalf("chuyển lại HN: %v", err)
	}
	if none, err := site.SetBatchesSite([]uint{hn.ID}, models.SiteHN); err != nil || len(none) != 0 {
		t.Fatalf("batch đã ở HN thì không tính, được %+v, %v", none, err)
	}

	page := Page{Page: 1, PageSize: 50}
	batchCodes := func(f BatchFilter) []string {
		f.Page = page
		rows, _, err := (&BatchRepository{db: db}).List(f)
		if err != nil {
			t.Fatalf("batch list %+v: %v", f, err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.Code)
		}
		sort.Strings(out)
		return out
	}
	orderCodes := func(f OrderFilter) []string {
		f.Page = page
		rows, total, err := (&OrderRepository{db: db}).List(f)
		if err != nil {
			t.Fatalf("order list %+v: %v", f, err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.InternalCode)
		}
		sort.Strings(out)
		if int(total) != len(out) {
			t.Fatalf("order list %+v: total %d khác %d dòng", f, total, len(out))
		}
		return out
	}
	itemCodes := func(f ItemFilter) []string {
		f.Page = page
		rows, _, err := (&OrderItemRepository{db: db}).List(f)
		if err != nil {
			t.Fatalf("item list %+v: %v", f, err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.InternalCode)
		}
		sort.Strings(out)
		return out
	}
	expect := func(what string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: được %v, phải %v", what, got, want)
		}
	}

	expect("batch HN", batchCodes(BatchFilter{Site: models.SiteHN}), []string{"#S-HN"})
	expect("batch BG", batchCodes(BatchFilter{Site: models.SiteBG}), []string{"#S-BG"})
	expect("batch không giới hạn", batchCodes(BatchFilter{}), []string{"#S-BG", "#S-HN"})
	expect("ô lọc Nơi SX = HN", batchCodes(BatchFilter{ProductionSite: models.SiteHN}), []string{"#S-HN"})
	expect("tài khoản HN lọc BG (không nới ra được)", batchCodes(BatchFilter{Site: models.SiteHN, ProductionSite: models.SiteBG}), []string{})

	expect("đơn HN", orderCodes(OrderFilter{Site: models.SiteHN}), []string{"ORD-700002_1/1", "ORD-700003_1/2"})
	expect("đơn BG", orderCodes(OrderFilter{Site: models.SiteBG}), []string{"ORD-700001_1/1", "ORD-700003_1/2"})
	expect("đơn không giới hạn", len(orderCodes(OrderFilter{})), 4)
	expect("sản phẩm HN", itemCodes(ItemFilter{Site: models.SiteHN}), []string{"700002_1/1", "700003_2/2"})
	expect("sản phẩm không giới hạn", len(itemCodes(ItemFilter{})), 5)

	yes := func(what string, ok bool, err error, want bool) {
		t.Helper()
		if err != nil || ok != want {
			t.Fatalf("%s: được %v (err %v), phải %v", what, ok, err, want)
		}
	}
	ok, err := site.OrderOnSite(bgItem.OrderID, models.SiteHN)
	yes("đơn BG ở HN", ok, err, false)
	ok, err = site.OrderOnSite(hnItem.OrderID, models.SiteHN)
	yes("đơn HN ở HN", ok, err, true)
	ok, err = site.OrderOnSite(splitBG.OrderID, models.SiteHN)
	yes("đơn tách ở HN", ok, err, true)
	ok, err = site.OrderOnSite(loose.OrderID, models.SiteBG)
	yes("đơn chưa vào batch", ok, err, false)
	ok, err = site.ItemOnSite(splitBG.ID, models.SiteHN)
	yes("sản phẩm BG của đơn tách ở HN", ok, err, false)
	ok, err = site.ItemOnSite(splitHN.ID, models.SiteHN)
	yes("sản phẩm HN của đơn tách ở HN", ok, err, true)
	ok, err = site.BatchOnSite(bg.ID, models.SiteHN)
	yes("batch BG ở HN", ok, err, false)
	ok, err = site.BatchOnSite(hn.ID, models.SiteHN)
	yes("batch HN ở HN", ok, err, true)
	ok, err = site.BatchItemOnSite(biSplitBG, models.SiteHN)
	yes("phần BG ở HN", ok, err, false)
	ok, err = site.BatchItemOnSite(biSplitHN, models.SiteHN)
	yes("phần HN ở HN", ok, err, true)

	others := func(orderID uint, s string) []string {
		got, err := site.OrderOtherSites(orderID, s)
		if err != nil {
			t.Fatalf("other sites: %v", err)
		}
		if got == nil {
			got = []string{}
		}
		return got
	}
	expect("đơn tách nhìn từ HN", others(splitBG.OrderID, models.SiteHN), []string{"BG"})
	expect("đơn tách nhìn từ BG", others(splitBG.OrderID, models.SiteBG), []string{"HN"})
	expect("đơn HN nhìn từ HN", others(hnItem.OrderID, models.SiteHN), []string{})
	if n, err := site.SplitOrderCount([]uint{hn.ID}); err != nil || n != 1 {
		t.Fatalf("đơn tách trong #S-HN: %d, %v (phải 1)", n, err)
	}
	sellers, err := site.SellerIDsOnSite(models.SiteHN)
	sort.Slice(sellers, func(i, j int) bool { return sellers[i] < sellers[j] })
	if err != nil || !reflect.DeepEqual(sellers, []uint{1, 2}) {
		t.Fatalf("seller HN: %v, %v (phải [1 2])", sellers, err)
	}
	if sellers, err = site.SellerIDsOnSite(models.SiteBG); err != nil || !reflect.DeepEqual(sellers, []uint{1}) {
		t.Fatalf("seller BG: %v, %v (phải [1])", sellers, err)
	}

	// Ghi chú: chỉ những cái gắn với đơn / sản phẩm / batch / phần của HN.
	note := func(title string, et models.EntityType, id uint) {
		n := &models.Note{Title: title, EntityType: et}
		if id != 0 {
			n.EntityID = &id
		}
		if err := db.Create(n).Error; err != nil {
			t.Fatalf("note: %v", err)
		}
	}
	note("order-BG", models.EntityOrder, bgItem.OrderID)
	note("order-HN", models.EntityOrder, hnItem.OrderID)
	note("order-split", models.EntityOrder, splitBG.OrderID)
	note("item-BG", models.EntityOrderItem, splitBG.ID)
	note("item-HN", models.EntityOrderItem, splitHN.ID)
	note("batch-BG", models.EntityBatch, bg.ID)
	note("batch-HN", models.EntityBatch, hn.ID)
	note("bi-BG", models.EntityBatchItem, biSplitBG)
	note("bi-HN", models.EntityBatchItem, biSplitHN)
	note("general", "", 0)
	noteTitles := func(f NoteFilter) []string {
		f.Page = page
		rows, _, err := (&NoteRepository{db: db}).List(f)
		if err != nil {
			t.Fatalf("note list: %v", err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.Title)
		}
		sort.Strings(out)
		return out
	}
	expect("ghi chú HN", noteTitles(NoteFilter{Site: models.SiteHN}), []string{"batch-HN", "bi-HN", "item-HN", "order-HN", "order-split"})
	expect("ghi chú không giới hạn", len(noteTitles(NoteFilter{})), 10)

	// Phần BG của đơn tách bị huỷ ở QC: vẫn THẤY ở BG, nhưng không còn chặn HN xuất kho.
	if err := db.Model(&models.BatchItem{}).Where("id = ?", biSplitBG).Update("scrapped_at", time.Now()).Error; err != nil {
		t.Fatalf("scrap: %v", err)
	}
	expect("đơn tách sau khi phần BG bị huỷ QC", others(splitBG.OrderID, models.SiteHN), []string{})
	ok, err = site.OrderOnSite(splitBG.OrderID, models.SiteBG)
	yes("đơn tách vẫn thấy ở BG", ok, err, true)
	if n, err := site.SplitOrderCount([]uint{hn.ID}); err != nil || n != 0 {
		t.Fatalf("đơn tách sau khi huỷ QC: %d, %v (phải 0)", n, err)
	}
	// Sản phẩm BG bị seller huỷ cũng không chặn.
	if err := db.Model(&models.BatchItem{}).Where("id = ?", biSplitBG).Update("scrapped_at", nil).Error; err != nil {
		t.Fatalf("unscrap: %v", err)
	}
	if err := db.Model(&models.OrderItem{}).Where("id = ?", splitBG.ID).Update("cancellation_status", models.CancellationSeller).Error; err != nil {
		t.Fatalf("cancel: %v", err)
	}
	expect("đơn tách sau khi sản phẩm BG bị huỷ", others(splitBG.OrderID, models.SiteHN), []string{})
}
