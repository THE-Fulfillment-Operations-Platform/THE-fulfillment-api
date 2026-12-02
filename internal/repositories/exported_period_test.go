package repositories

import (
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

// Ô "Đã xuất kho" ở Tổng quan (anh Kiên 02/12: "QC xong chưa hẳn đã là xong mà phải
// là xk sang THE"): đếm theo KỲ, không cộng dồn mãi.
//
//   - Sản phẩm: dòng đơn (không huỷ) của đơn có handed_over_at trong [from, before).
//     Combo (một dòng, nhiều phần ở nhiều batch) vẫn là MỘT sản phẩm.
//   - Batch: batch đã xuất kho hết (chặng Đã bàn giao / Đã gửi đi / Đã giao) mà phần
//     còn sống rời xưởng SAU CÙNG trong kỳ. Batch mới xuất một phần, batch đã đóng,
//     batch chưa QC xong: không tính. Phần huỷ ở QC và dòng đơn huỷ không tính, kể cả
//     khi đơn của chúng xuất kho muộn hơn.
//
// Mốc là ngày giờ VN, nửa mở: 00:00:00 ngày đầu CÓ, 23:59:59,999999 ngày cuối CÓ,
// 00:00 ngày kế KHÔNG. SQLite (test) so thời gian bằng chuỗi nên mọi mốc đưa về UTC
// (cùng thời điểm); Postgres giữ +07:00 như giá trị thật.
func checkExportedPeriod(t *testing.T, db *gorm.DB, norm func(time.Time) time.Time) {
	t.Helper()
	vn := vnLoc(t)
	at := func(d, h, mi, s, ns int) *time.Time {
		x := time.Date(2026, 12, d, h, mi, s, ns, vn)
		return &x
	}
	nov :=func(d int) *time.Time { x := time.Date(2026, 11, d, 0, 0, 0, 0, vn); return &x }

	// batchItems gắn mọi phần vào NVL id 1: có nó trước, NVL thứ hai (combo) mới ra id khác.
	if err := db.FirstOrCreate(&models.Material{}, models.Material{Code: "M1", Name: "M1"}).Error; err != nil {
		t.Fatalf("material 1: %v", err)
	}
	m2 := &models.Material{Code: "XK-M2", Name: "XK M2"}
	if err := db.Create(m2).Error; err != nil {
		t.Fatalf("material 2: %v", err)
	}

	// ship đưa đơn của it sang seller status st, xuất kho lúc handed (nil = còn ở xưởng).
	ship := func(it *models.OrderItem, st models.SellerStatus, handed *time.Time) {
		t.Helper()
		fields := map[string]interface{}{"seller_status": st}
		if handed != nil {
			fields["handed_over_at"] = norm(*handed)
		}
		if err := db.Model(&models.Order{}).Where("id = ?", it.OrderID).Updates(fields).Error; err != nil {
			t.Fatalf("ship order: %v", err)
		}
	}
	n := 0
	// part: một đơn một dòng, đã xuất kho lúc handed (nil = đơn còn ở xưởng).
	part := func(prefix string, handed *time.Time) *models.OrderItem {
		t.Helper()
		n++
		it := seedQueueItem(t, db, fmt.Sprintf("%s%02d_1/1", prefix, n), models.DesignReady)
		if err := db.Model(it).Update("internal_status", models.StatusQCPassed).Error; err != nil {
			t.Fatal(err)
		}
		if handed != nil {
			ship(it, models.SellerStatusHandedOff, handed)
		}
		return it
	}
	cancelLine := func(it *models.OrderItem) {
		t.Helper()
		if err := db.Model(&models.OrderItem{}).Where("id = ?", it.ID).Update("cancellation_status", models.CancellationApproved).Error; err != nil {
			t.Fatal(err)
		}
	}
	qcBatch := func(code string, items ...*models.OrderItem) *models.Batch {
		t.Helper()
		b := batchItems(t, db, code, items...)
		if err := db.Model(b).Update("status", models.StatusQCPassed).Error; err != nil {
			t.Fatal(err)
		}
		return b
	}

	// ---------- Sản phẩm (mã XKIT…, tách khỏi các phần của batch bên dưới) ----------
	itemCode := map[uint]string{}
	item := func(name string, handed *time.Time) *models.OrderItem {
		it := part("XKIT", handed)
		itemCode[it.ID] = name
		return it
	}
	item("truoc", at(1, 23, 59, 59, 999999000)) // 23:59:59,999999 hôm trước
	item("dau", at(2, 0, 0, 0, 0))              // 00:00:00 đúng
	item("giua", at(2, 12, 0, 0, 0))
	item("cuoi", at(2, 23, 59, 59, 999999000)) // giây cuối ngày
	item("ke", at(3, 0, 0, 0, 0))              // 00:00 ngày kế: KHÔNG
	item("xuong", nil)                         // còn ở xưởng (Đã QC chờ xuất kho)
	shipped := item("dagui", at(2, 8, 0, 0, 0))
	ship(shipped, models.SellerStatusShipped, nil) // sau đó THE đã gửi đi: mốc xuất kho giữ nguyên
	// Đơn 2 dòng xuất kho hôm nay, một dòng đã huỷ: chỉ đếm dòng còn sống.
	live := item("huy-con", at(2, 9, 0, 0, 0))
	dead := &models.OrderItem{OrderID: live.OrderID, InternalCode: "XKIT-huy_2/2", SKUCode: "SKU-1", Quantity: 1, LineNo: 2}
	if err := db.Create(dead).Error; err != nil {
		t.Fatal(err)
	}
	itemCode[dead.ID] = "huy-da-huy"
	cancelLine(dead)
	// Combo: MỘT dòng, hai phần ở hai batch (hai NVL) — một sản phẩm.
	combo := item("combo", at(2, 10, 0, 0, 0))
	comboA := qcBatch("#XK-COMBO-A", combo)
	comboB := &models.Batch{Code: "#XK-COMBO-B", MaterialID: m2.ID, Status: models.StatusQCPassed}
	if err := db.Create(comboB).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.BatchItem{BatchID: comboB.ID, OrderItemID: combo.ID, MaterialID: m2.ID, Status: models.StatusQCPassed}).Error; err != nil {
		t.Fatal(err)
	}

	// ---------- Batch (phần mã XKB…) ----------
	batchCode := map[uint]string{comboA.ID: "COMBO-A", comboB.ID: "COMBO-B"}
	mk := func(name string, items ...*models.OrderItem) *models.Batch {
		b := qcBatch("#XK-"+name, items...)
		batchCode[b.ID] = name
		return b
	}
	mk("DAY", part("XKB", at(2, 0, 0, 0, 0)), part("XKB", at(2, 12, 0, 0, 0)))
	// Phần đầu xuất hôm trước, phần cuối 23:59:59,999999 hôm nay: batch xuất kho HÔM NAY.
	mk("SPAN", part("XKB", at(1, 23, 59, 59, 999999000)), part("XKB", at(2, 23, 59, 59, 999999000)))
	mk("PREV", part("XKB", at(1, 23, 59, 59, 999999000)))
	mk("NEXT", part("XKB", at(3, 0, 0, 0, 0)))
	// Mới xuất một phần: còn trong xưởng (chặng Đã QC), không phải xuất kho.
	mk("PARTIAL", part("XKB", at(2, 10, 0, 0, 0)), part("XKB", nil))
	// Phần huỷ ở QC: một của đơn còn ở xưởng, một của đơn xuất kho NGÀY MAI — cả hai
	// không giữ batch lại và không đẩy mốc xuất kho của batch sang ngày mai.
	scrapLater, scrapInShop := part("XKB", at(3, 5, 0, 0, 0)), part("XKB", nil)
	scrap := mk("SCRAP", part("XKB", at(2, 11, 0, 0, 0)), scrapLater, scrapInShop)
	if err := db.Model(&models.BatchItem{}).Where("batch_id = ? AND order_item_id IN ?", scrap.ID, []uint{scrapLater.ID, scrapInShop.ID}).
		Update("scrapped_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	// Dòng đơn huỷ (đơn của nó xuất kho ngày mai): không tính.
	cancelledLater := part("XKB", at(3, 1, 0, 0, 0))
	cancelLine(cancelledLater)
	mk("CANCEL", part("XKB", at(2, 7, 0, 0, 0)), cancelledLater)
	// Batch đã đóng (huỷ batch) và batch chưa QC xong: chặng CLOSED / CUT, không phải xuất kho.
	closed := mk("CLOSED", part("XKB", at(2, 9, 0, 0, 0)))
	if err := db.Model(closed).Update("closed_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	cut := mk("CUT", part("XKB", at(2, 9, 0, 0, 0)))
	if err := db.Model(cut).Update("status", models.StatusCut).Error; err != nil {
		t.Fatal(err)
	}
	// Đã gửi đi / đã giao vẫn là đã xuất kho, theo mốc xuất kho (không theo ngày THE quét).
	s1, s2 := part("XKB", at(2, 6, 0, 0, 0)), part("XKB", at(2, 5, 0, 0, 0))
	ship(s1, models.SellerStatusShipped, nil)
	ship(s2, models.SellerStatusDelivered, nil)
	mk("SHIP", s1, s2)

	ptr := func(x *time.Time) *time.Time {
		if x == nil {
			return nil
		}
		y := norm(*x)
		return &y
	}
	page := Page{Page: 1, PageSize: 200}
	items := func(from, before *time.Time) []string {
		t.Helper()
		f := ItemFilter{Page: page, Search: "xkit", HandedOver: true, HandedOverFrom: ptr(from), HandedOverBefore: ptr(before)}
		rows, total, err := (&OrderItemRepository{db: db}).List(f)
		if err != nil {
			t.Fatalf("items: %v", err)
		}
		if int(total) != len(rows) {
			t.Errorf("items total=%d rows=%d", total, len(rows))
		}
		got := map[string]bool{}
		for _, r := range rows {
			got[itemCode[r.ID]] = true
		}
		return sortedKeys(got)
	}
	repo := &BatchRepository{db: db}
	exported := map[string]bool{BatchStageHandedOff: true, BatchStageShipped: true, BatchStageDelivered: true}
	batches := func(f BatchFilter) []string {
		t.Helper()
		f.Page = page
		rows, total, err := repo.List(f)
		if err != nil {
			t.Fatalf("batches: %v", err)
		}
		if int(total) != len(rows) {
			t.Errorf("batches total=%d rows=%d", total, len(rows))
		}
		got := map[string]bool{}
		for _, r := range rows {
			if (f.HandedOverFrom != nil || f.HandedOverBefore != nil) && !exported[r.Stage] {
				t.Errorf("batch %s (chặng %s) lọt vào bộ lọc xuất kho", r.Code, r.Stage)
			}
			got[batchCode[r.ID]] = true
		}
		return sortedKeys(got)
	}

	day2, day3 := at(2, 0, 0, 0, 0), at(3, 0, 0, 0, 0)
	cases := []struct {
		name         string
		from, before *time.Time
		items        []string
		batches      []string
	}{
		{
			"hôm nay 02/12 (giờ VN)", day2, day3,
			set("dau", "giua", "cuoi", "dagui", "huy-con", "combo"),
			set("DAY", "SPAN", "SCRAP", "CANCEL", "SHIP", "COMBO-A", "COMBO-B"),
		},
		{
			"hôm qua 01/12", at(1, 0, 0, 0, 0), day2,
			set("truoc"),
			set("PREV"),
		},
		{
			// 7 ngày qua tính tới hết 02/12: 26/11 00:00 → 03/12 00:00.
			"7 ngày 26/11–02/12", nov(26), day3,
			set("truoc", "dau", "giua", "cuoi", "dagui", "huy-con", "combo"),
			set("DAY", "SPAN", "PREV", "SCRAP", "CANCEL", "SHIP", "COMBO-A", "COMBO-B"),
		},
		{"chỉ có Từ (03/12)", day3, nil, set("ke"), set("NEXT")},
	}
	for _, tc := range cases {
		if got := items(tc.from, tc.before); !sameSet(got, tc.items) {
			t.Errorf("sản phẩm %s: got %v, want %v", tc.name, got, tc.items)
		}
		got := batches(BatchFilter{HandedOverFrom: ptr(tc.from), HandedOverBefore: ptr(tc.before)})
		if !sameSet(got, tc.batches) {
			t.Errorf("batch %s: got %v, want %v", tc.name, got, tc.batches)
		}
		// Ô Tổng quan mở /batches?status=HANDED_OFF,SHIPPED,DELIVERED&handed_from…: cùng tập.
		withStage := batches(BatchFilter{
			HandedOverFrom: ptr(tc.from), HandedOverBefore: ptr(tc.before),
			Stages: []string{BatchStageHandedOff, BatchStageShipped, BatchStageDelivered},
		})
		if !sameSet(withStage, tc.batches) {
			t.Errorf("batch %s + chặng xuất kho: got %v, want %v", tc.name, withStage, tc.batches)
		}
		// Bảng đếm chặng dưới cùng khoảng: chỉ ba chặng xuất kho có số, cộng lại đúng.
		counts, err := repo.StageCounts(BatchFilter{HandedOverFrom: ptr(tc.from), HandedOverBefore: ptr(tc.before)})
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for _, c := range counts {
			if !exported[c.Stage] {
				t.Errorf("stage-counts %s: chặng %s = %d, phải 0", tc.name, c.Stage, c.Count)
			}
			sum += c.Count
		}
		if int(sum) != len(tc.batches) {
			t.Errorf("stage-counts %s: tổng %d, want %d", tc.name, sum, len(tc.batches))
		}
	}

	// Combo: một sản phẩm dù có hai phần (đếm dòng, không đếm phần).
	if got := items(day2, day3); len(got) != 6 {
		t.Errorf("combo phải là 1 sản phẩm: %v", got)
	}
	// Không có khoảng: lọc xuất kho tắt, mọi batch (kể cả PARTIAL, CLOSED, CUT) vẫn ra.
	if got := batches(BatchFilter{}); len(got) != 12 {
		t.Errorf("không lọc: %d batch %v, want 12", len(got), got)
	}
}

func TestExportedPeriod_ItemsAndBatches(t *testing.T) {
	checkExportedPeriod(t, newQueueTestDB(t), func(x time.Time) time.Time { return x.UTC() })
}

func TestExportedPeriod_ItemsAndBatchesPostgres(t *testing.T) {
	db := openHandoverPG(t)
	migrateMultiPG(t, db)
	if err := db.Create(&models.Seller{Code: "S1", Name: "S1"}).Error; err != nil {
		t.Fatalf("seller: %v", err)
	}
	if err := db.Create(&models.Material{Code: "M1", Name: "M1"}).Error; err != nil {
		t.Fatalf("material: %v", err)
	}
	checkExportedPeriod(t, db, func(x time.Time) time.Time { return x })
}
