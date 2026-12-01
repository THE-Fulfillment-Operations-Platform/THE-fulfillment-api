package services

import (
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// "Đơn vị gửi": how each write path keeps an order's channel, what the scan box
// and the lists show, and the guards on the list itself.

const oneDriveLabel = "https://1drv.ms/b/s!AbCdEf"

// seedTestChannels creates the two channels the migration seeds (THE default,
// GKE by gkelogistics.com) plus a retired one — reusing a channel of that name
// the fixture already has (newImportDB seeds THE).
func seedTestChannels(t *testing.T, db *gorm.DB) (the, gke, retired *models.ShippingChannel) {
	t.Helper()
	the = &models.ShippingChannel{Name: "THE", Color: "blue", Domains: models.DomainList{}, IsDefaultNoLabel: true, IsActive: true, SortOrder: 10}
	gke = &models.ShippingChannel{Name: "GKE", Color: "orange", Domains: models.DomainList{"gkelogistics.com"}, IsActive: true, SortOrder: 20}
	retired = &models.ShippingChannel{Name: "Cũ", Color: "slate", Domains: models.DomainList{"old-forwarder.com"}, IsActive: true, SortOrder: 30}
	for _, c := range []*models.ShippingChannel{the, gke, retired} {
		if err := db.Where("name = ?", c.Name).FirstOrCreate(c).Error; err != nil {
			t.Fatalf("seed channel %s: %v", c.Name, err)
		}
	}
	if err := db.Model(retired).Update("is_active", false).Error; err != nil {
		t.Fatal(err)
	}
	retired.IsActive = false
	return the, gke, retired
}

func backfill(t *testing.T, db *gorm.DB) {
	t.Helper()
	if _, err := repositories.BackfillShippingChannels(db); err != nil {
		t.Fatalf("backfill: %v", err)
	}
}

// orderChannel reads an order's channel columns straight from the table.
func orderChannel(t *testing.T, db *gorm.DB, orderID uint) (*uint, bool) {
	t.Helper()
	var o models.Order
	if err := db.Select("id", "shipping_channel_id", "shipping_channel_explicit").First(&o, orderID).Error; err != nil {
		t.Fatalf("load order %d: %v", orderID, err)
	}
	return o.ShippingChannelID, o.ShippingChannelExplicit
}

func wantChannel(t *testing.T, db *gorm.DB, orderID uint, want *models.ShippingChannel, wantExplicit bool, step string) {
	t.Helper()
	id, explicit := orderChannel(t, db, orderID)
	switch {
	case want == nil && id != nil:
		t.Fatalf("%s: channel %d, want none (Chưa rõ)", step, *id)
	case want != nil && (id == nil || *id != want.ID):
		t.Fatalf("%s: channel %v, want %s (%d)", step, id, want.Name, want.ID)
	}
	if explicit != wantExplicit {
		t.Fatalf("%s: explicit = %v, want %v", step, explicit, wantExplicit)
	}
}

func commitLabel(t *testing.T, svc *OrderService, orderID uint, label string) {
	t.Helper()
	res, err := svc.CommitTrackingImport(csActor, TrackingImportCommitInput{Assignments: []TrackingAssignment{{OrderID: orderID, LabelURL: label}}})
	if err != nil || res.Updated != 1 {
		t.Fatalf("commit label %s: %+v %v", label, res, err)
	}
}

// The link never moves the channel (01/12/2026): setting it on a GKE order
// leaves GKE, clearing it leaves GKE, and a legacy order with no channel stays
// "Chưa rõ" whatever its link's host.
func TestShippingChannel_LinkNeverChangesChannel(t *testing.T) {
	db, svc := newTrackingImportFixture(t)
	the, gke, _ := seedTestChannels(t, db)
	o := seedLabelOrder(t, svc, "100001", "SO-A", "")
	backfill(t, db)
	wantChannel(t, db, o.ID, the, false, "no label → THE by the backfill")

	if _, err := svc.SetShippingChannel(opsActor(), o.ID, SetShippingChannelInput{ShippingChannelID: &gke.ID}); err != nil {
		t.Fatalf("pick GKE: %v", err)
	}
	commitLabel(t, svc, o.ID, lblA)
	wantChannel(t, db, o.ID, gke, true, "GKE link added")
	commitLabel(t, svc, o.ID, oneDriveLabel) // a link of no known host on GKE: allowed
	wantChannel(t, db, o.ID, gke, true, "link replaced")
	if err := svc.ClearExternalLabel(opsActor(), o.ID); err != nil {
		t.Fatalf("clear: %v", err)
	}
	wantChannel(t, db, o.ID, gke, true, "link cleared")

	// Legacy: a GKE-host link and no channel — the backfill and the boot never
	// derive one any more.
	legacy := seedLabelOrder(t, svc, "100002", "SO-B", lblB)
	backfill(t, db)
	wantChannel(t, db, legacy.ID, nil, false, "legacy labelled order")
}

// A pick must agree with the order's link: THE on an order with a link, or a
// channel other than the one the link's host belongs to, is refused.
func TestSetShippingChannel_MustFitTheLink(t *testing.T) {
	db, svc := newTrackingImportFixture(t)
	the, gke, _ := seedTestChannels(t, db)
	post := &models.ShippingChannel{Name: "Bưu điện", Color: "green", Domains: models.DomainList{}, IsActive: true, SortOrder: 40}
	if err := db.Create(post).Error; err != nil {
		t.Fatal(err)
	}
	legacy := seedLabelOrder(t, svc, "100001", "SO-A", lblA) // GKE host, no channel
	pick := func(id uint) error {
		_, err := svc.SetShippingChannel(opsActor(), legacy.ID, SetShippingChannelInput{ShippingChannelID: &id})
		return err
	}
	if err := pick(the.ID); status(err) != http.StatusUnprocessableEntity || !strings.Contains(err.Error(), msgTHEWithLink) {
		t.Errorf("THE on a labelled order: %v", err)
	}
	if err := pick(post.ID); status(err) != http.StatusUnprocessableEntity ||
		!strings.Contains(err.Error(), "Link label là của GKE nhưng Dịch vụ gửi ghi Bưu điện") {
		t.Errorf("Bưu điện on a GKE link: %v", err)
	}
	wantChannel(t, db, legacy.ID, nil, false, "after refused picks")
	if err := pick(gke.ID); err != nil {
		t.Fatalf("GKE on a GKE link: %v", err)
	}
	wantChannel(t, db, legacy.ID, gke, true, "picked GKE")
	// Without a link anything active goes, THE included.
	plain := seedLabelOrder(t, svc, "100002", "SO-B", "")
	if _, err := svc.SetShippingChannel(opsActor(), plain.ID, SetShippingChannelInput{ShippingChannelID: &the.ID}); err != nil {
		t.Fatalf("THE without a link: %v", err)
	}
	wantChannel(t, db, plain.ID, the, true, "THE without a link")
}

func TestSetShippingChannel_Guards(t *testing.T) {
	db, svc := newTrackingImportFixture(t)
	_, gke, retired := seedTestChannels(t, db)
	o := seedLabelOrder(t, svc, "100001", "SO-A", oneDriveLabel)

	pick := func(a Actor, in SetShippingChannelInput) int {
		_, err := svc.SetShippingChannel(a, o.ID, in)
		return status(err)
	}
	gkeIn := SetShippingChannelInput{ShippingChannelID: &gke.ID}
	// The label station (ship queue "Thao tác") may pick; CS and designers may not.
	if got := pick(Actor{ID: 5, Role: models.RoleCS}, gkeIn); got != http.StatusForbidden {
		t.Errorf("CS: status %d, want 403", got)
	}
	if got := pick(Actor{ID: 6, Role: models.RoleDesigner}, gkeIn); got != http.StatusForbidden {
		t.Errorf("designer: status %d, want 403", got)
	}
	if got := pick(Actor{ID: 7, Role: models.RoleOps, Perms: map[string]bool{models.View(models.FeatShipQueue): true}}, gkeIn); got != http.StatusForbidden {
		t.Errorf("ship queue view only: status %d, want 403", got)
	}
	if got := pick(opsActor(), SetShippingChannelInput{ShippingChannelID: &retired.ID}); got != http.StatusUnprocessableEntity {
		t.Errorf("retired channel: status %d, want 422", got)
	}
	missing := uint(9999)
	if got := pick(opsActor(), SetShippingChannelInput{ShippingChannelID: &missing}); got != http.StatusUnprocessableEntity {
		t.Errorf("unknown channel: status %d, want 422", got)
	}
	if got := pick(opsActor(), SetShippingChannelInput{}); got != http.StatusBadRequest {
		t.Errorf("no channel id: status %d, want 400", got)
	}
	if _, err := svc.SetShippingChannel(opsActor(), 424242, gkeIn); status(err) != http.StatusNotFound {
		t.Errorf("missing order: %v, want 404", err)
	}
	wantChannel(t, db, o.ID, nil, false, "after refused picks")

	packing := Actor{ID: 8, Role: models.RolePacking}
	for i := 0; i < 2; i++ { // the second, identical pick writes nothing
		if got := pick(packing, gkeIn); got != 0 {
			t.Fatalf("packing pick: status %d", got)
		}
	}
	wantChannel(t, db, o.ID, gke, true, "picked by packing")
	var audits int64
	db.Model(&models.AuditLog{}).Where("action = ? AND entity_id = ?", "ORDER_SHIPPING_CHANNEL_SET", o.ID).Count(&audits)
	if audits != 1 {
		t.Errorf("%d audit entries, want 1 (a repeated pick is no change)", audits)
	}
}

// The scan box gets the channel's name and colour, or channel_unknown.
func TestLabelScan_ChannelPayload(t *testing.T) {
	db := newHandoffDB(t)
	svc := newPackingService(db, newSync(t, db, newFakeProvider()))
	_, gke, _ := seedTestChannels(t, db)
	gkeOrder := seedOrderForShipping(t, db, "100001", models.StatusQCPassed)
	db.Model(gkeOrder).Updates(map[string]interface{}{"external_label_url": "https://file.gkelogistics.com/labels/X.pdf", "shipping_channel_id": gke.ID})
	seedOrderForShipping(t, db, "100002", models.StatusQCPassed)
	unknown := seedOrderForShipping(t, db, "100003", models.StatusQCPassed) // legacy: link, no channel
	db.Model(unknown).Update("external_label_url", oneDriveLabel)
	backfill(t, db)

	scan := func(code string) *LabelScanResult {
		t.Helper()
		res, err := svc.LabelScan(opsActor(), code)
		if err != nil {
			t.Fatalf("scan %s: %v", code, err)
		}
		return res
	}
	if r := scan("100001"); r.ShippingChannelID == nil || *r.ShippingChannelID != gke.ID || r.ShippingChannelName != "GKE" ||
		r.ShippingChannelColor != "orange" || r.ChannelUnknown || r.ShippingChannelExplicit {
		t.Fatalf("GKE order: %+v", r.ChannelView)
	}
	if r := scan("100002_1"); r.ShippingChannelName != "THE" || r.ShippingChannelColor != "blue" || r.ChannelUnknown {
		t.Fatalf("no-label order: %+v", r.ChannelView)
	}
	r := scan("100003")
	if !r.ChannelUnknown || r.ShippingChannelID != nil || r.ShippingChannelName != "" || !r.HasExternalLabel {
		t.Fatalf("OneDrive order: %+v", r)
	}
	// The operator picks GKE in the box; the next scan says so.
	orders := newOrderService(db)
	if _, err := orders.SetShippingChannel(Actor{ID: 4, Role: models.RoleShipping}, unknown.ID,
		SetShippingChannelInput{ShippingChannelID: &gke.ID}); err != nil {
		t.Fatalf("pick: %v", err)
	}
	if r := scan("100003"); r.ChannelUnknown || r.ShippingChannelName != "GKE" || !r.ShippingChannelExplicit {
		t.Fatalf("after the pick: %+v", r.ChannelView)
	}
}

// ?channel=<id>|unknown on the Đơn hàng / Sản phẩm list and its Excel export,
// which also gains the "Đơn vị gửi" column.
func TestItemsFilter_Channel(t *testing.T) {
	fx := newJourneyFixture(t)
	if err := fx.db.AutoMigrate(&models.SKU{}, &models.SKUMaterial{}, &models.BatchLink{}, &models.BatchItem{}, &models.Batch{}, &models.Material{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	the, gke, _ := seedTestChannels(t, fx.db)
	fx.seed(t, journeySeed{code: "300001", store: "C-1", status: models.SellerStatusProduction, qty: []int{1, 1}})
	g := fx.seed(t, journeySeed{code: "300002", store: "C-2", status: models.SellerStatusProduction, qty: []int{1}})
	u := fx.seed(t, journeySeed{code: "300003", store: "C-3", status: models.SellerStatusProduction, qty: []int{1}})
	fx.db.Model(g).Updates(map[string]interface{}{"external_label_url": "https://file.gkelogistics.com/l.pdf", "shipping_channel_id": gke.ID})
	fx.db.Model(u).Update("external_label_url", oneDriveLabel) // legacy: link, no channel
	backfill(t, fx.db)

	export := func(f repositories.ChannelFilter) map[string]string {
		t.Helper()
		data, _, err := fx.svc.ItemsExportXLSX(repositories.ItemFilter{Channel: f})
		if err != nil {
			t.Fatalf("export %+v: %v", f, err)
		}
		_, _, rows := readJourneyExport(t, data)
		col := colIndex(t, rows[0], "Đơn vị gửi")
		out := map[string]string{}
		for _, r := range rows[1:] {
			v := ""
			if col < len(r) {
				v = r[col]
			}
			out[r[0]] = v
		}
		return out
	}
	all := export(repositories.ChannelFilter{})
	want := map[string]string{"300001_1": "THE", "300001_2": "THE", "300002_1": "GKE", "300003_1": "Chưa rõ"}
	if len(all) != len(want) {
		t.Fatalf("no filter = %v", all)
	}
	for code, ch := range want {
		if all[code] != ch {
			t.Errorf("%s: Đơn vị gửi = %q, want %q", code, all[code], ch)
		}
	}
	if got := export(repositories.ChannelFilter{ID: &gke.ID}); len(got) != 1 || got["300002_1"] != "GKE" {
		t.Errorf("channel=GKE → %v", got)
	}
	if got := export(repositories.ChannelFilter{ID: &the.ID}); len(got) != 2 {
		t.Errorf("channel=THE → %v", got)
	}
	if got := export(repositories.ChannelFilter{Unknown: true}); len(got) != 1 || got["300003_1"] != "Chưa rõ" {
		t.Errorf("channel=unknown → %v", got)
	}
	// The paged list uses the same filter.
	if rows, total, err := fx.svc.ListItems(repositories.ItemFilter{Channel: repositories.ChannelFilter{Unknown: true}}); err != nil || total != 1 || rows[0].InternalCode != "300003_1" {
		t.Errorf("list unknown: %d %v", total, err)
	}
	// And the query parameter parses as the handler reads it.
	if f := repositories.ParseChannelFilter(" Unknown "); !f.Unknown {
		t.Error("?channel=unknown not parsed")
	}
	if f := repositories.ParseChannelFilter("12"); f.ID == nil || *f.ID != 12 {
		t.Error("?channel=12 not parsed")
	}
	if f := repositories.ParseChannelFilter("abc"); f.ID != nil || f.Unknown {
		t.Error("?channel=abc must mean no filter")
	}
}

// The ship queue (QC results) filters by channel and shows it per order.
func TestQCResults_ChannelFilterAndView(t *testing.T) {
	db := newQCDB(t)
	repo := repositories.New(db)
	qc := &QCService{repo: repo, audit: &AuditService{repo: repo}}
	_, gke, _ := seedTestChannels(t, db)
	plain := seedQCResultOrder(t, db, "40001", models.StatusQCPassed)
	labelled := seedQCResultOrder(t, db, "40002", models.StatusQCPassed)
	unknown := seedQCResultOrder(t, db, "40003", models.StatusQCPassed)
	db.Model(labelled).Updates(map[string]interface{}{"external_label_url": "https://file.gkelogistics.com/q.pdf", "shipping_channel_id": gke.ID})
	db.Model(unknown).Update("external_label_url", oneDriveLabel) // legacy: link, no channel
	backfill(t, db)

	rows, _, total, err := qc.QCResults(repositories.QCResultFilter{State: "done", Channel: repositories.ChannelFilter{ID: &gke.ID}})
	if err != nil || total != 1 || rows[0].OrderID != labelled.ID || rows[0].ShippingChannelName != "GKE" || rows[0].ShippingChannelColor != "orange" {
		t.Fatalf("GKE filter: %d %+v %v", total, rows, err)
	}
	rows, summary, total, err := qc.QCResults(repositories.QCResultFilter{State: "done", Channel: repositories.ChannelFilter{Unknown: true}})
	if err != nil || total != 1 || rows[0].OrderID != unknown.ID || !rows[0].ChannelUnknown || summary.Orders != 1 {
		t.Fatalf("unknown filter: %d %+v %+v %v", total, rows, summary, err)
	}
	rows, _, _, _ = qc.QCResults(repositories.QCResultFilter{State: "done"})
	for _, r := range rows {
		if r.OrderID == plain.ID && r.ShippingChannelName != "THE" {
			t.Errorf("plain order shows %+v", r.ChannelView)
		}
	}
}

// Orders created by hand, by the open API or as a warranty re-ship get the
// rule's channel (no outside label → THE); a direct create may state one.
func TestShippingChannel_CreationPaths(t *testing.T) {
	t.Run("direct create", func(t *testing.T) {
		db := newImportDB(t)
		the, gke, retired := seedTestChannels(t, db)
		svc := newOrderService(db)
		in := DirectOrderInput{SellerID: 1, StoreOrderID: "D-1", ShippingName: "A", ShippingAddress1: "1 St", ShippingCountry: "US",
			Items: []DirectItemInput{{SKUCode: "TESTSKU", Quantity: 1, DesignURL: "https://x/d.png", MockupURL: "https://x/m.png"}}}
		o, err := svc.CreateOrderDirect(opsActor(), in)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		wantChannel(t, db, o.ID, the, false, "direct create")
		in.ShippingChannelID = &gke.ID
		o, err = svc.CreateOrderDirect(opsActor(), in)
		if err != nil {
			t.Fatalf("create stated: %v", err)
		}
		wantChannel(t, db, o.ID, gke, true, "direct create stated")
		in.ShippingChannelID = &retired.ID
		if _, err := svc.CreateOrderDirect(opsActor(), in); status(err) != http.StatusUnprocessableEntity {
			t.Fatalf("retired channel accepted: %v", err)
		}
	})
	t.Run("open API", func(t *testing.T) {
		db := newOpenDB(t)
		the, _, _ := seedTestChannels(t, db)
		res, err := openSvc(db).CreateOrder(sellerPrincipal(1, "S1"), "203.0.113.7", openOrder("API-1"))
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		var o models.Order
		db.Where("store_order_id = ?", res.Order.OrderID).First(&o)
		wantChannel(t, db, o.ID, the, false, "open API")
	})
	t.Run("warranty re-ship", func(t *testing.T) {
		db := newWarrantyDB(t)
		the, gke, _ := seedTestChannels(t, db)
		old := seedDelivered(t, db, "SON1", 1)
		db.Model(old).Updates(map[string]interface{}{"external_label_url": "https://file.gkelogistics.com/w.pdf", "shipping_channel_id": gke.ID})
		got, err := newOrderService(db).CreateWarranty(admin, old.ID, okInput())
		if err != nil {
			t.Fatalf("warranty: %v", err)
		}
		wantChannel(t, db, got.ID, the, false, "warranty order")
	})
}

// ---------- the list itself ----------

func channelSvc(db *gorm.DB) *ShippingChannelService {
	repo := repositories.New(db)
	return &ShippingChannelService{repo: repo, audit: &AuditService{repo: repo}}
}

func strp(s string) *string { return &s }
func boolp(b bool) *bool    { return &b }

// Creating a channel validates it — and, since 01/12/2026, assigns no order: a
// new domain only serves the link check, it never moves a "Chưa rõ" order.
func TestShippingChannelService_CreateValidates(t *testing.T) {
	db, orders := newTrackingImportFixture(t)
	_, _, _ = seedTestChannels(t, db)
	svc := channelSvc(db)
	o := seedLabelOrder(t, orders, "100001", "SO-A", oneDriveLabel)
	backfill(t, db)
	wantChannel(t, db, o.ID, nil, false, "legacy OneDrive order")

	if _, err := svc.Create(Actor{ID: 2, Role: models.RoleDesigner}, ShippingChannelInput{Name: strp("X")}); status(err) != http.StatusForbidden {
		t.Errorf("designer created a channel: %v", err)
	}
	for name, in := range map[string]ShippingChannelInput{
		"duplicate name (case)": {Name: strp("  gke ")},
		"blank name":            {Name: strp("   ")},
		"bad colour":            {Name: strp("X"), Color: strp("red")},
		"bad domain":            {Name: strp("X"), Domains: &[]string{"not a domain"}},
		"domain of GKE":         {Name: strp("X"), Domains: &[]string{"GKELogistics.com"}},
	} {
		if _, err := svc.Create(opsActor(), in); err == nil {
			t.Errorf("%s accepted", name)
		}
	}

	saved, err := svc.Create(opsActor(), ShippingChannelInput{Name: strp("  Bưu   điện "), Color: strp("green"),
		Domains: &[]string{"https://1drv.ms/b/x", "1DRV.ms"}, SortOrder: intp(25)})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if saved.Name != "Bưu điện" || len(saved.Domains) != 1 || saved.Domains[0] != "1drv.ms" || !saved.IsActive {
		t.Fatalf("saved = %+v", saved)
	}
	wantChannel(t, db, o.ID, nil, false, "still Chưa rõ after a channel with its domain exists")

	list, err := svc.List(true)
	if err != nil || len(list) != 4 || list[2].Name != "Bưu điện" || list[2].OrderCount != 0 {
		t.Fatalf("list = %+v %v", list, err)
	}
}

func intp(n int) *int { return &n }

// The no-label default only moves; the default can be neither unticked nor
// retired; a channel orders use cannot be deleted.
func TestShippingChannelService_DefaultAndDelete(t *testing.T) {
	db, orders := newTrackingImportFixture(t)
	the, gke, retired := seedTestChannels(t, db)
	svc := channelSvc(db)
	o := seedLabelOrder(t, orders, "100001", "SO-A", lblA)
	db.Model(o).Update("shipping_channel_id", gke.ID)

	if _, err := svc.Update(opsActor(), the.ID, ShippingChannelInput{IsDefaultNoLabel: boolp(false)}); status(err) != http.StatusConflict {
		t.Errorf("default unticked: %v", err)
	}
	if _, err := svc.Update(opsActor(), the.ID, ShippingChannelInput{IsActive: boolp(false)}); status(err) != http.StatusConflict {
		t.Errorf("default retired: %v", err)
	}
	if _, err := svc.Update(opsActor(), retired.ID, ShippingChannelInput{IsDefaultNoLabel: boolp(true)}); status(err) != http.StatusUnprocessableEntity {
		t.Errorf("retired channel made default: %v", err)
	}
	if _, err := svc.Update(opsActor(), gke.ID, ShippingChannelInput{IsDefaultNoLabel: boolp(true), Color: strp("teal")}); err != nil {
		t.Fatalf("move default to GKE: %v", err)
	}
	var defaults []models.ShippingChannel
	db.Where("is_default_no_label = ?", true).Find(&defaults)
	if len(defaults) != 1 || defaults[0].ID != gke.ID || defaults[0].Color != "teal" {
		t.Fatalf("defaults = %+v, want only GKE (teal)", defaults)
	}
	// Moving the default does not re-derive orders that already have a channel.
	wantChannel(t, db, o.ID, gke, false, "after moving the default")

	if err := svc.Delete(opsActor(), gke.ID); status(err) != http.StatusConflict {
		t.Errorf("deleted the default: %v", err)
	}
	if _, err := svc.Update(opsActor(), the.ID, ShippingChannelInput{IsDefaultNoLabel: boolp(true)}); err != nil {
		t.Fatalf("move default back: %v", err)
	}
	if err := svc.Delete(opsActor(), gke.ID); status(err) != http.StatusConflict {
		t.Errorf("deleted a channel an order uses: %v", err)
	}
	if _, err := svc.Update(opsActor(), gke.ID, ShippingChannelInput{IsActive: boolp(false)}); err != nil {
		t.Errorf("deactivating a used channel must work: %v", err)
	}
	wantChannel(t, db, o.ID, gke, false, "after GKE was retired")
	if err := svc.Delete(opsActor(), retired.ID); err != nil {
		t.Fatalf("delete unused: %v", err)
	}
	if err := svc.Delete(Actor{ID: 9, Role: models.RoleQC}, the.ID); status(err) != http.StatusForbidden {
		t.Errorf("QC deleted a channel: %v", err)
	}
	// A deleted channel's name is free again.
	if _, err := svc.Create(opsActor(), ShippingChannelInput{Name: strp("cũ")}); err != nil {
		t.Errorf("name of a deleted channel: %v", err)
	}
}
