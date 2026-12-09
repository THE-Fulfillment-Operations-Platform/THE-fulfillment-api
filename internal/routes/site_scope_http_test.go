package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/xuri/excelize/v2"
	"gorm.io/gorm"

	"the-fulfillment/backend/internal/auth"
	"the-fulfillment/backend/internal/config"
	"the-fulfillment/backend/internal/database"
	"the-fulfillment/backend/internal/handlers"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
	"the-fulfillment/backend/internal/services"
)

// Nơi sản xuất (anh Kiên 08/12/2026) qua HTTP thật (router → handler → service →
// SQL): tài khoản xưởng HN chỉ thấy batch HN và đơn / sản phẩm / QC / xuất kho
// dính tới batch HN; gõ thẳng ID của thứ thuộc BG thì 404; đơn còn phần ở BG thì
// không xuất kho / đóng gói / gửi hãng được (403 kèm lý do); admin và tài khoản
// cũ (không gán nơi) thấy y như trước.

type siteHarness struct {
	t      *testing.T
	router http.Handler
	db     *gorm.DB
	tokens map[string]string
	users  map[string]*models.User
	jwt    *auth.Manager
	svc    *services.Services
}

func newSiteHarness(t *testing.T) *siteHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := database.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	jwt := auth.NewManager("test-secret-test-secret-test-secret", time.Hour)
	svc := services.New(repositories.New(db), jwt, nil, services.TrackingOptions{}, services.ThumbOptions{}, "")
	t.Cleanup(func() { svc.Audit.Drain(context.Background()) })
	h := &siteHarness{
		t:      t,
		router: New(&config.Config{MaxBodyBytes: 1 << 20}, handlers.New(svc), jwt),
		db:     db,
		jwt:    jwt,
		tokens: map[string]string{},
		users:  map[string]*models.User{},
		svc:    svc,
	}
	add := func(name string, role models.Role, site string) {
		u := &models.User{Email: name + "@t", PasswordHash: "x", FullName: name, Role: role, IsActive: true, ProductionSite: site}
		if err := db.Create(u).Error; err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
		tok, _, err := jwt.Issue(u)
		if err != nil {
			t.Fatalf("issue %s: %v", name, err)
		}
		h.tokens[name] = tok
		h.users[name] = u
	}
	add("admin", models.RoleAdmin, "")
	add("tech", models.RoleTechnician, "")
	add("prod", models.RoleProduction, "") // tài khoản cũ, không gán nơi
	add("ops", models.RoleOps, "")         // tài khoản cũ, không gán nơi
	add("hnprod", models.RoleProduction, models.SiteHN)
	add("hnops", models.RoleOps, models.SiteHN) // OPS có gần đủ tick — để thử danh sách cho phép
	return h
}

type siteResp struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Meta    struct {
		Total int64 `json:"total"`
	} `json:"meta"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (h *siteHarness) do(method, path, who, body string) (int, siteResp, string) {
	h.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+h.tokens[who])
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	var out siteResp
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.String()
}

// ids đọc trường key (số) của mỗi phần tử trong mảng JSON, xếp tăng dần.
func siteIDs(t *testing.T, raw json.RawMessage, key string) []uint {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("parse list: %v (%s)", err, string(raw))
	}
	out := make([]uint, 0, len(rows))
	for _, r := range rows {
		if v, ok := r[key].(float64); ok {
			out = append(out, uint(v))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func sameIDs(a, b []uint) bool {
	sort.Slice(b, func(i, j int) bool { return b[i] < b[j] })
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type siteFixture struct {
	seller, sellerBG             *models.Seller
	mat                          *models.Material
	orderBG, orderHN, orderSplit *models.Order
	orderNoBatch                 *models.Order
	itemBG, itemHN, itemSplitBG  *models.OrderItem
	itemSplitHN, itemNoBatch     *models.OrderItem
	batchBG, batchHN             *models.Batch
	basketBG, basketHN           *models.Basket
	handoffBG, handoffHN         *models.Handoff
	noteBG, noteHN               *models.Note
}

func (h *siteHarness) seed() *siteFixture {
	t, db := h.t, h.db
	t.Helper()
	must := func(err error, what string) {
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	f := &siteFixture{}
	f.seller = &models.Seller{Code: "SHN", Name: "Seller HN"}
	must(db.Create(f.seller).Error, "seller")
	f.sellerBG = &models.Seller{Code: "SBG", Name: "Seller chỉ BG"}
	must(db.Create(f.sellerBG).Error, "seller BG")
	f.mat = &models.Material{Code: "GO3", Name: "Gỗ 3 ly"}
	must(db.Create(f.mat).Error, "material")
	n := 0
	order := func(s *models.Seller) *models.Order {
		n++
		code := fmt.Sprintf("70%04d", n)
		o := &models.Order{InternalCode: code, StoreOrderID: "SO-" + code, SellerID: s.ID,
			ReviewStatus: models.ReviewApproved, SellerStatus: models.SellerStatusProduction,
			ShippingName: "Jane", ShippingCountry: "US"}
		must(db.Create(o).Error, "order")
		return o
	}
	line := 0
	item := func(o *models.Order) *models.OrderItem {
		line++
		it := &models.OrderItem{OrderID: o.ID, InternalCode: fmt.Sprintf("%s_%d/2", o.InternalCode, line), SKUCode: "SKU-S",
			Quantity: 1, LineNo: line, DesignStatus: models.DesignReady, MockupURL: "https://m/x.png"}
		must(db.Create(it).Error, "item")
		must(db.Model(it).Update("internal_status", models.StatusPending).Error, "item status")
		return it
	}
	batch := func(code, site string, items ...*models.OrderItem) *models.Batch {
		b := &models.Batch{Code: code, MaterialID: f.mat.ID, Status: models.StatusPending, ProductionSite: site}
		must(db.Create(b).Error, "batch")
		for _, it := range items {
			must(db.Create(&models.BatchItem{BatchID: b.ID, OrderItemID: it.ID, MaterialID: f.mat.ID, Status: models.StatusPending}).Error, "batch item")
		}
		return b
	}
	f.orderBG = order(f.sellerBG)
	f.itemBG = item(f.orderBG)
	f.orderHN = order(f.seller)
	f.itemHN = item(f.orderHN)
	f.orderSplit = order(f.seller)
	f.itemSplitBG = item(f.orderSplit)
	f.itemSplitHN = item(f.orderSplit)
	f.orderNoBatch = order(f.seller)
	f.itemNoBatch = item(f.orderNoBatch)
	// Batch tạo không ghi nơi → mặc định BG (như mọi batch cũ).
	f.batchBG = batch("#S-BG", "", f.itemBG, f.itemSplitBG)
	f.batchHN = batch("#S-HN", models.SiteHN, f.itemHN, f.itemSplitHN)
	f.basketBG = &models.Basket{Number: 1, OrderID: f.orderBG.ID}
	must(db.Create(f.basketBG).Error, "basket BG")
	f.basketHN = &models.Basket{Number: 2, OrderID: f.orderHN.ID}
	must(db.Create(f.basketHN).Error, "basket HN")
	f.handoffBG = &models.Handoff{Code: "HO-BG", OrderID: &f.orderBG.ID, HandedOffAt: time.Now()}
	must(db.Create(f.handoffBG).Error, "handoff BG")
	f.handoffHN = &models.Handoff{Code: "HO-HN", OrderID: &f.orderHN.ID, HandedOffAt: time.Now()}
	must(db.Create(f.handoffHN).Error, "handoff HN")
	f.noteBG = &models.Note{Title: "Ghi chú BG", EntityType: models.EntityOrder, EntityID: &f.orderBG.ID, IsRequiredAttention: true}
	must(db.Create(f.noteBG).Error, "note BG")
	f.noteHN = &models.Note{Title: "Ghi chú HN", EntityType: models.EntityBatch, EntityID: &f.batchHN.ID, IsRequiredAttention: true}
	must(db.Create(f.noteHN).Error, "note HN")
	return f
}

func TestSiteScope_BatchDefaultsToBG(t *testing.T) {
	h := newSiteHarness(t)
	f := h.seed()
	var b models.Batch
	if err := h.db.First(&b, f.batchBG.ID).Error; err != nil {
		t.Fatal(err)
	}
	if b.ProductionSite != models.SiteBG {
		t.Fatalf("batch tạo không ghi nơi: production_site=%q, muốn BG", b.ProductionSite)
	}
}

func TestSiteScope_Lists(t *testing.T) {
	h := newSiteHarness(t)
	f := h.seed()

	type listCase struct {
		path, key string
		hn        []uint // tài khoản HN thấy đúng các id này
		all       []uint // admin / tài khoản cũ thấy đúng các id này
	}
	cases := []listCase{
		{"/api/batches", "id", []uint{f.batchHN.ID}, []uint{f.batchBG.ID, f.batchHN.ID}},
		{"/api/batches?open=1&sort=oldest", "id", []uint{f.batchHN.ID}, []uint{f.batchBG.ID, f.batchHN.ID}},
		{"/api/orders", "id", []uint{f.orderHN.ID, f.orderSplit.ID}, []uint{f.orderBG.ID, f.orderHN.ID, f.orderSplit.ID, f.orderNoBatch.ID}},
		{"/api/items", "id", []uint{f.itemHN.ID, f.itemSplitHN.ID}, []uint{f.itemBG.ID, f.itemHN.ID, f.itemSplitBG.ID, f.itemSplitHN.ID, f.itemNoBatch.ID}},
		{"/api/handoffs", "id", []uint{f.handoffHN.ID}, []uint{f.handoffBG.ID, f.handoffHN.ID}},
		{"/api/baskets", "order_id", []uint{f.orderHN.ID}, []uint{f.orderBG.ID, f.orderHN.ID}},
		{"/api/notes", "id", []uint{f.noteHN.ID}, []uint{f.noteBG.ID, f.noteHN.ID}},
		{"/api/sellers?page_size=-1", "id", []uint{f.seller.ID}, []uint{f.seller.ID, f.sellerBG.ID}},
	}
	for _, c := range cases {
		for _, who := range []string{"hnprod", "hnops", "admin", "tech", "prod", "ops"} {
			code, r, body := h.do("GET", c.path, who, "")
			if who == "prod" && strings.HasPrefix(c.path, "/api/handoffs") {
				// PRODUCTION mặc định có Tổng quan nên đọc được phiếu bàn giao (như cũ).
			}
			if code == http.StatusForbidden {
				// Vai trò không có quyền xem màn này (như trước khi có nơi sản xuất).
				continue
			}
			if code != http.StatusOK {
				t.Fatalf("GET %s as %s: %d %s", c.path, who, code, body)
			}
			got := siteIDs(t, r.Data, c.key)
			want := c.all
			if strings.HasPrefix(who, "hn") {
				want = c.hn
			}
			if !sameIDs(got, append([]uint(nil), want...)) {
				t.Errorf("GET %s as %s: ids %v, muốn %v", c.path, who, got, want)
			}
		}
	}

	// Tài khoản HN gõ ?production_site=BG không nới được: rỗng.
	if _, r, _ := h.do("GET", "/api/batches?production_site=BG", "hnprod", ""); len(siteIDs(t, r.Data, "id")) != 0 {
		t.Errorf("HN lọc production_site=BG phải rỗng, ra %s", string(r.Data))
	}
	// Admin lọc theo nơi.
	if _, r, _ := h.do("GET", "/api/batches?production_site=hn", "admin", ""); !sameIDs(siteIDs(t, r.Data, "id"), []uint{f.batchHN.ID}) {
		t.Errorf("admin lọc production_site=hn: %s", string(r.Data))
	}
	if code, r, body := h.do("GET", "/api/batches?production_site=XX", "admin", ""); code != http.StatusBadRequest ||
		r.Error == nil || r.Error.Code != services.InvalidSiteCode {
		t.Errorf("production_site lạ: %d %s, muốn 400 %s", code, truncate(body), services.InvalidSiteCode)
	}
	// Danh sách batch trả production_site.
	_, r, _ := h.do("GET", "/api/batches", "admin", "")
	if !strings.Contains(string(r.Data), `"production_site":"BG"`) || !strings.Contains(string(r.Data), `"production_site":"HN"`) {
		t.Errorf("danh sách batch thiếu production_site: %s", string(r.Data))
	}

	// Đếm theo chặng + ô lọc của Bảng sản xuất chỉ tính batch HN.
	stageTotal := func(who string) int64 {
		_, r, body := h.do("GET", "/api/batches/stage-counts", who, "")
		var out struct {
			Stages map[string]int64 `json:"stages"`
		}
		if err := json.Unmarshal(r.Data, &out); err != nil {
			t.Fatalf("stage-counts %s: %v %s", who, err, body)
		}
		var sum int64
		for _, v := range out.Stages {
			sum += v
		}
		return sum
	}
	if got := stageTotal("hnprod"); got != 1 {
		t.Errorf("stage-counts HN: %d batch, muốn 1", got)
	}
	if got := stageTotal("admin"); got != 2 {
		t.Errorf("stage-counts admin: %d batch, muốn 2", got)
	}
	_, r, _ = h.do("GET", "/api/batches/filter-options", "hnprod", "")
	if strings.Contains(string(r.Data), "Seller chỉ BG") {
		t.Errorf("filter-options của HN lộ seller chỉ có hàng BG: %s", string(r.Data))
	}
	_, r, _ = h.do("GET", "/api/batches/filter-options", "admin", "")
	if !strings.Contains(string(r.Data), "Seller chỉ BG") {
		t.Errorf("filter-options của admin thiếu seller BG: %s", string(r.Data))
	}

	// Kết quả QC / hàng chờ gửi.
	qcOrders := func(who string) []uint {
		code, r, body := h.do("GET", "/api/qc/results", who, "")
		if code != http.StatusOK {
			t.Fatalf("qc/results %s: %d %s", who, code, body)
		}
		var out struct {
			Orders json.RawMessage `json:"orders"`
		}
		_ = json.Unmarshal(r.Data, &out)
		return siteIDs(t, out.Orders, "order_id")
	}
	if got := qcOrders("hnops"); !sameIDs(got, []uint{f.orderHN.ID, f.orderSplit.ID}) {
		t.Errorf("qc/results HN: %v", got)
	}
	if got := qcOrders("admin"); len(got) < 3 {
		t.Errorf("qc/results admin: %v, muốn đủ các đơn đã vào batch", got)
	}

	// Số trên thanh bên: HN chỉ đếm ghi chú của nơi mình, không có chờ duyệt / huỷ.
	_, r, _ = h.do("GET", "/api/action-counts", "hnprod", "")
	if !strings.Contains(string(r.Data), `"notes":1`) || !strings.Contains(string(r.Data), `"review":0`) {
		t.Errorf("action-counts HN: %s", string(r.Data))
	}
	_, r, _ = h.do("GET", "/api/action-counts", "admin", "")
	if !strings.Contains(string(r.Data), `"notes":2`) {
		t.Errorf("action-counts admin: %s", string(r.Data))
	}

	// Xuất Excel màn Đơn hàng / Sản phẩm: HN không có dòng nào của BG. (Xuất theo
	// mẫu import chỉ dành cho kỹ thuật viên — tài khoản bị giới hạn không bao giờ là
	// kỹ thuật viên, nên 403 như mọi vai trò khác.)
	if code, _, _ := h.do("GET", "/api/orders/export/import-template.xlsx", "hnops", ""); code != http.StatusForbidden {
		t.Errorf("xuất theo mẫu import as HN: %d, muốn 403", code)
	}
	for _, path := range []string{"/api/items/export.xlsx"} {
		code, _, body := h.do("GET", path, "hnprod", "")
		if code != http.StatusOK {
			t.Errorf("GET %s as HN: %d", path, code)
			continue
		}
		rows := xlsxCodes(t, []byte(body))
		for _, bad := range []string{f.itemBG.InternalCode, f.itemSplitBG.InternalCode, f.orderBG.StoreOrderID} {
			if rows[bad] {
				t.Errorf("GET %s as HN lộ %s", path, bad)
			}
		}
		if !rows[f.itemHN.InternalCode] && !rows[f.orderHN.StoreOrderID] {
			t.Errorf("GET %s as HN thiếu hàng HN (%v)", path, rows)
		}
	}
}

func TestSiteScope_ByIDBlocked(t *testing.T) {
	h := newSiteHarness(t)
	f := h.seed()
	bg, hn := f.batchBG.ID, f.batchHN.ID
	oBG, oHN := f.orderBG.ID, f.orderHN.ID
	type idCase struct{ method, pathBG, pathHN, body string }
	cases := []idCase{
		{"GET", "/api/batches/%d", "", ""},
		{"GET", "/api/batches/%d/timeline", "", ""},
		{"GET", "/api/batches/%d/production-template.xlsx", "", ""},
		{"GET", "/api/batches/%d/assets.zip", "", ""},
		{"PATCH", "/api/batches/%d/status", "", `{"status":"PRINTED"}`},
		{"POST", "/api/batches/%d/scrap", "", `{}`},
		{"GET", "/api/orders/%d", "", ""},
		{"GET", "/api/orders/%d/timeline", "", ""},
		{"GET", "/api/orders/%d/warranty-info", "", ""},
		{"GET", "/api/orders/%d/warranties", "", ""},
		{"GET", "/api/orders/%d/tracking/events", "", ""},
		{"GET", "/api/orders/%d/the/shipments", "", ""},
		{"GET", "/api/orders/%d/the/label", "", ""},
		{"GET", "/api/orders/%d/label/external", "", ""},
		{"POST", "/api/orders/%d/the/check", "", `{}`},
		{"PUT", "/api/orders/%d/shipping-channel", "", `{"shipping_channel_id":null}`},
		{"GET", "/api/items/%d", "", ""},
		{"GET", "/api/packing/order/%d", "", ""},
		{"GET", "/api/baskets/order/%d", "", ""},
		{"POST", "/api/baskets/%d/release", "", `{}`},
		{"POST", "/api/handoffs/%d/ship", "", `{"tracking_number":"T1"}`},
	}
	idFor := func(path string, site string) uint {
		switch {
		case strings.HasPrefix(path, "/api/batches/"):
			if site == "BG" {
				return bg
			}
			return hn
		case strings.HasPrefix(path, "/api/items/"):
			if site == "BG" {
				return f.itemBG.ID
			}
			return f.itemHN.ID
		case strings.HasPrefix(path, "/api/baskets/%d"):
			if site == "BG" {
				return f.basketBG.ID
			}
			return f.basketHN.ID
		case strings.HasPrefix(path, "/api/handoffs/"):
			if site == "BG" {
				return f.handoffBG.ID
			}
			return f.handoffHN.ID
		}
		if site == "BG" {
			return oBG
		}
		return oHN
	}
	for _, c := range cases {
		pBG := fmt.Sprintf(c.pathBG, idFor(c.pathBG, "BG"))
		pHN := fmt.Sprintf(c.pathBG, idFor(c.pathBG, "HN"))
		for _, who := range []string{"hnprod", "hnops"} {
			code, r, body := h.do(c.method, pBG, who, c.body)
			// hnops có đủ tick cho mọi route ở đây, nên chỉ cửa nơi sản xuất chặn: 404
			// đúng như "không có". hnprod (tick PRODUCTION) có thể bị cửa quyền chặn
			// trước (403) — cũng là chặn.
			want404 := who == "hnops"
			if (want404 && code != http.StatusNotFound) || (!want404 && code != http.StatusNotFound && code != http.StatusForbidden) {
				t.Errorf("%s %s (BG) as %s: %d, muốn 404 (hnops) / 404|403 (hnprod) — %s", c.method, pBG, who, code, body)
			}
			if code == http.StatusOK || (r.Success && code < 300) {
				t.Errorf("%s %s (BG) as %s lọt: %s", c.method, pBG, who, body)
			}
		}
		// Cùng route trên thứ của HN: tài khoản HN có quyền màn đó thì KHÔNG bị chặn
		// vì nơi (có thể lỗi nghiệp vụ khác, nhưng không phải 404 "không tìm thấy").
		code, r, body := h.do(c.method, pHN, "hnops", c.body)
		if code == http.StatusNotFound && r.Error != nil && strings.Contains(r.Error.Message, "Không tìm thấy") &&
			!strings.Contains(c.pathBG, "/the/") && !strings.Contains(c.pathBG, "/label/") && !strings.Contains(c.pathBG, "/packing/") {
			t.Errorf("%s %s (HN) as hnops bị chặn nhầm: %s", c.method, pHN, body)
		}
		// Admin không bị chặn vì nơi: route theo ID của BG không ra 403 nơi sản xuất.
		code, r, body = h.do(c.method, pBG, "admin", c.body)
		if code == http.StatusForbidden && r.Error != nil && strings.Contains(r.Error.Message, "xưởng") {
			t.Errorf("%s %s as admin bị chặn vì nơi: %s", c.method, pBG, body)
		}
	}
	// Chi tiết batch / đơn của HN: 200 cho HN.
	for _, p := range []string{fmt.Sprintf("/api/batches/%d", hn), fmt.Sprintf("/api/orders/%d", oHN), fmt.Sprintf("/api/items/%d", f.itemHN.ID)} {
		if code, _, body := h.do("GET", p, "hnprod", ""); code != http.StatusOK {
			t.Errorf("GET %s as HN: %d %s", p, code, body)
		}
	}
	// Đơn tách 2 nơi: HN xem được chi tiết; phần BG mang production_site để web ghi "xưởng BG".
	code, r, body := h.do("GET", fmt.Sprintf("/api/orders/%d", f.orderSplit.ID), "hnprod", "")
	if code != http.StatusOK {
		t.Fatalf("GET đơn tách as HN: %d %s", code, body)
	}
	if !strings.Contains(string(r.Data), `"production_site":"BG"`) || !strings.Contains(string(r.Data), `"production_site":"HN"`) {
		t.Errorf("chi tiết đơn tách thiếu production_site từng phần: %s", string(r.Data))
	}
}

func TestSiteScope_ScansAndShipping(t *testing.T) {
	h := newSiteHarness(t)
	f := h.seed()
	type scanCase struct {
		method, path, body string
		want               int // với tài khoản HN
		msg                string
	}
	j := func(format string, a ...any) string { return fmt.Sprintf(format, a...) }
	cases := []scanCase{
		// Mã của BG = như không có.
		{"POST", "/api/qc/scan", j(`{"code":%q}`, f.itemBG.InternalCode), 404, ""},
		{"POST", "/api/qc/scan", j(`{"item_id":%d}`, f.itemSplitBG.ID), 404, ""},
		{"POST", "/api/qc/scan-order", j(`{"code":%q}`, f.orderBG.InternalCode), 404, ""},
		{"POST", "/api/qc/pass", j(`{"code":%q}`, f.itemBG.InternalCode), 404, ""},
		{"POST", "/api/qc/fail", j(`{"code":%q}`, f.itemBG.InternalCode), 404, ""},
		{"POST", "/api/orders/label-scan", j(`{"code":%q}`, f.orderBG.InternalCode), 404, ""},
		{"POST", "/api/orders/ship-scan", j(`{"code":%q}`, f.orderBG.InternalCode), 404, ""},
		{"POST", "/api/orders/ship-to-carrier", j(`{"order_ids":[%d]}`, f.orderBG.ID), 404, ""},
		{"POST", "/api/orders/the/preflight", j(`{"order_ids":[%d]}`, f.orderBG.ID), 404, ""},
		{"POST", "/api/packing/scan", j(`{"code":%q}`, f.itemBG.InternalCode), 404, ""},
		{"POST", "/api/handoffs", j(`{"order_id":%d}`, f.orderBG.ID), 404, ""},
		{"POST", "/api/baskets", j(`{"order_id":%d}`, f.orderBG.ID), 404, ""},
		{"POST", "/api/baskets/lookup", j(`{"code":%q}`, f.orderBG.InternalCode), 404, ""},
		{"POST", fmt.Sprintf("/api/orders/%d/the/check", f.orderBG.ID), "", 404, ""},
		// Đơn chưa vào batch nào: không thuộc HN.
		{"POST", "/api/orders/ship-to-carrier", j(`{"order_ids":[%d]}`, f.orderNoBatch.ID), 404, ""},
		{"POST", "/api/baskets/lookup", j(`{"code":%q}`, f.orderNoBatch.InternalCode), 404, ""},
		// Đơn tách 2 nơi: 403 kèm lý do.
		{"POST", "/api/orders/label-scan", j(`{"code":%q}`, f.orderSplit.InternalCode), 403, "xưởng BG"},
		{"POST", "/api/orders/ship-scan", j(`{"code":%q}`, f.orderSplit.InternalCode), 403, "xưởng BG"},
		{"POST", "/api/orders/ship-to-carrier", j(`{"order_ids":[%d,%d]}`, f.orderHN.ID, f.orderSplit.ID), 403, "xưởng BG"},
		{"POST", "/api/orders/the/preflight", j(`{"order_ids":[%d]}`, f.orderSplit.ID), 403, "xưởng BG"},
		{"POST", "/api/packing/scan", j(`{"code":%q}`, f.itemSplitHN.InternalCode), 403, "xưởng BG"},
		{"POST", "/api/handoffs", j(`{"order_id":%d}`, f.orderSplit.ID), 403, "xưởng BG"},
		{"POST", "/api/baskets", j(`{"order_id":%d}`, f.orderSplit.ID), 403, "xưởng BG"},
		{"POST", "/api/baskets/lookup", j(`{"code":%q}`, f.orderSplit.InternalCode), 403, "xưởng BG"},
		// Hỏi THE có thể gỡ label đã huỷ: là bước xuất kho.
		{"POST", fmt.Sprintf("/api/orders/%d/the/check", f.orderSplit.ID), "", 403, "xưởng BG"},
	}
	for _, c := range cases {
		code, r, body := h.do(c.method, c.path, "hnops", c.body)
		if code != c.want {
			t.Errorf("%s %s %s as hnops: %d, muốn %d — %s", c.method, c.path, c.body, code, c.want, body)
			continue
		}
		if c.msg != "" && (r.Error == nil || !strings.Contains(r.Error.Message, c.msg)) {
			t.Errorf("%s %s as hnops: lý do %q thiếu %q", c.method, c.path, body, c.msg)
		}
		if c.want == http.StatusForbidden && (r.Error == nil || r.Error.Code != services.SplitSiteCode) {
			t.Errorf("%s %s as hnops: mã lỗi %q, muốn %s", c.method, c.path, body, services.SplitSiteCode)
		}
		// Admin không bị chặn vì nơi.
		code, r, body = h.do(c.method, c.path, "admin", c.body)
		if r.Error != nil && strings.Contains(r.Error.Message, "xưởng") {
			t.Errorf("%s %s as admin bị chặn vì nơi: %d %s", c.method, c.path, code, body)
		}
	}
	// Lấy / in label và chọn đơn vị gửi của đơn tách 2 nơi: 403 như in label.
	for _, c := range []scanCase{
		{"GET", fmt.Sprintf("/api/orders/%d/the/label", f.orderSplit.ID), "", 403, "xưởng BG"},
		{"GET", fmt.Sprintf("/api/orders/%d/label/external", f.orderSplit.ID), "", 403, "xưởng BG"},
		{"PUT", fmt.Sprintf("/api/orders/%d/shipping-channel", f.orderSplit.ID), `{"shipping_channel_id":null}`, 403, "xưởng BG"},
	} {
		code, r, body := h.do(c.method, c.path, "hnops", c.body)
		if code != c.want || r.Error == nil || !strings.Contains(r.Error.Message, c.msg) || r.Error.Code != services.SplitSiteCode {
			t.Errorf("%s %s (đơn tách) as hnops: %d %s, muốn %d %s %q", c.method, c.path, code, body, c.want, services.SplitSiteCode, c.msg)
		}
	}
	// Thứ của HN: quét được (có thể lỗi nghiệp vụ khác nhưng không phải 404 / 403 vì nơi).
	for _, c := range []scanCase{
		{"POST", "/api/qc/scan", j(`{"code":%q}`, f.itemHN.InternalCode), 200, ""},
		{"POST", "/api/qc/scan-order", j(`{"code":%q}`, f.orderHN.InternalCode), 200, ""},
		{"POST", "/api/orders/label-scan", j(`{"code":%q}`, f.orderHN.InternalCode), 200, ""},
		{"POST", "/api/baskets/lookup", j(`{"code":%q}`, f.orderHN.InternalCode), 200, ""},
	} {
		code, _, body := h.do(c.method, c.path, "hnops", c.body)
		if code != c.want {
			t.Errorf("%s %s (HN) as hnops: %d, muốn %d — %s", c.method, c.path, code, c.want, body)
		}
	}
	// Tra giỏ: đơn / tem / nhãn giỏ thuộc BG trả ĐÚNG câu "không thấy" như mã không
	// có — không lộ là đơn BG tồn tại (kể cả đơn không giỏ, không dựng được kết quả).
	for _, c := range []struct{ code, ghost, want string }{
		{f.orderBG.InternalCode, "999999", "Không tìm thấy đơn nào khớp mã vừa quét"},
		{f.orderNoBatch.InternalCode, "999998", "Không tìm thấy đơn nào khớp mã vừa quét"},
		{f.itemBG.InternalCode, "999999_1/1", "Không tìm thấy sản phẩm nào khớp mã vừa quét"},
		{fmt.Sprintf("GIO-%d", f.basketBG.Number), "", fmt.Sprintf("Giỏ số %d đang trống — không có đơn nào trong giỏ này", f.basketBG.Number)},
	} {
		code, r, body := h.do("POST", "/api/baskets/lookup", "hnops", j(`{"code":%q}`, c.code))
		if code != http.StatusNotFound || r.Error == nil || r.Error.Message != c.want {
			t.Errorf("tra giỏ %q as hnops: %d %s, muốn 404 %q", c.code, code, body, c.want)
		}
		if c.ghost != "" {
			if gc, gr, gbody := h.do("POST", "/api/baskets/lookup", "hnops", j(`{"code":%q}`, c.ghost)); gc != code || gr.Error == nil || gr.Error.Message != c.want {
				t.Errorf("mã không có %q: %d %s, phải giống hệt mã BG %q", c.ghost, gc, gbody, c.code)
			}
		}
		// Admin vẫn tra ra.
		if code, _, body := h.do("POST", "/api/baskets/lookup", "admin", j(`{"code":%q}`, c.code)); code == http.StatusNotFound && c.code != f.orderNoBatch.InternalCode {
			t.Errorf("tra giỏ %q as admin: %d %s", c.code, code, body)
		}
	}
	// Quá số đơn mỗi lượt: 400 giới hạn TRƯỚC khi kiểm nơi (đơn đầu là BG vẫn ra 400,
	// không phải 404), cả gửi hàng lẫn preflight; preflight giới hạn cả với admin.
	many := make([]string, 0, services.MaxShipBatch+1)
	many = append(many, fmt.Sprint(f.orderBG.ID))
	for i := 0; len(many) <= services.MaxShipBatch; i++ {
		many = append(many, fmt.Sprint(900000+i))
	}
	manyBody := `{"order_ids":[` + strings.Join(many, ",") + `]}`
	for _, c := range []struct{ path, who string }{
		{"/api/orders/ship-to-carrier", "hnops"},
		{"/api/orders/the/preflight", "hnops"},
		{"/api/orders/the/preflight", "admin"},
	} {
		code, r, body := h.do("POST", c.path, c.who, manyBody)
		if code != http.StatusBadRequest || r.Error == nil || !strings.Contains(r.Error.Message, fmt.Sprintf("tối đa %d đơn", services.MaxShipBatch)) {
			t.Errorf("%s %d đơn as %s: %d %s, muốn 400 giới hạn", c.path, len(many), c.who, code, truncate(body))
		}
	}
	// QC Đạt / Hỏng một sản phẩm còn phần ở BG: 403.
	h.db.Create(&models.BatchItem{BatchID: f.batchBG.ID, OrderItemID: f.itemHN.ID, MaterialID: f.mat.ID, Attempt: 2, Status: models.StatusPending})
	code, r, body := h.do("POST", "/api/qc/pass", "hnops", j(`{"code":%q}`, f.itemHN.InternalCode))
	if code != http.StatusForbidden || r.Error == nil || !strings.Contains(r.Error.Message, "xưởng BG") || r.Error.Code != services.SplitSiteCode {
		t.Errorf("QC pass sản phẩm còn phần BG as HN: %d %s", code, body)
	}
}

// Đơn tách 2 nơi: máy chủ trả mã riêng SPLIT_SITE_ORDER kèm nguyên câu tiếng Việt.
// Mã FORBIDDEN thì web thay bằng câu chung "Bạn không có quyền…" (utils/api-error.ts)
// và xưởng HN không biết vì sao không xuất được — lỗi 09/12 trên màn Chờ gửi hàng.
func TestSiteScope_SplitOrderMessage(t *testing.T) {
	h := newSiteHarness(t)
	f := h.seed()
	const want = "Đơn còn phần ở xưởng BG, admin xử lý (gom về một nơi rồi mới xuất kho / gửi hãng)"
	split := f.orderSplit
	for _, c := range []struct{ flow, method, path, body string }{
		{"xuất kho", "POST", "/api/orders/ship-scan", fmt.Sprintf(`{"code":%q}`, split.InternalCode)},
		{"giỏ chờ (tra mã)", "POST", "/api/baskets/lookup", fmt.Sprintf(`{"code":%q}`, split.InternalCode)},
		{"giỏ chờ (bỏ vào giỏ)", "POST", "/api/baskets", fmt.Sprintf(`{"order_id":%d}`, split.ID)},
		{"gửi hãng", "POST", "/api/orders/ship-to-carrier", fmt.Sprintf(`{"order_ids":[%d]}`, split.ID)},
		{"kiểm THE", "POST", fmt.Sprintf("/api/orders/%d/the/check", split.ID), ""},
		{"kiểm THE trước khi gửi", "POST", "/api/orders/the/preflight", fmt.Sprintf(`{"order_ids":[%d]}`, split.ID)},
	} {
		code, r, body := h.do(c.method, c.path, "hnops", c.body)
		if code != http.StatusForbidden || r.Error == nil || r.Error.Code != services.SplitSiteCode || r.Error.Message != want {
			t.Errorf("%s (%s %s) as hnops: %d %s — muốn 403 %s %q", c.flow, c.method, c.path, code, truncate(body), services.SplitSiteCode, want)
		}
	}
	// QC Đạt một sản phẩm còn phần ở BG: cùng mã, câu riêng của sản phẩm.
	h.db.Create(&models.BatchItem{BatchID: f.batchBG.ID, OrderItemID: f.itemHN.ID, MaterialID: f.mat.ID, Attempt: 2, Status: models.StatusPending})
	code, r, body := h.do("POST", "/api/qc/pass", "hnops", fmt.Sprintf(`{"code":%q}`, f.itemHN.InternalCode))
	if code != http.StatusForbidden || r.Error == nil || r.Error.Code != services.SplitSiteCode || r.Error.Message != "Sản phẩm còn phần ở xưởng BG, admin xử lý" {
		t.Errorf("QC pass sản phẩm còn phần BG as hnops: %d %s", code, truncate(body))
	}
}

// Nơi sản xuất của ĐƠN (Nghĩa 09/12, #12870): suy từ batch giữ phần còn sống —
// BG, HN, SPLIT (tách 2 nơi); chưa vào batch = BG; phần huỷ ở QC và dòng đã huỷ
// không tính. Nhãn ở danh sách sản phẩm / danh sách đơn (?with_site=1) và chi tiết
// đơn; ô lọc ?production_site= khớp đúng nhãn; tài khoản HN không bị nới.
func TestSiteScope_OrderSiteLabelAndFilter(t *testing.T) {
	h := newSiteHarness(t)
	f := h.seed()
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	newOrder := func(code string) (*models.Order, *models.OrderItem) {
		o := &models.Order{InternalCode: code, StoreOrderID: "SO-" + code, SellerID: f.seller.ID,
			ReviewStatus: models.ReviewApproved, SellerStatus: models.SellerStatusProduction,
			ShippingName: "Jane", ShippingCountry: "US"}
		must(h.db.Create(o).Error, "order "+code)
		it := &models.OrderItem{OrderID: o.ID, InternalCode: code + "_1/1", SKUCode: "SKU-S", Quantity: 1, LineNo: 1,
			DesignStatus: models.DesignReady, MockupURL: "https://m/x.png"}
		must(h.db.Create(it).Error, "item "+code)
		return o, it
	}
	part := func(b *models.Batch, it *models.OrderItem, attempt int, scrapped bool) {
		bi := &models.BatchItem{BatchID: b.ID, OrderItemID: it.ID, MaterialID: f.mat.ID, Attempt: attempt, Status: models.StatusPending}
		if scrapped {
			now := time.Now()
			bi.ScrappedAt = &now
		}
		must(h.db.Create(bi).Error, "batch item")
	}
	// Tấm ở HN bị huỷ ở QC, làm lại ở BG: đơn giờ là BG (HN vẫn THẤY đơn vì đã làm tấm hỏng).
	orderScrap, itemScrap := newOrder("719001")
	part(f.batchHN, itemScrap, 1, true)
	part(f.batchBG, itemScrap, 2, false)
	// Dòng ở HN đã huỷ, dòng còn lại ở BG: đơn là BG.
	orderCancel, itemCancelBG := newOrder("719002")
	part(f.batchBG, itemCancelBG, 1, false)
	itemCancelHN := &models.OrderItem{OrderID: orderCancel.ID, InternalCode: "719002_2/2", SKUCode: "SKU-S", Quantity: 1, LineNo: 2,
		DesignStatus: models.DesignReady, MockupURL: "https://m/x.png", CancellationStatus: models.CancellationApproved}
	must(h.db.Create(itemCancelHN).Error, "item huỷ")
	part(f.batchHN, itemCancelHN, 1, false)

	wantSite := map[uint]string{
		f.orderBG.ID: "BG", f.orderHN.ID: "HN", f.orderSplit.ID: "SPLIT", f.orderNoBatch.ID: "BG",
		orderScrap.ID: "BG", orderCancel.ID: "BG",
	}
	wantSites := map[uint]string{ // production_sites nối bằng "+", rỗng = chưa vào batch
		f.orderBG.ID: "BG", f.orderHN.ID: "HN", f.orderSplit.ID: "BG+HN", f.orderNoBatch.ID: "",
		orderScrap.ID: "BG", orderCancel.ID: "BG",
	}
	type orderSite struct {
		ID              uint     `json:"id"`
		ProductionSite  string   `json:"production_site"`
		ProductionSites []string `json:"production_sites"`
	}
	check := func(where string, o orderSite) {
		t.Helper()
		want, ok := wantSite[o.ID]
		if !ok {
			return
		}
		if o.ProductionSite != want || strings.Join(o.ProductionSites, "+") != wantSites[o.ID] {
			t.Errorf("%s: đơn %d nơi %q %v, muốn %q [%s]", where, o.ID, o.ProductionSite, o.ProductionSites, want, wantSites[o.ID])
		}
	}
	// Danh sách sản phẩm (màn Đơn hàng / Sản phẩm) và danh sách đơn, kèm ?with_site=1.
	items := func(who, query string) []struct {
		ID    uint      `json:"id"`
		Order orderSite `json:"order"`
	} {
		t.Helper()
		code, r, body := h.do("GET", "/api/items?page_size=100"+query, who, "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/items%s as %s: %d %s", query, who, code, truncate(body))
		}
		var rows []struct {
			ID    uint      `json:"id"`
			Order orderSite `json:"order"`
		}
		must(json.Unmarshal(r.Data, &rows), "parse items")
		return rows
	}
	orders := func(who, query string) []orderSite {
		t.Helper()
		code, r, body := h.do("GET", "/api/orders?page_size=100"+query, who, "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/orders%s as %s: %d %s", query, who, code, truncate(body))
		}
		var rows []orderSite
		must(json.Unmarshal(r.Data, &rows), "parse orders")
		return rows
	}
	seen := map[uint]bool{}
	for _, it := range items("admin", "&with_site=1") {
		check("items", it.Order)
		seen[it.Order.ID] = true
	}
	for _, o := range orders("admin", "&with_site=1") {
		check("orders", o)
	}
	for id := range wantSite {
		if !seen[id] {
			t.Errorf("items as admin thiếu đơn %d", id)
		}
	}
	// Không xin ?with_site thì không tốn câu lệnh, không có trường (màn khác giữ nguyên).
	for _, o := range orders("admin", "") {
		if o.ProductionSite != "" {
			t.Errorf("orders không with_site vẫn có production_site: đơn %d %q", o.ID, o.ProductionSite)
		}
	}
	// Chi tiết đơn luôn có nơi.
	for id := range wantSite {
		code, r, body := h.do("GET", fmt.Sprintf("/api/orders/%d", id), "admin", "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/orders/%d: %d %s", id, code, truncate(body))
		}
		var o orderSite
		must(json.Unmarshal(r.Data, &o), "parse order")
		check("chi tiết", o)
	}

	// Ô lọc khớp đúng nhãn — trên cả hai danh sách; "SPLIT" ra đủ MỌI sản phẩm của đơn tách.
	filterOrders := func(who, site string) []uint {
		var ids []uint
		for _, o := range orders(who, "&production_site="+site) {
			if _, ok := wantSite[o.ID]; ok {
				ids = append(ids, o.ID)
			}
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		return ids
	}
	filterItems := func(who, site string) []uint {
		var ids []uint
		for _, it := range items(who, "&production_site="+site) {
			ids = append(ids, it.ID)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		return ids
	}
	for _, c := range []struct {
		site       string
		wantOrders []uint
		wantItems  []uint
	}{
		{"BG", []uint{f.orderBG.ID, f.orderNoBatch.ID, orderScrap.ID, orderCancel.ID},
			[]uint{f.itemBG.ID, f.itemNoBatch.ID, itemScrap.ID, itemCancelBG.ID}},
		{"hn", []uint{f.orderHN.ID}, []uint{f.itemHN.ID}},
		{"SPLIT", []uint{f.orderSplit.ID}, []uint{f.itemSplitBG.ID, f.itemSplitHN.ID}},
	} {
		if got := filterOrders("admin", c.site); !sameIDs(got, append([]uint(nil), c.wantOrders...)) {
			t.Errorf("orders ?production_site=%s: %v, muốn %v", c.site, got, c.wantOrders)
		}
		if got := filterItems("admin", c.site); !sameIDs(got, append([]uint(nil), c.wantItems...)) {
			t.Errorf("items ?production_site=%s: %v, muốn %v", c.site, got, c.wantItems)
		}
	}
	// Giá trị lạ → 400 INVALID_PRODUCTION_SITE, ở danh sách lẫn mọi file xuất dùng
	// chung bộ lọc (không âm thầm bỏ lọc rồi ra đủ mọi đơn); câu nêu giá trị hợp lệ.
	for _, c := range []struct{ who, path string }{
		{"admin", "/api/orders?production_site=XX"},
		{"admin", "/api/items?production_site=HP"},
		{"admin", "/api/items?production_site=SPLIT,HN"},
		{"hnops", "/api/items?production_site=HP"},
		{"admin", "/api/items/export.xlsx?production_site=HP"},
		{"tech", "/api/orders/export/import-template.xlsx?production_site=HP"},
		{"admin", "/api/orders/tracking/export.xlsx?production_site=HP"},
	} {
		code, r, body := h.do("GET", c.path, c.who, "")
		if code != http.StatusBadRequest || r.Error == nil || r.Error.Code != services.InvalidSiteCode ||
			!strings.Contains(r.Error.Message, "BG, HN, SPLIT") {
			t.Errorf("%s as %s: %d %s, muốn 400 %s kèm giá trị hợp lệ", c.path, c.who, code, truncate(body), services.InvalidSiteCode)
		}
	}
	// Rỗng = không lọc, như khi không gửi.
	if got, all := filterOrders("admin", ""), orders("admin", ""); len(got) != len(wantSite) || len(all) < len(wantSite) {
		t.Errorf("orders ?production_site= (rỗng) phải ra đủ: %v", got)
	}

	// Tài khoản HN: ô lọc chỉ thu hẹp trong phần HN thấy (luật THẤY giữ nguyên: mọi
	// phần từng ở HN, kể cả tấm huỷ ở QC, dòng đã huỷ), không mở ra đơn BG thuần.
	hnVisible := map[uint]bool{f.orderHN.ID: true, f.orderSplit.ID: true, orderScrap.ID: true, orderCancel.ID: true}
	for _, site := range []string{"", "BG", "HN", "SPLIT"} {
		for _, id := range filterOrders("hnops", site) {
			if !hnVisible[id] {
				t.Errorf("hnops ?production_site=%q thấy đơn %d ngoài phần HN", site, id)
			}
		}
		for _, it := range items("hnops", "&with_site=1&production_site="+site) {
			if !hnVisible[it.Order.ID] {
				t.Errorf("hnops items ?production_site=%q thấy đơn %d ngoài phần HN", site, it.Order.ID)
			}
			// Nhãn là của CẢ đơn dù HN chỉ thấy dòng của mình (đơn tách vẫn SPLIT).
			check("items hnops", it.Order)
		}
	}
	if got := filterOrders("hnops", "SPLIT"); !sameIDs(got, []uint{f.orderSplit.ID}) {
		t.Errorf("hnops ?production_site=SPLIT: %v, muốn [%d]", got, f.orderSplit.ID)
	}
	if got := filterOrders("hnops", "BG"); !sameIDs(got, []uint{orderScrap.ID, orderCancel.ID}) {
		t.Errorf("hnops ?production_site=BG: %v, muốn [%d %d] (đơn từng có phần ở HN, giờ phần sống ở BG)", got, orderScrap.ID, orderCancel.ID)
	}
	if got := filterOrders("hnops", ""); !sameIDs(got, []uint{f.orderHN.ID, f.orderSplit.ID, orderScrap.ID, orderCancel.ID}) {
		t.Errorf("hnops không lọc: %v — luật thấy của HN không được đổi", got)
	}
}

func TestSiteScope_ForcedOffFeatures(t *testing.T) {
	h := newSiteHarness(t)
	f := h.seed()
	// hnops có tick OPS (gần như mọi màn) nhưng bị giới hạn nơi: các màn ngoài
	// danh sách cho phép bị máy chủ tắt hẳn.
	cases := []struct{ method, path string }{
		{"POST", "/api/batches"},
		{"POST", "/api/batches/auto"},
		{"PUT", fmt.Sprintf("/api/batches/%d/links", f.batchHN.ID)},
		{"DELETE", fmt.Sprintf("/api/batches/%d", f.batchHN.ID)},
		{"POST", fmt.Sprintf("/api/batches/%d/remove-items", f.batchHN.ID)},
		{"PATCH", "/api/batches/production-site"},
		{"GET", "/api/design-queue"},
		{"GET", "/api/design-queue/material-buckets"},
		{"GET", "/api/review/orders"},
		{"POST", "/api/orders/import"},
		{"POST", "/api/orders"},
		{"PUT", fmt.Sprintf("/api/orders/%d", f.orderHN.ID)},
		{"POST", fmt.Sprintf("/api/orders/%d/cancel", f.orderHN.ID)},
		{"POST", fmt.Sprintf("/api/orders/%d/warranty", f.orderHN.ID)},
		{"PATCH", fmt.Sprintf("/api/orders/%d/tracking", f.orderHN.ID)},
		{"GET", "/api/orders/tracking/export.xlsx"},
		{"POST", "/api/tracking/sync"},
		{"GET", "/api/cancellation-requests"},
		{"GET", "/api/import-jobs"},
		{"GET", "/api/stores"},
		{"GET", fmt.Sprintf("/api/sellers/%d", f.seller.ID)},
		{"POST", "/api/sellers"},
		{"GET", "/api/master-data/export.xlsx"},
		{"GET", fmt.Sprintf("/api/notes/%d", f.noteHN.ID)},
		{"POST", "/api/notes"},
		{"GET", "/api/audit-logs"},
		{"GET", "/api/users"},
	}
	for _, c := range cases {
		if code, _, body := h.do(c.method, c.path, "hnops", "{}"); code != http.StatusForbidden {
			t.Errorf("%s %s as hnops: %d, muốn 403 — %s", c.method, c.path, code, body)
		}
	}
	// Cùng các route đó, tài khoản OPS cũ (không gán nơi) vẫn qua cửa quyền như trước
	// (trừ màn chỉ dành cho admin).
	adminOnly := map[string]bool{"/api/batches/production-site": true, "/api/audit-logs": true, "/api/users": true}
	for _, c := range cases {
		if adminOnly[c.path] {
			continue
		}
		if code, _, body := h.do(c.method, c.path, "ops", "{}"); code == http.StatusForbidden {
			t.Errorf("%s %s as ops cũ bị 403 — %s", c.method, c.path, body)
		}
	}

	// /api/me: nơi sản xuất + quyền đã giao với danh sách cho phép.
	_, r, _ := h.do("GET", "/api/me", "hnops", "")
	var me struct {
		ProductionSite       string   `json:"production_site"`
		EffectivePermissions []string `json:"effective_permissions"`
	}
	if err := json.Unmarshal(r.Data, &me); err != nil {
		t.Fatal(err)
	}
	if me.ProductionSite != models.SiteHN {
		t.Errorf("/api/me production_site=%q", me.ProductionSite)
	}
	for _, p := range me.EffectivePermissions {
		if !models.SiteAllowedPerm(p) {
			t.Errorf("/api/me của HN còn quyền ngoài danh sách cho phép: %s", p)
		}
	}
	if len(me.EffectivePermissions) == 0 {
		t.Errorf("/api/me của HN không còn quyền nào")
	}
	// Tài khoản cũ: quyền y như vai trò.
	_, r, _ = h.do("GET", "/api/me", "ops", "")
	var meOps struct {
		ProductionSite       string   `json:"production_site"`
		EffectivePermissions []string `json:"effective_permissions"`
	}
	_ = json.Unmarshal(r.Data, &meOps)
	if meOps.ProductionSite != "" || !sameIDsStr(meOps.EffectivePermissions, models.EffectivePerms(models.RoleOps, nil)) {
		t.Errorf("/api/me của OPS cũ đổi: %+v", meOps)
	}
}

func sameIDsStr(a, b []string) bool {
	a, b = append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return strings.Join(a, ",") == strings.Join(b, ",")
}

func TestSiteScope_AdminMovesBatches(t *testing.T) {
	h := newSiteHarness(t)
	f := h.seed()
	// Không phải admin: 403 (kể cả tài khoản cũ có quyền tạo batch).
	for _, who := range []string{"ops", "prod", "hnops"} {
		if code, _, body := h.do("PATCH", "/api/batches/production-site", who, fmt.Sprintf(`{"batch_ids":[%d],"production_site":"HN"}`, f.batchBG.ID)); code != http.StatusForbidden {
			t.Errorf("chuyển nơi as %s: %d, muốn 403 — %s", who, code, body)
		}
	}
	if code, _, _ := h.do("PATCH", "/api/batches/production-site", "admin", fmt.Sprintf(`{"batch_ids":[%d],"production_site":"XX"}`, f.batchBG.ID)); code != http.StatusBadRequest {
		t.Errorf("nơi lạ: %d, muốn 400", code)
	}
	if code, _, _ := h.do("PATCH", "/api/batches/production-site", "admin", `{"batch_ids":[],"production_site":"HN"}`); code != http.StatusBadRequest {
		t.Errorf("không chọn batch: %d, muốn 400", code)
	}
	// Trước khi chuyển: HN không thấy batch BG.
	if code, _, _ := h.do("GET", fmt.Sprintf("/api/batches/%d", f.batchBG.ID), "hnprod", ""); code != http.StatusNotFound {
		t.Fatalf("HN xem batch BG trước khi chuyển: %d", code)
	}
	code, r, body := h.do("PATCH", "/api/batches/production-site", "admin",
		fmt.Sprintf(`{"batch_ids":[%d,%d],"production_site":"hn"}`, f.batchBG.ID, f.batchHN.ID))
	if code != http.StatusOK {
		t.Fatalf("admin chuyển nơi: %d %s", code, body)
	}
	var res services.SetBatchSiteResult
	_ = json.Unmarshal(r.Data, &res)
	// batchHN đã ở HN: chỉ batchBG đổi. Sau khi chuyển, đơn tách cũ nằm trọn ở HN.
	if res.Updated != 1 || res.ProductionSite != models.SiteHN || res.SplitOrders != 0 {
		t.Errorf("kết quả chuyển: %+v", res)
	}
	if code, _, _ := h.do("GET", fmt.Sprintf("/api/batches/%d", f.batchBG.ID), "hnprod", ""); code != http.StatusOK {
		t.Errorf("HN xem batch vừa chuyển sang HN: %d", code)
	}
	// Đơn tách cũ giờ nằm trọn ở HN: HN in label được (không còn 403 vì nơi).
	if _, r, body := h.do("POST", "/api/orders/label-scan", "hnops", fmt.Sprintf(`{"code":%q}`, f.orderSplit.InternalCode)); r.Error != nil && strings.Contains(r.Error.Message, "xưởng") {
		t.Errorf("đơn đã gom về HN vẫn bị chặn: %s", body)
	}
	// Chuyển một batch về BG: đơn có phần ở cả hai nơi được đếm để cảnh báo.
	_, r, _ = h.do("PATCH", "/api/batches/production-site", "tech", fmt.Sprintf(`{"batch_ids":[%d],"production_site":"BG"}`, f.batchBG.ID))
	_ = json.Unmarshal(r.Data, &res)
	if res.Updated != 1 || res.SplitOrders != 1 {
		t.Errorf("chuyển về BG: %+v, muốn updated 1 + 1 đơn tách", res)
	}
	// Nhật ký: mỗi lần một batch đổi thật ghi một dòng (2 lần đổi batchBG). Nhật
	// ký ghi nền (AuditService), nên chờ tối đa 2 giây.
	var n int64
	for i := 0; i < 40; i++ {
		h.db.Model(&models.AuditLog{}).Where("action = ?", "BATCH_SITE_CHANGE").Count(&n)
		if n >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n != 2 {
		t.Errorf("nhật ký BATCH_SITE_CHANGE: %d dòng, muốn 2", n)
	}
}

func TestSiteScope_UserForm(t *testing.T) {
	h := newSiteHarness(t)
	h.seed()
	code, _, body := h.do("POST", "/api/users", "admin", `{"email":"a2@t","password":"secret1","full_name":"A2","role":"ADMIN","production_site":"HN"}`)
	if code != http.StatusBadRequest {
		t.Errorf("ADMIN + nơi: %d, muốn 400 — %s", code, body)
	}
	code, _, _ = h.do("POST", "/api/users", "admin", `{"email":"q@t","password":"secret1","full_name":"Q","role":"QC","production_site":"XX"}`)
	if code != http.StatusBadRequest {
		t.Errorf("nơi lạ: %d, muốn 400", code)
	}
	code, r, body := h.do("POST", "/api/users", "admin", `{"email":"qhn@t","password":"secret1","full_name":"QC HN","role":"QC","production_site":"hn"}`)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("tạo QC HN: %d %s", code, body)
	}
	var u models.User
	_ = json.Unmarshal(r.Data, &u)
	if u.ProductionSite != models.SiteHN {
		t.Fatalf("tạo QC HN: production_site=%q", u.ProductionSite)
	}
	// Khoá / mở khoá chỉ gửi is_active: giữ nguyên nơi.
	h.do("PUT", fmt.Sprintf("/api/users/%d", u.ID), "admin", `{"is_active":false}`)
	h.db.First(&u, u.ID)
	if u.ProductionSite != models.SiteHN || u.IsActive {
		t.Errorf("khoá tài khoản làm mất nơi: %+v", u)
	}
	// Bỏ giới hạn.
	h.do("PUT", fmt.Sprintf("/api/users/%d", u.ID), "admin", `{"production_site":""}`)
	h.db.First(&u, u.ID)
	if u.ProductionSite != "" {
		t.Errorf("bỏ giới hạn: production_site=%q", u.ProductionSite)
	}
	// Gán lại rồi đổi sang ADMIN không gửi nơi: tự bỏ giới hạn.
	h.do("PUT", fmt.Sprintf("/api/users/%d", u.ID), "admin", `{"production_site":"HN"}`)
	h.do("PUT", fmt.Sprintf("/api/users/%d", u.ID), "admin", `{"role":"ADMIN"}`)
	h.db.First(&u, u.ID)
	if u.Role != models.RoleAdmin || u.ProductionSite != "" {
		t.Errorf("đổi sang ADMIN còn nơi: role=%s site=%q", u.Role, u.ProductionSite)
	}
	// Danh sách tài khoản trả production_site.
	_, r, _ = h.do("GET", "/api/users", "admin", "")
	if !strings.Contains(string(r.Data), `"production_site":"HN"`) {
		t.Errorf("danh sách user thiếu production_site HN: %s", string(r.Data))
	}
}

// Login và /api/me trả nơi THỰC đang áp (UserSite), không phải giá trị thô trong DB:
// admin lỡ có nơi trong DB (API không cho, chỉ sửa tay DB) → "" và đủ quyền admin;
// mã viết thường / có khoảng trắng → chuẩn hoá, quyền thu hẹp.
func TestSiteScope_MeReturnsEffectiveSite(t *testing.T) {
	h := newSiteHarness(t)
	hash, err := auth.HashPassword("secret1")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	for _, u := range []struct {
		email  string
		role   models.Role
		stored string
	}{
		{"oddadmin@t", models.RoleAdmin, "HN"},
		{"lowerhn@t", models.RoleProduction, " hn "},
	} {
		row := &models.User{Email: u.email, PasswordHash: hash, FullName: u.email, Role: u.role, IsActive: true}
		if err := h.db.Create(row).Error; err != nil {
			t.Fatalf("seed %s: %v", u.email, err)
		}
		if err := h.db.Model(row).Update("production_site", u.stored).Error; err != nil {
			t.Fatalf("site %s: %v", u.email, err)
		}
	}
	type meUser struct {
		ProductionSite       string   `json:"production_site"`
		EffectivePermissions []string `json:"effective_permissions"`
	}
	for _, c := range []struct {
		email, want string
		narrowed    bool
	}{
		{"oddadmin@t", "", false},
		{"lowerhn@t", models.SiteHN, true},
	} {
		code, r, body := h.do("POST", "/api/auth/login", "", fmt.Sprintf(`{"email":%q,"password":"secret1"}`, c.email))
		if code != http.StatusOK {
			t.Fatalf("login %s: %d %s", c.email, code, body)
		}
		var lr struct {
			Token string `json:"token"`
			User  meUser `json:"user"`
		}
		if err := json.Unmarshal(r.Data, &lr); err != nil {
			t.Fatalf("login %s: %v", c.email, err)
		}
		h.tokens[c.email] = lr.Token
		_, r, body = h.do("GET", "/api/me", c.email, "")
		var me meUser
		if err := json.Unmarshal(r.Data, &me); err != nil {
			t.Fatalf("me %s: %v (%s)", c.email, err, body)
		}
		for what, got := range map[string]meUser{"login": lr.User, "/api/me": me} {
			if got.ProductionSite != c.want {
				t.Errorf("%s %s: production_site=%q, muốn %q", what, c.email, got.ProductionSite, c.want)
			}
			outside := 0
			for _, p := range got.EffectivePermissions {
				if !models.SiteAllowedPerm(p) {
					outside++
				}
			}
			if c.narrowed && outside > 0 {
				t.Errorf("%s %s: còn %d quyền ngoài danh sách cho phép", what, c.email, outside)
			}
			if !c.narrowed && outside == 0 {
				t.Errorf("%s %s: admin bị thu hẹp quyền %v", what, c.email, got.EffectivePermissions)
			}
		}
	}
	// Máy chủ cũng lọc đúng như thế: admin lệch không bị giới hạn.
	if code, _, body := h.do("GET", "/api/stores", "oddadmin@t", ""); code == http.StatusForbidden {
		t.Errorf("admin có nơi lệch trong DB bị chặn như tài khoản xưởng: %s", body)
	}
}

// truncate: rút gọn body dài trong thông báo lỗi test.
func truncate(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// xlsxCodes: mọi ô chữ trong mọi sheet của file .xlsx (để soát có lộ mã nào không).
func xlsxCodes(t *testing.T, body []byte) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	f, err := excelize.OpenReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("mở xlsx: %v", err)
	}
	defer f.Close()
	for _, sh := range f.GetSheetList() {
		rows, err := f.GetRows(sh)
		if err != nil {
			t.Fatalf("đọc sheet %s: %v", sh, err)
		}
		for _, r := range rows {
			for _, c := range r {
				out[strings.TrimSpace(c)] = true
			}
		}
	}
	return out
}
