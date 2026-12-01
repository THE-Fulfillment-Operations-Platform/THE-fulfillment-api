package services

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"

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
// order is refused whole (every one of its rows); a good one commits with the
// stated channel, explicit. On a workshop import the column is required
// (01/12/2026): an order whose rows are all blank is CHANNEL_MISSING.
func TestImport_ChannelColumn(t *testing.T) {
	db := newImportDB(t)
	the, gke, _ := seedTestChannels(t, db)
	svc := importSvc(db)
	actor := Actor{ID: 1, Role: models.RoleOps}

	rows := []ImportRow{
		channelRow("A", "A1", " gke "), // 1: stated (case / spaces don't matter)
		channelRow("A", "A2", ""),      // 2: blank on the 2nd row of the same order — fine
		channelRow("B", "B1", ""),      // 3: no value on any row of the order → CHANNEL_MISSING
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
	if prev.ValidRows != 2 || len(errs) != 6 {
		t.Fatalf("valid=%d errors=%+v, want 2 valid (A×2) and rows 3-8 refused", prev.ValidRows, prev.Errors)
	}
	if e := errs[3]; e.ErrorCode != codeChannelMissing || e.Message != "Chưa điền Dịch vụ gửi" || e.Field != "Dịch vụ gửi" {
		t.Errorf("row 3 = %+v", e)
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
	if len(orders) != 1 {
		t.Fatalf("%d orders, want A only", len(orders))
	}
	a := orderByStoreID(t, orders, "A")
	if len(a.Items) != 2 {
		t.Fatalf("order A has %d items, want 2", len(a.Items))
	}
	wantChannel(t, db, a.ID, gke, true, "A stated GKE")
	_ = the
}

// A workshop file without the "Dịch vụ gửi" column is refused once, for the whole
// file — by file upload (header row), by the paste/JSON path and by the
// multi-seller split — with the same Vietnamese message.
func TestImport_ChannelColumnMissing_HeaderError(t *testing.T) {
	db := newImportDB(t)
	svc := importSvc(db)
	ops := Actor{ID: 1, Role: models.RoleOps}
	wantHeaderErr := func(name string, err error) {
		t.Helper()
		if status(err) != http.StatusBadRequest || !strings.Contains(err.Error(), msgChannelColumnMissing) {
			t.Errorf("%s: %v, want 400 %q", name, err, msgChannelColumnMissing)
		}
	}
	if msgChannelColumnMissing != `File thiếu cột "Dịch vụ gửi" — thêm cột này, ghi đúng tên đơn vị trong Cài đặt → Đơn vị gửi (vd THE, GKE)` {
		t.Fatalf("message changed: %q", msgChannelColumnMissing)
	}

	// File upload: the template's header minus the channel column.
	header := orderImportTemplateHeaders[:len(orderImportTemplateHeaders)-1]
	sample := append([]string(nil), orderImportTemplateSample[0][:len(header)]...) // a copy: never touch the template
	sample[0], sample[12] = "S1", "TESTSKU"
	rows, hdr, err := rowsFromRecords("XLSX", [][]string{header, sample})
	if err != nil || hdr.Has(fChannel) {
		t.Fatalf("parse: %v %+v", err, hdr)
	}
	_, err = svc.Preview(ops, 1, "XLSX", "no-channel.xlsx", rows, hdr)
	wantHeaderErr("file upload", err)
	_, err = svc.PreviewBySellerColumn(ops, "XLSX", "no-channel.xlsx", rows, hdr)
	wantHeaderErr("multi-seller split", err)

	// Paste / JSON rows: no header row, so the key decides.
	var noKey ImportRow
	if err := json.Unmarshal([]byte(`{"ORDER ID":"J-1","MÃ SKU":"TESTSKU","SỐ LƯỢNG":1,"name":"A","Địa chỉ nhận":"1 St","Quốc Gia":"US",
		"DESIGN ORDER":"https://x/d.png","Mockup":"https://x/m.png"}`), &noKey); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Preview(ops, 1, "JSON", "paste", []ImportRow{noKey}, HeaderReport{})
	wantHeaderErr("JSON without the key", err)

	// The key present but blank is not a missing COLUMN: the order is CHANNEL_MISSING.
	var blankKey ImportRow
	if err := json.Unmarshal([]byte(`{"ORDER ID":"J-2","MÃ SKU":"TESTSKU","SỐ LƯỢNG":1,"name":"A","Địa chỉ nhận":"1 St","Quốc Gia":"US",
		"DESIGN ORDER":"https://x/d.png","Mockup":"https://x/m.png","Dịch vụ gửi":""}`), &blankKey); err != nil {
		t.Fatal(err)
	}
	prev, err := svc.Preview(ops, 1, "JSON", "paste", []ImportRow{blankKey}, HeaderReport{})
	if err != nil || prev.ErrorRows != 1 || prev.Errors[0].ErrorCode != codeChannelMissing {
		t.Fatalf("JSON with a blank key: %+v %v", prev, err)
	}
}

// Every row of a multi-row order blank → each row reported, the order refused;
// one filled row is enough for the others (first-row-only filling).
func TestImport_ChannelMissing_WholeOrder(t *testing.T) {
	db := newImportDB(t)
	svc := importSvc(db)
	rows := []ImportRow{
		channelRow("M", "M1", ""), channelRow("M", "M2", ""), // whole order blank
		channelRow("N", "N1", "THE"), channelRow("N", "N2", ""), // first row only
	}
	prev, err := svc.Preview(Actor{ID: 1, Role: models.RoleOps}, 1, "XLSX", "f.xlsx", rows, fullHeader())
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	errs := errorsByRow(prev.Errors)
	if prev.ValidRows != 2 || len(errs) != 2 || errs[1].ErrorCode != codeChannelMissing || errs[2].ErrorCode != codeChannelMissing {
		t.Fatalf("valid=%d errors=%+v, want rows 1-2 CHANNEL_MISSING, N valid", prev.ValidRows, prev.Errors)
	}
	if _, err := svc.Commit(Actor{ID: 1}, prev.ImportJobID); err != nil {
		t.Fatalf("commit: %v", err)
	}
	orders := loadOrders(t, db, 1)
	if len(orders) != 1 || orders[0].StoreOrderID != "N" || len(orders[0].Items) != 2 {
		t.Fatalf("orders = %+v, want only N with 2 items", orders)
	}
	if id, explicit := orderChannel(t, db, orders[0].ID); id == nil || !explicit {
		t.Fatalf("N channel = %v explicit=%v, want THE stated", id, explicit)
	}
}

// A seller's own upload never states the forwarder: the cell is ignored (no
// error), the order gets the rule's channel — and a seller file WITHOUT the
// column is fine too (the requirement is the workshop's).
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

	// No column at all (the seller's own template has none).
	noCol := row("S2", "S2")
	noCol.ShippingChannel = ""
	prev, err = svc.Preview(seller, 1, "XLSX", "f.xlsx", []ImportRow{noCol}, HeaderReport{})
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("seller file without the column: %+v %v", prev, err)
	}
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

// "Xuất theo mẫu import" writes every order's EFFECTIVE channel — stated or
// derived — since the column is required on re-import; the file imports back with
// no error and the recreated orders hold the same channels, stated. "Chưa rõ" is
// the one blank cell, and its re-import is refused (CHANNEL_MISSING).
func TestExportItemsAsImport_WritesEffectiveChannel(t *testing.T) {
	db := newImportDB(t)
	the, gke, _ := seedTestChannels(t, db)
	imp := importSvc(db)
	ops := Actor{ID: 1, Role: models.RoleOps}
	prev, err := imp.Preview(ops, 1, "XLSX", "f.xlsx",
		[]ImportRow{channelRow("X1", "X1", "GKE"), channelRow("X2", "X2", "THE"), channelRow("X3", "X3", "THE")}, HeaderReport{})
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("seed preview: %+v %v", prev, err)
	}
	if _, err := imp.Commit(ops, prev.ImportJobID); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	seeded := loadOrders(t, db, 1)
	// X2: derived, not stated (as an order from the label rule would be); X3: unknown.
	db.Model(&models.Order{}).Where("id = ?", orderByStoreID(t, seeded, "X2").ID).Update("shipping_channel_explicit", false)
	db.Model(&models.Order{}).Where("id = ?", orderByStoreID(t, seeded, "X3").ID).
		Updates(map[string]interface{}{"shipping_channel_id": nil, "shipping_channel_explicit": false})

	orders := &OrderService{repo: repositories.New(db), audit: imp.audit}
	export := func(f repositories.ItemFilter) ([]ImportRow, HeaderReport) {
		t.Helper()
		out, _, err := orders.ExportItemsAsImportXLSX(Actor{ID: 1, Role: models.RoleTechnician}, f)
		if err != nil {
			t.Fatalf("export: %v", err)
		}
		back, hdr, err := ParseXLSX(bytes.NewReader(out))
		if err != nil || len(hdr.Unknown) != 0 || len(hdr.Missing) != 0 || !hdr.Has(fChannel) {
			t.Fatalf("parse export: %+v %v", hdr, err)
		}
		return back, hdr
	}
	back, hdr := export(repositories.ItemFilter{})
	got := map[string]string{}
	for _, r := range back {
		got[r.StoreOrderID] = r.ShippingChannel
	}
	if got["X1"] != "GKE" || got["X2"] != "THE" || got["X3"] != "" {
		t.Fatalf("exported Dịch vụ gửi = %v, want X1=GKE, X2=THE (derived), X3 blank (Chưa rõ)", got)
	}

	// Round trip of the orders that have a channel: no error, same channels, stated.
	kept := make([]ImportRow, 0, len(back))
	for _, r := range back {
		if r.StoreOrderID != "X3" {
			kept = append(kept, r)
		}
	}
	prev, err = imp.Preview(ops, 1, "XLSX", "back.xlsx", kept, hdr)
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("re-import preview: %+v %v", prev, err)
	}
	if _, err := imp.Commit(ops, prev.ImportJobID); err != nil {
		t.Fatalf("re-import commit: %v", err)
	}
	all := loadOrders(t, db, 1)
	if len(all) != 5 {
		t.Fatalf("%d orders, want 5", len(all))
	}
	for _, o := range all[3:] {
		want := the
		if o.StoreOrderID == "X1" {
			want = gke
		}
		wantChannel(t, db, o.ID, want, true, "re-imported "+o.StoreOrderID)
	}

	// The "Chưa rõ" order's blank cell: refused on re-import until someone decides.
	prev, err = imp.Preview(ops, 1, "XLSX", "back-x3.xlsx", back, hdr)
	if err != nil {
		t.Fatalf("re-import with X3: %v", err)
	}
	for _, e := range prev.Errors {
		if e.StoreOrderID != "X3" || e.ErrorCode != codeChannelMissing {
			t.Fatalf("unexpected error %+v", e)
		}
	}
	if prev.ErrorRows != 1 {
		t.Fatalf("errors = %+v, want X3 CHANNEL_MISSING only", prev.Errors)
	}
}

// The workshop's template: the column is in the header with a "Bắt buộc" note on
// the cell, and the sample rows fill it; its own sample imports cleanly.
func TestOrderImportTemplate_ChannelRequiredNoteAndSample(t *testing.T) {
	data, _, err := (&ImportService{}).OrderImportTemplateXLSX()
	if err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	comments, err := f.GetComments(f.GetSheetList()[0])
	if err != nil || len(comments) != 1 {
		t.Fatalf("comments = %+v %v, want one note", comments, err)
	}
	col, _ := excelize.ColumnNumberToName(len(orderImportTemplateHeaders))
	c := comments[0]
	text := c.Text
	for _, p := range c.Paragraph {
		text += p.Text
	}
	if c.Cell != col+"1" || !strings.HasPrefix(text, "Bắt buộc") {
		t.Fatalf("note = %+v (%q), want on %s1 starting with Bắt buộc", c, text, col)
	}
	rows, _, err := ParseXLSX(bytes.NewReader(data))
	if err != nil || rows[0].ShippingChannel != "THE" || rows[1].ShippingChannel != "THE" {
		t.Fatalf("sample rows: %+v %v", rows, err)
	}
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
