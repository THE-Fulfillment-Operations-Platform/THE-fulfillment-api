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

// "Dịch vụ gửi" and "Link label" in the order import (Import đơn), and the label
// import (Hành trình → Gắn mã từ Excel). The rule since 01/12/2026: the channel
// comes ONLY from the "Dịch vụ gửi" column / a pick — blank = THE (the default);
// a link never decides it, it is only checked against it.

func channelRow(storeOrderID, image, channel string) ImportRow {
	r := row(storeOrderID, image)
	r.ShippingChannel = channel
	return r
}

func linkRow(storeOrderID, image, channel, link string) ImportRow {
	r := channelRow(storeOrderID, image, channel)
	r.LabelURL = link
	return r
}

func errorsByRow(errs []models.ImportError) map[int]models.ImportError {
	out := map[int]models.ImportError{}
	for _, e := range errs {
		out[e.RowNumber] = e
	}
	return out
}

func gkeLink(n string) string { return "https://file.gkelogistics.com/labels/" + n + ".pdf" }

// The THE + link message, exactly as the operator reads it.
const msgTHEWithLink = "Đơn có link label nhưng Dịch vụ gửi là THE — ghi đúng hãng của label (vd GKE), hoặc bỏ link nếu đi THE"

// Valid, blank, unknown, retired and disagreeing values, judged per ORDER: a bad
// order is refused whole (every one of its rows); a good one commits with the
// stated channel (explicit) or, blank, with THE (the default).
func TestImport_ChannelColumn(t *testing.T) {
	db := newImportDB(t)
	the, gke, _ := seedTestChannels(t, db)
	svc := importSvc(db)
	actor := Actor{ID: 1, Role: models.RoleOps}

	rows := []ImportRow{
		channelRow("A", "A1", " gke "), // 1: stated (case / spaces don't matter)
		channelRow("A", "A2", ""),      // 2: blank on the 2nd row of the same order — fine
		channelRow("B", "B1", ""),      // 3: blank → THE (the default)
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
	wantChannel(t, db, b.ID, the, false, "B blank → THE")
}

// The column is optional: a file without it — uploaded, pasted / JSON, or split
// by Seller ID — imports with no error and every order goes with THE.
func TestImport_ChannelColumnOptional(t *testing.T) {
	db := newImportDB(t)
	the, _, _ := seedTestChannels(t, db)
	svc := importSvc(db)
	ops := Actor{ID: 1, Role: models.RoleOps}

	// The template's header without "Link label" / "Dịch vụ gửi".
	n := len(orderImportTemplateHeaders) - 2
	header := orderImportTemplateHeaders[:n]
	sample := append([]string(nil), orderImportTemplateSample[0][:n]...) // a copy: never touch the template
	sample[0], sample[12] = "S1", "TESTSKU"
	rows, hdr, err := rowsFromRecords("XLSX", [][]string{header, sample})
	if err != nil || hdr.Has(fChannel) || hdr.Has(fLabel) || len(hdr.Unknown) != 0 {
		t.Fatalf("parse: %v %+v", err, hdr)
	}
	prev, err := svc.Preview(ops, 1, "XLSX", "no-channel.xlsx", rows, hdr)
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("file without the column: %+v %v", prev, err)
	}
	split, err := svc.PreviewBySellerColumn(ops, "XLSX", "no-channel.xlsx", rows, hdr)
	if err != nil || split.ErrorRows != 0 {
		t.Fatalf("split by Seller ID without the column: %+v %v", split, err)
	}
	var pasted ImportRow
	if err := json.Unmarshal([]byte(`{"ORDER ID":"J-1","MÃ SKU":"TESTSKU","SỐ LƯỢNG":1,"name":"A","Địa chỉ nhận":"1 St","Quốc Gia":"US",
		"DESIGN ORDER":"https://x/d.png","Mockup":"https://x/m.png"}`), &pasted); err != nil {
		t.Fatal(err)
	}
	jprev, err := svc.Preview(ops, 1, "JSON", "paste", []ImportRow{pasted}, HeaderReport{})
	if err != nil || jprev.ErrorRows != 0 {
		t.Fatalf("pasted rows without the key: %+v %v", jprev, err)
	}
	if _, err := svc.Commit(ops, prev.ImportJobID); err != nil {
		t.Fatalf("commit: %v", err)
	}
	o := orderByStoreID(t, loadOrders(t, db, 1), "Etsy-9001")
	wantChannel(t, db, o.ID, the, false, "file without the column")
}

// The optional "Link label" column: checked like the label import, one link per
// order, and never deciding the channel — an order with a link must name its
// carrier; THE (blank or written) with a link is refused, and so is a link whose
// host belongs to another channel.
func TestImport_LinkLabelColumn(t *testing.T) {
	db := newImportDB(t)
	_, gke, _ := seedTestChannels(t, db)
	post := &models.ShippingChannel{Name: "Bưu điện", Color: "green", Domains: models.DomainList{}, IsActive: true, SortOrder: 40}
	if err := db.Create(post).Error; err != nil {
		t.Fatal(err)
	}
	svc := importSvc(db)
	ops := Actor{ID: 1, Role: models.RoleOps}
	rows := []ImportRow{
		linkRow("L1", "L1", "GKE", gkeLink("L1")),                 // 1: link + its carrier → OK
		linkRow("L2", "L2", "", gkeLink("L2")),                    // 2: link, blank (= THE) → refused
		linkRow("L3", "L3", "THE", gkeLink("L3")),                 // 3: link, THE written → refused
		linkRow("L4", "L4", "Bưu điện", gkeLink("L4")),            // 4: GKE's link on another carrier → refused
		linkRow("L5", "L5", "GKE", "ftp://x/l5.pdf"),              // 5: not http(s) → refused
		linkRow("L6", "L6a", "GKE", gkeLink("L6a")),               // 6: two links…
		linkRow("L6", "L6b", "GKE", gkeLink("L6b")),               // 7: …in one order → refused
		linkRow("L7", "L7a", "GKE", gkeLink("L7")),                // 8: first row carries both…
		linkRow("L7", "L7b", "", ""),                              // 9: …the second row inherits
		linkRow("L8", "L8", "Bưu điện", "https://1drv.ms/b/s!L8"), // 10: link of no known host + a carrier → OK
		linkRow("L9", "L9", "", ""),                               // 11: no link, blank → THE
	}
	prev, err := svc.Preview(ops, 1, "XLSX", "f.xlsx", rows, HeaderReport{})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	errs := errorsByRow(prev.Errors)
	for _, n := range []int{2, 3} {
		if e := errs[n]; e.ErrorCode != codeChannelLinkMismatch || e.Message != msgTHEWithLink || e.Field != "Dịch vụ gửi" {
			t.Errorf("row %d = %+v", n, e)
		}
	}
	if e := errs[4]; e.ErrorCode != codeChannelLinkMismatch || e.Message != "Link label là của GKE nhưng Dịch vụ gửi ghi Bưu điện" {
		t.Errorf("row 4 = %+v", e)
	}
	if e := errs[5]; e.ErrorCode != codeLabelInvalid || e.Message != "Link label không hợp lệ — phải bắt đầu bằng http:// hoặc https://" || e.Field != "Link label" {
		t.Errorf("row 5 = %+v", e)
	}
	for _, n := range []int{6, 7} {
		if e := errs[n]; e.ErrorCode != codeLabelConflict || e.Message != "Các dòng cùng ORDER ID ghi Link label khác nhau" {
			t.Errorf("row %d = %+v", n, e)
		}
	}
	if len(errs) != 6 || prev.ValidRows != 5 {
		t.Fatalf("valid=%d errors=%+v, want rows 2-7 refused and 5 valid", prev.ValidRows, prev.Errors)
	}
	if _, err := svc.Commit(ops, prev.ImportJobID); err != nil {
		t.Fatalf("commit: %v", err)
	}
	orders := loadOrders(t, db, 1)
	if len(orders) != 4 {
		t.Fatalf("%d orders, want L1, L7, L8, L9", len(orders))
	}
	for store, want := range map[string]struct {
		ch    *models.ShippingChannel
		label string
	}{
		"L1": {gke, gkeLink("L1")}, "L7": {gke, gkeLink("L7")}, "L8": {post, "https://1drv.ms/b/s!L8"},
	} {
		o := orderByStoreID(t, orders, store)
		if o.ExternalLabelURL != want.label {
			t.Errorf("%s link = %q, want %q", store, o.ExternalLabelURL, want.label)
		}
		wantChannel(t, db, o.ID, want.ch, true, store)
	}
	if o := orderByStoreID(t, orders, "L9"); o.ExternalLabelURL != "" {
		t.Errorf("L9 link = %q", o.ExternalLabelURL)
	}
}

// A seller's own upload never states the forwarder nor a label: both cells are
// ignored (the seller is told once), the order goes with THE and gets no link —
// and a seller file without the columns is fine (their template has neither).
func TestImport_WorkshopColumns_IgnoredForSellers(t *testing.T) {
	db := newImportDB(t)
	the, _, _ := seedTestChannels(t, db)
	svc := importSvc(db)
	seller := Actor{ID: 9, Role: models.RoleSeller, SellerID: uintp(1)}
	prev, err := svc.Preview(seller, 1, "XLSX", "f.xlsx",
		[]ImportRow{linkRow("S", "S1", "XYZ", gkeLink("S"))}, HeaderReport{Present: []string{fChannel, fLabel}})
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("preview: %+v %v", prev, err)
	}
	var notice *models.ImportError
	for i, w := range prev.Warnings {
		if w.ErrorCode == "COL_WORKSHOP_ONLY" {
			notice = &prev.Warnings[i]
		}
	}
	if notice == nil || notice.Message != "Cột chỉ dành cho xưởng, hệ thống bỏ qua: Link label, Dịch vụ gửi" {
		t.Fatalf("seller notice = %+v (warnings %+v)", notice, prev.Warnings)
	}
	if _, err := svc.Commit(seller, prev.ImportJobID); err != nil {
		t.Fatalf("commit: %v", err)
	}
	o := orderByStoreID(t, loadOrders(t, db, 1), "S")
	wantChannel(t, db, o.ID, the, false, "seller upload")
	if o.ExternalLabelURL != "" {
		t.Errorf("seller upload set a link: %q", o.ExternalLabelURL)
	}

	prev, err = svc.Preview(seller, 1, "XLSX", "f.xlsx", []ImportRow{row("S2", "S2")}, HeaderReport{})
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("seller file without the columns: %+v %v", prev, err)
	}
	for _, w := range prev.Warnings {
		if w.ErrorCode == "COL_WORKSHOP_ONLY" {
			t.Errorf("notice on a file without the columns: %+v", w)
		}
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

// The workshop's template: "Link label" + "Dịch vụ gửi" with optional-column
// notes, sample rows on THE; it parses back clean. The seller's has neither.
func TestOrderImportTemplate_OptionalColumns(t *testing.T) {
	svc := &ImportService{}
	data, _, err := svc.OrderImportTemplateXLSX()
	if err != nil {
		t.Fatal(err)
	}
	rows, hdr, err := ParseXLSX(bytes.NewReader(data))
	if err != nil || !hdr.Has(fChannel) || !hdr.Has(fLabel) || len(hdr.Unknown) != 0 || len(rows) != 2 {
		t.Fatalf("template: %+v rows=%d %v", hdr, len(rows), err)
	}
	if rows[0].ShippingChannel != "THE" || rows[1].ShippingChannel != "THE" || rows[0].LabelURL != "" {
		t.Fatalf("sample rows: %+v", rows)
	}
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	comments, err := f.GetComments(f.GetSheetList()[0])
	if err != nil || len(comments) != 2 {
		t.Fatalf("notes = %+v %v, want 2", comments, err)
	}
	for _, c := range comments {
		text := c.Text
		for _, p := range c.Paragraph {
			text += p.Text
		}
		if !strings.HasPrefix(text, "Tuỳ chọn") || strings.Contains(strings.ToLower(text), "bắt buộc") {
			t.Errorf("note on %s = %q", c.Cell, text)
		}
	}

	data, _, err = svc.SellerOrderImportTemplateXLSX()
	if err != nil {
		t.Fatal(err)
	}
	rows, hdr, err = ParseXLSX(bytes.NewReader(data))
	if err != nil || hdr.Has(fChannel) || hdr.Has(fLabel) || len(hdr.Missing) != 0 || len(hdr.Unknown) != 0 || len(rows) != 2 {
		t.Fatalf("seller template: %+v rows=%d %v", hdr, len(rows), err)
	}
	// Header spellings people actually type.
	for h, want := range map[string]string{
		"Dịch vụ gửi": fChannel, "dich vu gui": fChannel, "Đơn vị gửi": fChannel, "Dịch vụ gửi (nếu có)": fChannel,
		"Link label": fLabel, "label_url": fLabel, "Link nhãn": fLabel,
	} {
		if f, ok := headerToField[headerKey(h)]; !ok || f.id != want {
			t.Errorf("header %q not mapped to %s", h, want)
		}
	}
}

// "Xuất theo mẫu import" writes each order's channel name (stated or default)
// and its link; the file imports back with no error and the same channel + link.
// A legacy "Chưa rõ" order exports blank, and with its link that re-import is
// refused (THE + link) until someone names the carrier.
func TestExportItemsAsImport_RoundTrip(t *testing.T) {
	db := newImportDB(t)
	the, gke, _ := seedTestChannels(t, db)
	imp := importSvc(db)
	ops := Actor{ID: 1, Role: models.RoleOps}
	prev, err := imp.Preview(ops, 1, "XLSX", "f.xlsx", []ImportRow{
		linkRow("X1", "X1", "GKE", gkeLink("X1")), channelRow("X2", "X2", ""), channelRow("X3", "X3", ""),
	}, HeaderReport{})
	if err != nil || prev.ErrorRows != 0 {
		t.Fatalf("seed preview: %+v %v", prev, err)
	}
	if _, err := imp.Commit(ops, prev.ImportJobID); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	// X3: a legacy v1 order — a link from an unknown host, no channel.
	x3 := orderByStoreID(t, loadOrders(t, db, 1), "X3")
	db.Model(&models.Order{}).Where("id = ?", x3.ID).
		Updates(map[string]interface{}{"shipping_channel_id": nil, "external_label_url": "https://1drv.ms/b/s!X3"})

	orders := &OrderService{repo: repositories.New(db), audit: imp.audit}
	out, _, err := orders.ExportItemsAsImportXLSX(Actor{ID: 1, Role: models.RoleTechnician}, repositories.ItemFilter{})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	back, hdr, err := ParseXLSX(bytes.NewReader(out))
	if err != nil || len(hdr.Unknown) != 0 || len(hdr.Missing) != 0 || !hdr.Has(fChannel) || !hdr.Has(fLabel) {
		t.Fatalf("parse export: %+v %v", hdr, err)
	}
	got := map[string]string{}
	for _, r := range back {
		got[r.StoreOrderID] = r.ShippingChannel + " | " + r.LabelURL
	}
	if got["X1"] != "GKE | "+gkeLink("X1") || got["X2"] != "THE | " || got["X3"] != " | https://1drv.ms/b/s!X3" {
		t.Fatalf("exported = %v", got)
	}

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
		switch o.StoreOrderID {
		case "X1":
			wantChannel(t, db, o.ID, gke, true, "re-imported X1")
			if o.ExternalLabelURL != gkeLink("X1") {
				t.Errorf("re-imported X1 link = %q", o.ExternalLabelURL)
			}
		case "X2":
			wantChannel(t, db, o.ID, the, true, "re-imported X2")
		}
	}

	prev, err = imp.Preview(ops, 1, "XLSX", "back-x3.xlsx", back, hdr)
	if err != nil {
		t.Fatalf("re-import with X3: %v", err)
	}
	if prev.ErrorRows != 1 || prev.Errors[0].StoreOrderID != "X3" || prev.Errors[0].ErrorCode != codeChannelLinkMismatch {
		t.Fatalf("errors = %+v, want X3 CHANNEL_LINK_MISMATCH only", prev.Errors)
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

// The label import: a link added to an order going with THE needs the line's
// "Dịch vụ gửi"; THE written with a link, or a link of another channel's host,
// is refused; an order already on GKE just takes the link; a line that only
// brings a tracking number is never judged; a legacy channel-less order takes
// the link and stays "Chưa rõ". The commit applies the same rule itself.
func TestTrackingImport_LinkNeedsTheCarrier(t *testing.T) {
	db, svc := newTrackingImportFixture(t)
	the, gke, _ := seedTestChannels(t, db)
	post := &models.ShippingChannel{Name: "Bưu điện", Color: "green", Domains: models.DomainList{}, IsActive: true, SortOrder: 40}
	if err := db.Create(post).Error; err != nil {
		t.Fatal(err)
	}
	mk := func(code string, channel *models.ShippingChannel, explicit bool, label string) *models.Order {
		o := seedLabelOrder(t, svc, code, "SO-"+code, label)
		if channel != nil {
			db.Model(o).Updates(map[string]interface{}{"shipping_channel_id": channel.ID, "shipping_channel_explicit": explicit})
		}
		return o
	}
	a := mk("100001", the, false, "")           // THE + link + GKE → OK
	b := mk("100002", the, false, "")           // unknown channel name
	c := mk("100003", the, false, "")           // two channels in the file
	d := mk("100004", the, true, "")            // THE restated → unchanged
	e := mk("100005", the, true, "")            // stated THE → GKE (overwrite)
	f := mk("100006", the, false, "")           // THE + link, no channel → refused
	g := mk("100007", gke, true, "")            // already GKE + link → OK
	h := mk("100008", the, false, "")           // THE + link + "THE" → refused
	i := mk("100009", gke, true, gkeLink("I"))  // GKE with GKE link → "Bưu điện" → refused
	j := mk("100010", nil, false, "")           // legacy, no channel + link → OK, stays NULL
	k := mk("100011", the, false, gkeLink("K")) // inconsistent old data + tracking only → not judged

	prev, err := svc.PreviewTrackingImport(csActor, []TrackingImportRow{
		{Row: 1, OrderKey: "100001", LabelURL: gkeLink("A"), Channel: "gke"},
		{Row: 2, OrderKey: "100002", LabelURL: gkeLink("B"), Channel: "Nope"},
		{Row: 3, OrderKey: "100003", Channel: "GKE"},
		{Row: 4, OrderKey: "100003", Channel: "THE"},
		{Row: 5, OrderKey: "100004", Channel: "THE"},
		{Row: 6, OrderKey: "100005", Channel: "GKE"},
		{Row: 7, OrderKey: "100006", LabelURL: gkeLink("F")},
		{Row: 8, OrderKey: "100007", LabelURL: gkeLink("G")},
		{Row: 9, OrderKey: "100008", LabelURL: gkeLink("H"), Channel: "THE"},
		{Row: 10, OrderKey: "100009", Channel: "Bưu điện"},
		{Row: 11, OrderKey: "100010", LabelURL: "https://1drv.ms/b/s!J"},
		{Row: 12, OrderKey: "100011", TrackingNumber: "TN-K"},
	}, nil, nil)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	byOrder := map[uint]TrackingImportMatch{}
	for _, m := range prev.Matches {
		byOrder[m.OrderID] = m
	}
	issues := map[int]TrackingImportIssue{}
	for _, is := range prev.Issues {
		issues[is.Row] = is
	}
	if m := byOrder[a.ID]; m.ChannelAction != TrackingActionAssign || m.LabelAction != TrackingActionAssign || m.Channel != "GKE" {
		t.Errorf("A = %+v", m)
	}
	if m := byOrder[d.ID]; m.ChannelAction != TrackingActionUnchanged {
		t.Errorf("D = %+v", m)
	}
	if m := byOrder[e.ID]; m.ChannelAction != TrackingActionOverwrite || m.CurrentChannel != "THE" {
		t.Errorf("E = %+v", m)
	}
	if m := byOrder[g.ID]; m.LabelAction != TrackingActionAssign || m.ChannelAction != "" {
		t.Errorf("G = %+v", m)
	}
	if m := byOrder[j.ID]; m.LabelAction != TrackingActionAssign {
		t.Errorf("J = %+v", m)
	}
	if m := byOrder[k.ID]; m.Action != TrackingActionAssign {
		t.Errorf("K (tracking only) = %+v", m)
	}
	for row, want := range map[int][2]string{
		2:  {TrackingIssueBadChannel, `Dịch vụ gửi "Nope" không có trong danh mục Đơn vị gửi`},
		3:  {TrackingIssueConflict, "File ghi nhiều Dịch vụ gửi khác nhau cho cùng một đơn — hệ thống không tự chọn"},
		7:  {TrackingIssueChannelLink, "Đơn đang đi THE — gắn link label thì ghi Dịch vụ gửi (vd GKE) trong file"},
		9:  {TrackingIssueChannelLink, msgTHEWithLink},
		10: {TrackingIssueChannelLink, "Link label là của GKE nhưng Dịch vụ gửi ghi Bưu điện"},
	} {
		if is := issues[row]; is.Code != want[0] || is.Reason != want[1] {
			t.Errorf("row %d issue = %+v, want %s %q", row, is, want[0], want[1])
		}
	}
	for _, o := range []*models.Order{b, c, f, h, i} {
		if _, ok := byOrder[o.ID]; ok {
			t.Errorf("order %s must not be a match", o.InternalCode)
		}
	}

	// Commit: what the preview allowed lands; the same rule refuses the rest even
	// when a client sends it anyway.
	res, err := svc.CommitTrackingImport(csActor, TrackingImportCommitInput{Assignments: []TrackingAssignment{
		{OrderID: a.ID, LabelURL: gkeLink("A"), ShippingChannelID: &gke.ID},
		{OrderID: e.ID, ShippingChannelID: &gke.ID},
		{OrderID: g.ID, LabelURL: gkeLink("G")},
		{OrderID: j.ID, LabelURL: "https://1drv.ms/b/s!J"},
		{OrderID: f.ID, LabelURL: gkeLink("F")},                             // THE + link, no channel
		{OrderID: h.ID, LabelURL: gkeLink("H"), ShippingChannelID: &the.ID}, // THE written + link
		{OrderID: b.ID, ShippingChannelID: uintp(9999)},
	}})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	failed := map[uint]string{}
	for _, f := range res.Failed {
		failed[f.OrderID] = f.Reason
	}
	if res.Updated != 4 || len(res.Failed) != 3 || failed[f.ID] != "Đơn đang đi THE — gắn link label thì ghi Dịch vụ gửi (vd GKE) trong file" ||
		failed[h.ID] != msgTHEWithLink {
		t.Fatalf("commit = %+v", res)
	}
	wantChannel(t, db, a.ID, gke, true, "A")
	wantChannel(t, db, e.ID, gke, true, "E")
	wantChannel(t, db, g.ID, gke, true, "G keeps GKE")
	wantChannel(t, db, j.ID, nil, false, "J stays Chưa rõ")
	wantChannel(t, db, f.ID, the, false, "F untouched")
	for _, o := range []*models.Order{f, h} {
		var got models.Order
		db.First(&got, o.ID)
		if got.ExternalLabelURL != "" {
			t.Errorf("order %s got a link despite the refusal: %q", o.InternalCode, got.ExternalLabelURL)
		}
	}
	var ga models.Order
	db.First(&ga, a.ID)
	if ga.ExternalLabelURL != gkeLink("A") {
		t.Errorf("A link = %q", ga.ExternalLabelURL)
	}
}
