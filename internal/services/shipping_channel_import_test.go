package services

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// The "Dịch vụ gửi" column, in the order import (Import đơn) and in the label
// import (Hành trình → Gắn mã từ Excel, next to "Link label").

func channelRow(storeOrderID, image, channel string) ImportRow {
	r := row(storeOrderID, image)
	r.ShippingChannel = channel
	return r
}

func errorsByRow(errs []models.ImportError) map[int]models.ImportError {
	out := map[int]models.ImportError{}
	for _, e := range errs {
		out[e.RowNumber] = e
	}
	return out
}

// Valid, blank, unknown, retired and disagreeing values, judged per ORDER: a bad
// order is refused whole (every one of its rows), good ones commit with the
// stated channel or the rule's.
func TestImport_ChannelColumn(t *testing.T) {
	db := newImportDB(t)
	the, gke, _ := seedTestChannels(t, db)
	svc := importSvc(db)
	actor := Actor{ID: 1, Role: models.RoleOps}

	rows := []ImportRow{
		channelRow("A", "A1", " gke "), // 1: stated (case / spaces don't matter)
		channelRow("A", "A2", ""),      // 2: blank on the 2nd row of the same order — fine
		channelRow("B", "B1", ""),      // 3: blank → the rule (THE)
		channelRow("C", "C1", "XYZ"),   // 4: unknown
		channelRow("C", "C2", ""),      // 5: same order → refused too
		channelRow("D", "D1", "GKE"),   // 6: disagree…
		channelRow("D", "D2", "THE"),   // 7: …with this one
		channelRow("E", "E1", "cũ"),    // 8: retired channel
	}
	prev, err := svc.Preview(actor, 1, "XLSX", "f.xlsx", rows, HeaderReport{})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	errs := errorsByRow(prev.Errors)
	if prev.ValidRows != 3 || len(errs) != 5 {
		t.Fatalf("valid=%d errors=%+v, want 3 valid (A×2, B) and rows 4-8 refused", prev.ValidRows, prev.Errors)
	}
	if e := errs[4]; e.ErrorCode != codeChannelUnknown || e.Message != `Dịch vụ gửi "XYZ" không có trong danh mục Đơn vị gửi` || e.Field != "Dịch vụ gửi" {
		t.Errorf("row 4 = %+v", e)
	}
	if e := errs[5]; e.ErrorCode != codeChannelUnknown || !strings.Contains(e.Message, "Dòng 4") {
		t.Errorf("row 5 (same order) = %+v", e)
	}
	for _, n := range []int{6, 7} {
		if e := errs[n]; e.ErrorCode != codeChannelConflict || !strings.Contains(e.Message, "GKE / THE") {
			t.Errorf("row %d = %+v", n, e)
		}
	}
	if e := errs[8]; e.ErrorCode != codeChannelInactive {
		t.Errorf("row 8 = %+v", e)
	}

	if _, err := svc.Commit(actor, prev.ImportJobID); err != nil {
		t.Fatalf("commit: %v", err)
	}
	orders := loadOrders(t, db, 1)
	if len(orders) != 2 {
		t.Fatalf("%d orders, want A and B only", len(orders))
	}
	a, b := orderByStoreID(t, orders, "A"), orderByStoreID(t, orders, "B")
	if len(a.Items) != 2 {
		t.Fatalf("order A has %d items, want 2", len(a.Items))
	}
	wantChannel(t, db, a.ID, gke, true, "A stated GKE")
	wantChannel(t, db, b.ID, the, false, "B blank")
}

// A seller's own upload never states the forwarder: the cell is ignored (no
// error), the order gets the rule's channel.
func TestImport_ChannelColumn_IgnoredForSellers(t *testing.T) {
	db := newImportDB(t)
	the, _, _ := seedTestChannels(t, db)
	svc := importSvc(db)
	seller := Actor{ID: 9, Role: models.RoleSeller, SellerID: uintp(1)}
	prev, err := svc.Preview(seller, 1, "XLSX", "f.xlsx", []ImportRow{channelRow("S", "S1", "XYZ")}, HeaderReport{})
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("preview: %+v %v", prev, err)
	}
	if _, err := svc.Commit(seller, prev.ImportJobID); err != nil {
		t.Fatalf("commit: %v", err)
	}
	o := orderByStoreID(t, loadOrders(t, db, 1), "S")
	wantChannel(t, db, o.ID, the, false, "seller upload")
}

func uintp(n uint) *uint { return &n }

// A channel renamed between preview and commit: the commit refuses instead of
// silently dropping what the file stated.
func TestImport_ChannelRenamedBeforeCommit(t *testing.T) {
	db := newImportDB(t)
	_, gke, _ := seedTestChannels(t, db)
	svc := importSvc(db)
	prev, err := svc.Preview(Actor{ID: 1}, 1, "XLSX", "f.xlsx", []ImportRow{channelRow("R", "R1", "GKE")}, HeaderReport{})
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("preview: %+v %v", prev, err)
	}
	db.Model(gke).Update("name", "GKE Express")
	if _, err := svc.Commit(Actor{ID: 1}, prev.ImportJobID); status(err) != http.StatusUnprocessableEntity {
		t.Fatalf("commit after rename: %v, want 422", err)
	}
	if n := len(loadOrders(t, db, 1)); n != 0 {
		t.Fatalf("%d orders created", n)
	}
}

// The workshop's template carries the column and its header parses back; the
// seller's copy does not have it and is still clean.
func TestOrderImportTemplate_ChannelColumn(t *testing.T) {
	svc := &ImportService{}
	data, _, err := svc.OrderImportTemplateXLSX()
	if err != nil {
		t.Fatal(err)
	}
	rows, hdr, err := ParseXLSX(bytes.NewReader(data))
	if err != nil || !hdr.Has(fChannel) || len(rows) != 2 {
		t.Fatalf("template: present=%v rows=%d %v", hdr.Present, len(rows), err)
	}
	data, _, err = svc.SellerOrderImportTemplateXLSX()
	if err != nil {
		t.Fatal(err)
	}
	rows, hdr, err = ParseXLSX(bytes.NewReader(data))
	if err != nil || hdr.Has(fChannel) || len(hdr.Missing) != 0 || len(hdr.Unknown) != 0 || len(rows) != 2 {
		t.Fatalf("seller template: %+v rows=%d %v", hdr, len(rows), err)
	}
	// Header spellings people actually type.
	for _, h := range []string{"Dịch vụ gửi", "dich vu gui", "Đơn vị gửi", "Dịch vụ gửi (nếu có)", "shipping_channel"} {
		if f, ok := headerToField[headerKey(h)]; !ok || f.id != fChannel {
			t.Errorf("header %q not mapped to Dịch vụ gửi", h)
		}
	}
}

// "Xuất theo mẫu import" writes a STATED channel and leaves a derived one blank,
// so importing the file back recreates the same channel state.
func TestExportItemsAsImport_KeepsStatedChannel(t *testing.T) {
	db := newImportDB(t)
	the, gke, _ := seedTestChannels(t, db)
	imp := importSvc(db)
	prev, err := imp.Preview(Actor{ID: 1}, 1, "XLSX", "f.xlsx",
		[]ImportRow{channelRow("X1", "X1", "GKE"), channelRow("X2", "X2", "")}, HeaderReport{})
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("seed preview: %+v %v", prev, err)
	}
	if _, err := imp.Commit(Actor{ID: 1}, prev.ImportJobID); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	orders := &OrderService{repo: repositories.New(db), audit: imp.audit}
	out, _, err := orders.ExportItemsAsImportXLSX(Actor{ID: 1, Role: models.RoleTechnician}, repositories.ItemFilter{})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	back, hdr, err := ParseXLSX(bytes.NewReader(out))
	if err != nil || len(hdr.Unknown) != 0 || !hdr.Has(fChannel) {
		t.Fatalf("parse export: %+v %v", hdr, err)
	}
	got := map[string]string{}
	for _, r := range back {
		got[r.StoreOrderID] = r.ShippingChannel
	}
	if got["X1"] != "GKE" || got["X2"] != "" {
		t.Fatalf("exported Dịch vụ gửi = %v, want X1=GKE, X2 blank", got)
	}
	prev, err = imp.Preview(Actor{ID: 1}, 1, "XLSX", "back.xlsx", back, hdr)
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("re-import preview: %+v %v", prev, err)
	}
	if _, err := imp.Commit(Actor{ID: 1}, prev.ImportJobID); err != nil {
		t.Fatalf("re-import commit: %v", err)
	}
	all := loadOrders(t, db, 1)
	if len(all) != 4 {
		t.Fatalf("%d orders, want 4", len(all))
	}
	wantChannel(t, db, all[2].ID, gke, true, "re-imported X1")
	wantChannel(t, db, all[3].ID, the, false, "re-imported X2")
}

// ---------- label import (Gắn mã từ Excel) ----------

func TestTrackingImport_ChannelColumnParses(t *testing.T) {
	file, err := ParseTrackingCSVFile(strings.NewReader("Mã đơn,Link label,Dịch vụ gửi\nA1," + lblA + ",GKE\n"))
	if err != nil || file.Rows[0].Channel != "GKE" || file.Rows[0].LabelURL != lblA {
		t.Fatalf("parse: %+v %v", file, err)
	}
	// A file with only the order and the channel is a valid file: a bulk pick.
	file, err = ParseTrackingCSVFile(strings.NewReader("OrderID,Dịch vụ gửi\nA1,THE\n"))
	if err != nil || len(file.Rows) != 1 || file.Rows[0].Channel != "THE" {
		t.Fatalf("channel-only file: %+v %v", file, err)
	}
	// The downloadable template carries the column and parses back.
	data, _, err := (&OrderService{}).TrackingImportTemplateXLSX()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ParseTrackingXLSX(bytes.NewReader(data))
	if err != nil || rows[1].Channel != "GKE" {
		t.Fatalf("template: %+v %v", rows, err)
	}
}

func TestTrackingImport_ChannelPreviewAndCommit(t *testing.T) {
	db, svc := newTrackingImportFixture(t)
	the, gke, _ := seedTestChannels(t, db)
	a := seedLabelOrder(t, svc, "100001", "SO-A", "")
	b := seedLabelOrder(t, svc, "100002", "SO-B", "")
	c := seedLabelOrder(t, svc, "100003", "SO-C", "")
	d := seedLabelOrder(t, svc, "100004", "SO-D", "")
	e := seedLabelOrder(t, svc, "100005", "SO-E", "")
	backfill(t, db)
	db.Model(d).Updates(map[string]interface{}{"shipping_channel_id": the.ID, "shipping_channel_explicit": true})
	db.Model(e).Updates(map[string]interface{}{"shipping_channel_id": the.ID, "shipping_channel_explicit": true})

	prev, err := svc.PreviewTrackingImport(csActor, []TrackingImportRow{
		{Row: 1, OrderKey: "100001", LabelURL: lblA, Channel: "gke"},
		{Row: 2, OrderKey: "100002", LabelURL: lblB, Channel: "Nope"},
		{Row: 3, OrderKey: "100003", Channel: "GKE"},
		{Row: 4, OrderKey: "100003", Channel: "THE"},
		{Row: 5, OrderKey: "100004", Channel: "THE"},
		{Row: 6, OrderKey: "100005", Channel: "GKE"},
	}, nil, nil)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	byOrder := map[uint]TrackingImportMatch{}
	for _, m := range prev.Matches {
		byOrder[m.OrderID] = m
	}
	if m := byOrder[a.ID]; m.ChannelAction != TrackingActionAssign || m.ShippingChannelID == nil || *m.ShippingChannelID != gke.ID || m.Channel != "GKE" {
		t.Errorf("A = %+v", m)
	}
	if m := byOrder[d.ID]; m.ChannelAction != TrackingActionUnchanged {
		t.Errorf("D (same stated channel) = %+v", m)
	}
	if m := byOrder[e.ID]; m.ChannelAction != TrackingActionOverwrite || m.CurrentChannel != "THE" {
		t.Errorf("E (different stated channel) = %+v", m)
	}
	if _, ok := byOrder[b.ID]; ok {
		t.Error("B with an unknown channel must not be a match")
	}
	if _, ok := byOrder[c.ID]; ok {
		t.Error("C with two channels must not be a match")
	}
	codes := map[int]string{}
	for _, is := range prev.Issues {
		codes[is.Row] = is.Code
		if is.Row == 2 && is.Reason != `Dịch vụ gửi "Nope" không có trong danh mục Đơn vị gửi` {
			t.Errorf("row 2 reason = %q", is.Reason)
		}
	}
	if codes[2] != TrackingIssueBadChannel || codes[3] != TrackingIssueConflict || codes[4] != TrackingIssueConflict {
		t.Errorf("issues = %+v", prev.Issues)
	}
	if s := prev.Summary; s.ChannelAssign != 1 || s.ChannelOverwrite != 1 || s.ChannelUnchanged != 1 {
		t.Errorf("summary = %+v", s)
	}

	res, err := svc.CommitTrackingImport(csActor, TrackingImportCommitInput{Assignments: []TrackingAssignment{
		{OrderID: a.ID, LabelURL: lblA, ShippingChannelID: &gke.ID},
		{OrderID: e.ID, ShippingChannelID: &gke.ID},
		{OrderID: b.ID, ShippingChannelID: uintp(9999)},
	}})
	if err != nil || res.Updated != 2 || len(res.Failed) != 1 || res.Failed[0].OrderID != b.ID {
		t.Fatalf("commit: %+v %v", res, err)
	}
	wantChannel(t, db, a.ID, gke, true, "A stated by the file")
	wantChannel(t, db, e.ID, gke, true, "E overwritten (operator opted in)")
	wantChannel(t, db, b.ID, the, false, "B untouched")
}
