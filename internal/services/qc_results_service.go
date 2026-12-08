package services

import (
	"strings"
	"time"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// QC result states, per product and per order.
const (
	QCItemPassed  = "PASSED"  // đã QC đạt
	QCItemRework  = "REWORK"  // đã QC fail, đang làm lại
	QCItemWaiting = "WAITING" // chưa QC (đang sản xuất / chờ tới lượt)

	QCOrderDone    = "DONE"    // mọi sản phẩm đã đạt → sẵn sàng đóng gói
	QCOrderPartial = "PARTIAL" // đạt một phần
	QCOrderNone    = "NONE"    // chưa sản phẩm nào đạt
)

// QCResultItem is one product line with its QC verdict.
type QCResultItem struct {
	ItemID         uint                  `json:"item_id"`
	InternalCode   string                `json:"internal_code"`
	SKUCode        string                `json:"sku_code"`
	ProductName    string                `json:"product_name"`
	Quantity       int                   `json:"quantity"`
	InternalStatus models.InternalStatus `json:"internal_status"` // giai đoạn sản xuất
	QCStatus       string                `json:"qc_status"`       // PASSED | REWORK | WAITING
	ReworkCount    int                   `json:"rework_count"`
	MockupURL      string                `json:"mockup_url"`
	// Lần QC gần nhất (nếu có) — ai kiểm, lúc nào, kết quả gì, lỗi gì.
	LastResult    string     `json:"last_result,omitempty"`
	LastDefect    string     `json:"last_defect,omitempty"`
	LastNote      string     `json:"last_note,omitempty"`
	LastCheckedAt *time.Time `json:"last_checked_at,omitempty"`
	LastCheckedBy string     `json:"last_checked_by,omitempty"`
}

// QCResultOrder is an order with the QC state of every product in it.
type QCResultOrder struct {
	OrderID      uint      `json:"order_id"`
	InternalCode string    `json:"internal_code"`
	StoreOrderID string    `json:"store_order_id"`
	SellerName   string    `json:"seller_name"`
	OrderDate    string    `json:"order_date"`
	DailySeq     int       `json:"daily_seq"`
	CreatedAt    time.Time `json:"created_at"`

	Status string `json:"status"` // DONE | PARTIAL | NONE
	// Shipping side of the same order. The ship queue and the journey screen are
	// both built on this endpoint, so they need to see whether an order has
	// already gone to THE and what its parcel is doing.
	SellerStatus   models.SellerStatus   `json:"seller_status"`
	HandedOver     bool                  `json:"handed_over"`
	TrackingNumber string                `json:"tracking_number,omitempty"`
	TrackingStatus models.TrackingStatus `json:"tracking_status,omitempty"`
	// BasketNumber is the waiting basket (giỏ chờ) the order's finished products
	// sit in, until a picker bundles them and confirms. nil = not in a basket.
	BasketNumber *int `json:"basket_number,omitempty"`
	// THETracking / THELastMile: the label already created on THE for this order
	// (empty = none yet). Creating the label and taking the goods out of the
	// warehouse are two separate steps, so the ship queue shows which orders
	// already have their label and only wait for "Xuất kho".
	THETracking string `json:"the_tracking,omitempty"`
	THELastMile string `json:"the_last_mile,omitempty"`
	// THECancelled is the code of the label THE killed, when the order's latest
	// shipment ended that way: it needs a new label before it may leave.
	THECancelled string `json:"the_cancelled,omitempty"`
	// ExternalLabelURL: label bought outside FFM, imported from Excel (empty = none).
	// The ship queue prints it through GET /orders/:id/label/external.
	ExternalLabelURL string `json:"external_label_url,omitempty"`
	// MissingHS lists the order's SKU codes that have no HS code, neither their
	// own nor their parent's: "Tạo label THE" refuses the order until they are
	// declared (#6312), so the ship queue flags it beforehand. Only filled for
	// orders without a THE label yet.
	MissingHS []string `json:"missing_hs,omitempty"`
	// THEService is the THE service "Tạo label THE" would pick for the order
	// from its kinds of goods (#7783), with the reason; only filled while the
	// THE connection is on and the order has no THE label yet.
	THEService       string `json:"the_service,omitempty"`
	THEServiceReason string `json:"the_service_reason,omitempty"`
	TotalItems       int    `json:"total_items"`
	PassedItems      int    `json:"passed_items"`
	ReworkItems      int    `json:"rework_items"`
	WaitingItems     int    `json:"waiting_items"`

	// "Đơn vị gửi" of the order (internal screens only).
	ChannelView

	Items []QCResultItem `json:"items"`
}

// QCResults lists orders with their products' QC state — the "đơn nào QC xong,
// đơn nào chưa" view. Four statements per page regardless of how many products
// the orders hold: page of order ids, the orders, their live lines, and the
// latest QC verdict per line.
func (s *QCService) QCResults(f repositories.QCResultFilter) ([]QCResultOrder, repositories.QCResultSummary, int64, error) {
	f.Page = f.Page.Normalize()

	summary, err := s.repo.Order.QCResultSummaryFor(f)
	if err != nil {
		return nil, summary, 0, apperr.Internal("could not summarise QC results").Wrap(err)
	}
	ids, total, err := s.repo.Order.QCResultOrderIDs(f)
	if err != nil {
		return nil, summary, 0, apperr.Internal("could not list QC results").Wrap(err)
	}
	if len(ids) == 0 {
		return []QCResultOrder{}, summary, total, nil
	}

	out, err := s.buildResultOrders(ids)
	if err != nil {
		return nil, summary, 0, err
	}
	return out, summary, total, nil
}

// buildResultOrders turns order ids into QCResultOrder rows (in the given order),
// each with its live lines and their QC verdicts. Shared by the results list and
// the per-order QC scan, so both always agree on what "đã QC" means. Fixed number
// of statements regardless of how many lines the orders hold.
func (s *QCService) buildResultOrders(ids []uint) ([]QCResultOrder, error) {
	orders, err := s.repo.Order.FindByIDsWithSeller(ids)
	if err != nil {
		return nil, apperr.Internal("could not load orders").Wrap(err)
	}
	lines, err := s.repo.OrderItem.QCResultLines(ids)
	if err != nil {
		return nil, apperr.Internal("could not load order lines").Wrap(err)
	}
	itemIDs := make([]uint, 0, len(lines))
	for i := range lines {
		itemIDs = append(itemIDs, lines[i].ID)
	}
	checks, err := s.repo.QC.LatestChecks(itemIDs)
	if err != nil {
		return nil, apperr.Internal("could not load QC records").Wrap(err)
	}
	channels, err := s.repo.ShippingChannel.Names()
	if err != nil {
		return nil, apperr.Internal("could not load shipping channels").Wrap(err)
	}

	byOrder := map[uint]*QCResultOrder{}
	out := make([]QCResultOrder, 0, len(ids))
	// Build in the page's order (newest first) so the response needs no re-sorting.
	for _, id := range ids {
		o := orders[id]
		if o == nil {
			continue
		}
		sellerName := o.Seller.Name
		row := QCResultOrder{
			OrderID: o.ID, InternalCode: o.InternalCode, StoreOrderID: o.StoreOrderID,
			SellerName: sellerName, OrderDate: o.OrderDate, DailySeq: o.DailySeq,
			CreatedAt: o.CreatedAt, Items: []QCResultItem{},
			SellerStatus: o.SellerStatus, HandedOver: o.SellerStatus.HandedOver(),
			TrackingNumber: o.TrackingNumber, ExternalLabelURL: o.ExternalLabelURL,
			ChannelView: channelViewOf(channels, o.ShippingChannelID, o.ShippingChannelExplicit),
		}
		// NONE is our "nothing recorded" placeholder, not a shipment state — leave
		// it out so the screen can tell "no parcel yet" from "waiting first scan".
		if o.TrackingStatus != models.TrackingNone {
			row.TrackingStatus = o.TrackingStatus
		}
		out = append(out, row)
		byOrder[o.ID] = &out[len(out)-1]
	}

	// One lookup for the whole page: product names live on the SKU in master data,
	// not on the line (see models.OrderItem.ProductName). These rows come from a
	// raw projection, so there is no SKU preload to read them off.
	// The same lookup carries each SKU's effective HS code (flagMissingHS).
	// Looked up by the code each SKU has NOW (by sku_id): the line keeps the code it
	// was imported with, which stops matching once the SKU is renamed.
	curCodes := currentSKUCodes(s.repo, lines)
	skuNames := map[string]string{}
	var infos map[string]repositories.SKUInfo
	if len(lines) > 0 {
		seen := map[string]bool{}
		codes := make([]string, 0, len(lines))
		for i := range lines {
			if c := curCodes[i]; c != "" && !seen[c] {
				seen[c] = true
				codes = append(codes, c)
			}
		}
		var infoErr error
		infos, infoErr = s.repo.SKU.InfoByCodes(codes)
		if infoErr != nil {
			return nil, apperr.Internal("could not load SKU names").Wrap(infoErr)
		}
		for code, info := range infos {
			skuNames[code] = info.ProductName
		}
	}

	for i := range lines {
		line := &lines[i]
		parent := byOrder[line.OrderID]
		if parent == nil {
			continue
		}
		item := QCResultItem{
			ItemID: line.ID, InternalCode: line.InternalCode, SKUCode: line.SKUCode,
			ProductName: skuNames[curCodes[i]], Quantity: line.Quantity,
			InternalStatus: line.InternalStatus, ReworkCount: line.ReworkCount,
			MockupURL: line.MockupURL,
		}
		if c, ok := checks[line.ID]; ok {
			item.LastResult, item.LastDefect, item.LastNote = c.Result, c.DefectCode, c.Note
			item.LastCheckedAt, item.LastCheckedBy = c.CheckedAt, c.CheckedBy
		}
		// PASSED is the production status, not the last verdict: a product that
		// failed and was re-made and passed is passed. REWORK is "failed and not yet
		// back through", which is exactly rework_count > 0 without a pass.
		switch {
		case line.InternalStatus == models.StatusQCPassed:
			item.QCStatus = QCItemPassed
			parent.PassedItems++
		case line.ReworkCount > 0:
			item.QCStatus = QCItemRework
			parent.ReworkItems++
			parent.WaitingItems++
		default:
			item.QCStatus = QCItemWaiting
			parent.WaitingItems++
		}
		parent.TotalItems++
		parent.Items = append(parent.Items, item)
	}

	baskets, err := s.repo.Basket.LiveByOrderIDs(ids)
	if err != nil {
		return nil, apperr.Internal("could not load waiting baskets").Wrap(err)
	}
	// Display-only enrichment: a failure here must not hide the QC results.
	shipments, _ := s.repo.Carrier.LatestShipmentsByOrder(ids)
	for i := range out {
		o := &out[i]
		if sh, ok := shipments[o.OrderID]; ok && sh.Status == models.ShipmentLabeled {
			o.THETracking, o.THELastMile = sh.TrackingCode, sh.LastMileTracking
		} else if ok && cancelledByTHE(&sh) {
			o.THECancelled = nonEmpty(sh.TrackingCode, sh.OrderNumber)
		}
		if b, ok := baskets[o.OrderID]; ok {
			n := b.Number
			o.BasketNumber = &n
		}
		switch {
		case o.TotalItems > 0 && o.PassedItems == o.TotalItems:
			o.Status = QCOrderDone
		case o.PassedItems > 0:
			o.Status = QCOrderPartial
		default:
			o.Status = QCOrderNone
		}
	}
	curLines := make([]models.OrderItem, len(lines))
	copy(curLines, lines)
	for i := range curLines {
		curLines[i].SKUCode = curCodes[i]
	}
	flagMissingHS(out, curLines, infos)
	flagTHEService(s.repo, out, curLines)
	return out, nil
}

// flagTHEService fills THEService on the orders still waiting for their THE
// label, the way BuildParcel will pick it. Display only: any failure leaves it
// empty rather than hiding the QC results.
func flagTHEService(repo *repositories.Repositories, out []QCResultOrder, lines []models.OrderItem) {
	cfg, err := repo.Carrier.Config(models.CarrierProviderTHE)
	if err != nil || cfg == nil || !cfg.Enabled {
		return
	}
	rules, _ := cfg.Rules()
	byOrder := map[uint]*QCResultOrder{}
	for i := range out {
		if out[i].THETracking == "" {
			byOrder[out[i].OrderID] = &out[i]
		}
	}
	var codes []string
	for i := range lines {
		if byOrder[lines[i].OrderID] != nil {
			codes = append(codes, lines[i].SKUCode)
		}
	}
	if len(codes) == 0 {
		return
	}
	goods := map[string]skuGoods{}
	if rules.Auto {
		if goods, err = goodsOfSKUs(repo, rules, codes); err != nil {
			return
		}
	}
	perOrder := map[uint][]models.THEGoodsLine{}
	var ids []uint
	for i := range lines {
		id := lines[i].OrderID
		if byOrder[id] == nil {
			continue
		}
		code := models.NormalizeCode(lines[i].SKUCode)
		g, ok := goods[code]
		if !ok {
			g = skuGoods{Group: -1}
		}
		if _, seen := perOrder[id]; !seen {
			ids = append(ids, id)
		}
		perOrder[id] = append(perOrder[id], models.THEGoodsLine{SKUCode: code, Group: g.Group, Materials: g.Materials})
	}
	for _, id := range ids {
		pick, problem := rules.Pick(cfg.ServiceCode, perOrder[id])
		o := byOrder[id]
		if problem != "" {
			o.THEServiceReason = problem
			continue
		}
		o.THEService, o.THEServiceReason = pick.ServiceCode, pick.Reason
	}
}

// flagMissingHS fills MissingHS, in line order and once per SKU, on the orders
// that still need their THE label, from the SKU lookup the page already made
// (no extra statement). SKUs unknown to Master Data are left out: the send
// refuses them for that reason, not for the HS code.
func flagMissingHS(out []QCResultOrder, lines []models.OrderItem, infos map[string]repositories.SKUInfo) {
	byOrder := map[uint]*QCResultOrder{}
	for i := range out {
		if out[i].THETracking == "" {
			byOrder[out[i].OrderID] = &out[i]
		}
	}
	seen := map[uint]map[string]bool{}
	for i := range lines {
		o := byOrder[lines[i].OrderID]
		code := lines[i].SKUCode
		info, known := infos[code]
		if o == nil || !known || info.HSCode != "" {
			continue
		}
		if seen[o.OrderID] == nil {
			seen[o.OrderID] = map[string]bool{}
		}
		if !seen[o.OrderID][code] {
			seen[o.OrderID][code] = true
			o.MissingHS = append(o.MissingHS, code)
		}
	}
}

// OrderScanRef identifies an order by the code on its paper / QR (internal code,
// or the seller's store order id) or by id.
type OrderScanRef struct {
	Code    string `json:"code"`
	OrderID *uint  `json:"order_id"`
}

// QCOrderScan is what the QC station shows when the operator scans a whole ORDER
// instead of one product tem: the order, how many products it holds and where each
// one stands, so the operator sees the whole order first and opens the products one
// by one to judge them.
type QCOrderScan struct {
	QCResultOrder
	OrderNote string `json:"order_note"`
}

// ScanOrder resolves an order code to the order with the QC state of every live
// product in it. Read-only: the verdict itself still goes through Pass / Fail on
// one product at a time.
func (s *QCService) ScanOrder(actor Actor, ref OrderScanRef) (*QCOrderScan, error) {
	id, err := s.resolveOrderID(ref)
	if err != nil {
		return nil, err
	}
	if err := SiteCanSeeOrder(s.repo, actor, id); err != nil {
		return nil, err
	}
	orders, err := s.repo.Order.FindByIDsWithSeller([]uint{id})
	if err != nil {
		return nil, apperr.Internal("Không tra cứu được dữ liệu").Wrap(err)
	}
	o := orders[id]
	if o == nil {
		return nil, apperr.NotFound("Không tìm thấy đơn nào khớp mã vừa quét")
	}
	// Only approved work reaches production, and a cancelled order is never
	// produced — same cut as the QC-results list (qcResultBase).
	if itemCancelled(o.CancellationStatus) {
		return nil, apperr.Conflict("Đơn đã huỷ, không thể QC")
	}
	if o.ReviewStatus != models.ReviewApproved {
		return nil, apperr.Conflict("Đơn chưa được duyệt nên chưa vào sản xuất — chưa có gì để QC")
	}
	rows, err := s.buildResultOrders([]uint{id})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, apperr.NotFound("Không tìm thấy đơn nào khớp mã vừa quét")
	}
	s.audit.Log(actor, "QC_SCAN_ORDER", "order", &o.ID, "Scanned order "+o.InternalCode+" for QC", nil)
	return &QCOrderScan{QCResultOrder: rows[0], OrderNote: strings.TrimSpace(o.Note)}, nil
}

func (s *QCService) resolveOrderID(ref OrderScanRef) (uint, error) {
	if ref.OrderID != nil {
		return *ref.OrderID, nil
	}
	code := strings.TrimSpace(ref.Code)
	if code == "" {
		return 0, apperr.BadRequest("Hãy quét hoặc nhập mã đơn")
	}
	id, found, err := s.repo.Order.IDByInternalCode(code)
	if err != nil {
		return 0, apperr.Internal("Không tra cứu được dữ liệu").Wrap(err)
	}
	if found {
		return id, nil
	}
	// Staff also read the seller's order number off the paperwork. Accept it only
	// when it points at exactly one order — two orders sharing a store id must not
	// be guessed between.
	refs, err := s.repo.Order.RefsByStoreOrderIDs([]string{code})
	if err != nil {
		return 0, apperr.Internal("Không tra cứu được dữ liệu").Wrap(err)
	}
	switch len(refs) {
	case 0:
		return 0, apperr.NotFound("Không tìm thấy đơn nào khớp mã vừa quét")
	case 1:
		return refs[0].ID, nil
	default:
		return 0, apperr.Conflict("Mã này khớp nhiều đơn — quét mã đơn nội bộ trên tem để chọn đúng đơn")
	}
}
