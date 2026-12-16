package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// ShipToCarrier is the single step that ends the factory's half of an order and
// starts the shipping half.
//
// The older path (scan every item into a package, then create a handoff from
// that package) is still in the code for the stations that use it, but the
// operational reality is simpler: QC is the last thing the factory does, and
// after that an operator picks the finished orders and sends them to THE in one
// go. This file is that action — no packing scan required, many orders at once.
//
// It deliberately reuses the SAME end state as CreateHandoff (a Handoff row plus
// seller_status = HANDED_OFF) so everything downstream — the tracking gate, the
// seller view, the journey screen — keeps working through one concept instead of
// two parallel ones.

// ShipToCarrierResult reports per-order outcomes. A bulk action must never fail
// wholesale because one order in the selection was not ready: the operator ticked
// twenty boxes and deserves to know which nineteen went and why the last did not.
type ShipToCarrierResult struct {
	Shipped []ShippedOrder     `json:"shipped"`
	Skipped []SkippedShipOrder `json:"skipped"`
}

type ShippedOrder struct {
	OrderID      uint   `json:"order_id"`
	InternalCode string `json:"internal_code"`
	HandoffCode  string `json:"handoff_code"`
	// THE is the shipment created on THE for this order (nil when the
	// integration is off or the send was a manual handoff).
	THE *ShipmentOutcome `json:"the,omitempty"`
}

type SkippedShipOrder struct {
	OrderID      uint   `json:"order_id"`
	InternalCode string `json:"internal_code"`
	Reason       string `json:"reason"`
	// Code tells the screen which next step fits (ShipErr*): e.g. ADDRESS →
	// offer "send without the address check".
	Code string `json:"code,omitempty"`
}

// MaxShipBatch caps one bulk send. Large enough for a full day's output, small
// enough that the transaction and the audit trail stay comprehensible.
const MaxShipBatch = 200

// MaxTHEShipBatch caps one send that creates THE shipments: each order costs
// two or three THE calls (up to ~80 s for a slow delivery), so the screen sends
// small chunks and shows progress instead of one request that runs for minutes.
const MaxTHEShipBatch = 10

// ShipSendOptions: ShipOptions (THE choices) plus ManualHandoff — record the
// handoff WITHOUT creating a THE shipment, for orders THE cannot take through
// the API (a country/service it refuses) while the integration is on.
type ShipSendOptions struct {
	ShipOptions
	ManualHandoff bool `json:"manual_handoff"`
	// ExportOnly is the "quét xuất kho" (XK) scan: the order has left the
	// warehouse, nothing more. It records that fact — no THE call (so no weight /
	// box / HS condition: those belong to the label station). Since 07/11/2026 it
	// DOES wait for QC: an order with products not QC-passed (or in a basket) is
	// refused with 409 unless an OWNER / ADMIN forces it (ForceUnQC + reason).
	// Only scan-by-scan (ShipScannedOrderWith) and the bulk export honour it.
	ExportOnly bool `json:"export_only"`
	// ForceUnQC lets an OWNER / ADMIN export an order that still has products not
	// QC-passed (the truck is waiting). Needs ForceReason; the role is checked in
	// the service, never trusted from the web.
	ForceUnQC   bool   `json:"force_unqc"`
	ForceReason string `json:"force_reason"`
}

// ShipOrdersToCarrier hands finished orders to the carrier.
//
// An order qualifies when it is approved, not cancelled, has at least one live
// item, and every live item has passed QC. Anything else is skipped with a
// reason rather than silently dropped.
func (s *PackingService) ShipOrdersToCarrier(actor Actor, orderIDs []uint) (*ShipToCarrierResult, error) {
	return s.ShipOrdersToCarrierWith(context.Background(), actor, orderIDs, ShipSendOptions{})
}

// ShipOrdersToCarrierWith is ShipOrdersToCarrier with the operator's choices.
// When the THE integration is on, each order first gets a paid THE shipment
// (CarrierService.ShipOrderOnTHE) and only then the handoff is recorded — an
// order THE refused stays in the queue with the reason.
func (s *PackingService) ShipOrdersToCarrierWith(ctx context.Context, actor Actor, orderIDs []uint, opts ShipSendOptions) (*ShipToCarrierResult, error) {
	if !canShipToCarrier(actor) {
		return nil, apperr.Forbidden("Bạn không có quyền gửi hàng cho THE")
	}
	orderIDs = dedupeIDs(orderIDs)
	if len(orderIDs) == 0 {
		return nil, apperr.BadRequest("Chưa chọn đơn nào để gửi")
	}
	if len(orderIDs) > MaxShipBatch {
		return nil, apperr.BadRequest(fmt.Sprintf("Chọn tối đa %d đơn mỗi lần", MaxShipBatch))
	}
	// Tài khoản bị giới hạn nơi sản xuất: MỌI đơn phải thuộc nơi mình và không còn
	// phần ở xưởng khác, kiểm hết trước khi gửi đơn nào. Sau giới hạn số đơn, để
	// một request nhiều ID không kéo theo chừng ấy câu kiểm.
	for _, id := range orderIDs {
		if err := SiteCanShipOrder(s.repo, actor, id); err != nil {
			return nil, err
		}
	}
	cfg, cli, err := s.theFor(opts)
	if err != nil {
		return nil, err
	}
	if cli != nil && len(orderIDs) > MaxTHEShipBatch {
		return nil, apperr.BadRequest(fmt.Sprintf("Khi tạo đơn THE, gửi tối đa %d đơn mỗi lượt", MaxTHEShipBatch))
	}

	out := &ShipToCarrierResult{Shipped: []ShippedOrder{}, Skipped: []SkippedShipOrder{}}
	// Orders that actually shipped, kept for the post-commit provider push.
	var pushed []*models.Order

	for _, id := range orderIDs {
		order, err := s.repo.Order.FindByID(id)
		if err != nil {
			out.Skipped = append(out.Skipped, SkippedShipOrder{OrderID: id, Reason: "Không tìm thấy đơn"})
			continue
		}
		// "Xuất kho" (XK): the goods leave the warehouse. Nothing is created on THE.
		if opts.ExportOnly {
			sc, err := s.exportScanned(ctx, actor, order, opts)
			if err != nil {
				out.Skipped = append(out.Skipped, SkippedShipOrder{OrderID: id, InternalCode: order.InternalCode, Reason: skippedFor(order, err).Reason})
				continue
			}
			out.Shipped = append(out.Shipped, ShippedOrder{OrderID: id, InternalCode: order.InternalCode, HandoffCode: sc.HandoffCode})
			continue
		}
		// With THE on, "Gửi cho THE" only CREATES THE LABEL (an order may already be
		// out of the warehouse and still need one); with THE off it is the plain handoff.
		reason := shipBlockReasonFor(order, cli != nil)
		if reason == "" && cli == nil {
			reason = basketBlockReason(s.repo, order.ID)
		}
		if reason != "" {
			out.Skipped = append(out.Skipped, SkippedShipOrder{
				OrderID: id, InternalCode: order.InternalCode, Reason: reason,
			})
			continue
		}

		var outcome *ShipmentOutcome
		if cli != nil {
			outcome, err = s.the.ShipOrderOnTHE(ctx, actor, cfg, cli, order, opts.ShipOptions)
			if err != nil {
				out.Skipped = append(out.Skipped, skippedFor(order, err))
				continue
			}
			// Label only: the order stays in "Chờ gửi hàng" until it is scanned out.
			s.the.FollowUp(ctx, cli, order.ID, outcome)
			out.Shipped = append(out.Shipped, ShippedOrder{OrderID: id, InternalCode: order.InternalCode, THE: outcome})
			continue
		}
		handoff, err := s.shipOne(actor, order)
		if err != nil {
			reason := err.Error()
			if outcome != nil {
				// Paid on THE, handoff not written: resending reuses the paid
				// shipment and only writes the handoff.
				reason = "Đã tạo đơn THE " + outcome.TrackingCode + " nhưng chưa ghi được bàn giao — bấm gửi lại (không tạo đơn THE mới)"
			}
			out.Skipped = append(out.Skipped, SkippedShipOrder{
				OrderID: id, InternalCode: order.InternalCode, Reason: reason,
			})
			continue
		}
		if outcome != nil {
			s.the.FollowUp(ctx, cli, order.ID, outcome)
		}
		if opts.ManualHandoff && s.the.Enabled() {
			s.audit.Log(actor, "ORDER_SHIP_MANUAL", "order", &order.ID,
				"Đơn "+order.InternalCode+" ghi nhận bàn giao THE thủ công, không tạo đơn THE qua API", nil)
		}
		out.Shipped = append(out.Shipped, ShippedOrder{
			OrderID: id, InternalCode: order.InternalCode, HandoffCode: handoff.Code, THE: outcome,
		})
		pushed = append(pushed, order)
	}

	// Only now, with the rows committed, tell the tracking provider. Orders that
	// already carry a number (CS attached it early) start being watched at once;
	// the rest wait for the periodic reverse lookup, which only considers
	// handed-over orders.
	for _, o := range pushed {
		s.tracking.RegisterOrderAsync(o)
	}
	return out, nil
}

// ScannedShip is the outcome of one scan at the ship station: which order the
// code named and the handoff it produced. One scan, one order, one answer —
// there is no shipped/skipped split here because a scan that cannot ship is an
// error the operator must see immediately, not a row in a report.
type ScannedShip struct {
	OrderID      uint   `json:"order_id"`
	InternalCode string `json:"internal_code"`
	StoreOrderID string `json:"store_order_id"`
	SellerName   string `json:"seller_name,omitempty"`
	HandoffCode  string `json:"handoff_code"`
	// THE is the shipment the scan created on THE (nil when the integration is
	// off).
	THE *ShipmentOutcome `json:"the,omitempty"`
	// LabelOnly marks a scan that only created / found the THE label: the order
	// has NOT left the warehouse yet (no handoff) — it still needs its "Xuất kho".
	LabelOnly bool `json:"label_only,omitempty"`
	// AlreadyExported: with LabelOnly, the order had already been scanned out
	// ("Xuất kho") before the label was made — the UI must not say "chưa xuất kho".
	AlreadyExported bool `json:"already_exported,omitempty"`
	// Exported marks an XK scan (ExportOnly). UnfinishedItems / TotalItems then say
	// how many live products the system still showed as not QC-passed when the
	// order went out (0 = nothing to warn about).
	Exported        bool `json:"exported,omitempty"`
	UnfinishedItems int  `json:"unfinished_items,omitempty"`
	TotalItems      int  `json:"total_items,omitempty"`
}

// ShipScannedOrder ships exactly one order, identified by whatever the ship
// station's scanner just read, applying the same qualification rules as the
// bulk action. This turns "tick boxes, press send" into "scan the parcel" — the
// scan itself is the confirmation.
func (s *PackingService) ShipScannedOrder(actor Actor, code string) (*ScannedShip, error) {
	return s.ShipScannedOrderWith(context.Background(), actor, code, ShipSendOptions{})
}

// ShipScannedOrderWith is ShipScannedOrder with the operator's choices; with
// the THE integration on, the scan creates the paid THE shipment first.
func (s *PackingService) ShipScannedOrderWith(ctx context.Context, actor Actor, code string, opts ShipSendOptions) (*ScannedShip, error) {
	if !canShipToCarrier(actor) {
		return nil, apperr.Forbidden("Bạn không có quyền gửi hàng cho THE")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, apperr.BadRequest("Hãy quét hoặc nhập mã nội bộ của đơn")
	}

	order, err := s.orderByScanCode(code)
	if err != nil {
		return nil, err
	}
	// Tài khoản bị giới hạn nơi sản xuất: đơn nơi khác = như không có; đơn còn
	// phần ở xưởng khác thì 403 — kiểm TRƯỚC khi xuất kho / gửi THE.
	if err := SiteCanShipOrder(s.repo, actor, order.ID); err != nil {
		return nil, err
	}
	if opts.ExportOnly {
		return s.exportScanned(ctx, actor, order, opts)
	}
	cfg, cli, err := s.theFor(opts)
	if err != nil {
		return nil, err
	}
	reason := shipBlockReasonFor(order, cli != nil)
	if reason == "" && cli == nil {
		reason = basketBlockReason(s.repo, order.ID)
	}
	if reason != "" {
		// 409, not 400: the code was valid and named a real order — it is the
		// order's state that refuses the scan.
		return nil, apperr.Conflict(reason)
	}
	var outcome *ShipmentOutcome
	if cli != nil {
		if outcome, err = s.the.ShipOrderOnTHE(ctx, actor, cfg, cli, order, opts.ShipOptions); err != nil {
			var se *ShipError
			if errors.As(err, &se) {
				return nil, apperr.Conflict(se.Message)
			}
			return nil, err
		}
		// "Gửi cho THE" = create the label, nothing more. The parcel leaves the
		// warehouse with its own scan ("Xuất kho").
		s.the.FollowUp(ctx, cli, order.ID, outcome)
		return &ScannedShip{
			OrderID: order.ID, InternalCode: order.InternalCode, StoreOrderID: order.StoreOrderID,
			SellerName: order.Seller.Name, THE: outcome, LabelOnly: true,
			AlreadyExported: order.SellerStatus.HandedOver(),
		}, nil
	}

	handoff, err := s.shipOne(actor, order)
	if err != nil {
		if outcome != nil {
			return nil, apperr.Internal("Đã tạo đơn THE " + outcome.TrackingCode + " nhưng chưa ghi được bàn giao — quét lại (không tạo đơn THE mới)").Wrap(err)
		}
		return nil, err
	}
	if outcome != nil {
		s.the.FollowUp(ctx, cli, order.ID, outcome)
	}
	s.tracking.RegisterOrderAsync(order)
	return &ScannedShip{
		OrderID:      order.ID,
		InternalCode: order.InternalCode,
		StoreOrderID: order.StoreOrderID,
		SellerName:   order.Seller.Name,
		HandoffCode:  handoff.Code,
		THE:          outcome,
	}, nil
}

// exportNote is the handoff note of an XK scan.
const exportNote = "Quét xuất kho"

// exportBlockReason stops an XK scan for an order that cannot physically be
// leaving (unapproved, cancelled, already recorded as out) or has nothing in it.
// Weight / box data are deliberately not here. QC progress is checked apart, in
// exportQCBlock, because OWNER / ADMIN may override it.
func exportBlockReason(o *models.Order) string {
	if o.ReviewStatus != models.ReviewApproved {
		return "Đơn chưa được duyệt"
	}
	if o.CancellationStatus == models.CancellationApproved || o.CancellationStatus == models.CancellationSeller {
		return "Đơn đã huỷ"
	}
	if o.SellerStatus.HandedOver() {
		return "Đơn đã xuất kho / đã gửi rồi"
	}
	if len(activeOrderItems(o.Items)) == 0 {
		return "Đơn không còn sản phẩm nào"
	}
	return ""
}

// canForceExport: only OWNER and ADMIN may export an order that is not QC-passed.
func canForceExport(a Actor) bool {
	return a.Role == models.RoleOwner || a.Role == models.RoleAdmin
}

// exportQCBlock returns the 409 text when live items are not all QC-passed, plus
// the unfinished / total counts.
func exportQCBlock(o *models.Order) (string, int, int) {
	live := activeOrderItems(o.Items)
	unfinished := 0
	for _, it := range live {
		if it.InternalStatus != models.StatusQCPassed {
			unfinished++
		}
	}
	if unfinished == 0 {
		return "", 0, len(live)
	}
	return fmt.Sprintf("Đơn %s còn %d/%d sản phẩm chưa QC đạt, chưa xuất kho được", o.InternalCode, unfinished, len(live)), unfinished, len(live)
}

// exportScanned records one XK scan: the order left the warehouse. Same end state
// as a send (a Handoff row + seller_status HANDED_OFF) so the journey screen and
// the tracking gate keep working, but without creating anything on THE.
// An order with products not QC-passed (or waiting in a basket) is refused with
// 409; OWNER / ADMIN may force it with a reason, which is audited.
func (s *PackingService) exportScanned(ctx context.Context, actor Actor, order *models.Order, opts ShipSendOptions) (*ScannedShip, error) {
	if order.SellerStatus.HandedOver() {
		return nil, s.alreadyOutError(order)
	}
	if reason := exportBlockReason(order); reason != "" {
		return nil, apperr.Conflict(reason)
	}
	qcReason, unfinished, total := exportQCBlock(order)
	forced := false
	if qcReason == "" {
		if reason := basketBlockReason(s.repo, order.ID); reason != "" {
			qcReason = reason
		}
	}
	if qcReason != "" {
		if !opts.ForceUnQC {
			return nil, apperr.Conflict(qcReason)
		}
		if !canForceExport(actor) {
			return nil, apperr.Forbidden("Chỉ Owner hoặc Admin được xuất kho đơn chưa QC đạt")
		}
		if strings.TrimSpace(opts.ForceReason) == "" {
			return nil, apperr.BadRequest("Hãy nhập lý do xuất kho đơn chưa QC đạt")
		}
		forced = true
	}
	// The box must not leave carrying a label THE has killed.
	if reason := s.the.ExportLabelBlock(ctx, order.ID); reason != "" {
		return nil, apperr.Conflict(reason)
	}
	handoff, err := s.shipOneNote(actor, order, exportNote)
	if err != nil {
		return nil, err
	}
	// The goods are out: a waiting basket (giỏ chờ) of this order has nothing left to wait for.
	_ = s.repo.Basket.ReleaseForOrders([]uint{order.ID}, actor.IDPtr(), "Đơn đã xuất kho", time.Now())
	if forced {
		s.audit.Log(actor, "ORDER_EXPORT_UNFINISHED", "order", &order.ID,
			fmt.Sprintf("%s vượt chặn QC: đơn %s xuất kho khi còn %d/%d sản phẩm chưa QC đạt (hoặc đang ở giỏ chờ). Lý do: %s",
				actor.Email, order.InternalCode, unfinished, total, strings.TrimSpace(opts.ForceReason)), nil)
	}
	s.tracking.RegisterOrderAsync(order)
	return &ScannedShip{
		OrderID: order.ID, InternalCode: order.InternalCode, StoreOrderID: order.StoreOrderID,
		SellerName: order.Seller.Name, HandoffCode: handoff.Code,
		Exported: true, UnfinishedItems: unfinished, TotalItems: total,
	}, nil
}

// theFor resolves the THE integration for one send: (nil, nil, nil) when it is
// off or the operator chose a manual handoff.
func (s *PackingService) theFor(opts ShipSendOptions) (*models.CarrierConfig, theAPI, error) {
	if opts.ManualHandoff || opts.ExportOnly || s.the == nil {
		return nil, nil, nil
	}
	return s.the.activeTHE()
}

// skippedFor turns a THE refusal into a skipped row with its next-step code.
func skippedFor(o *models.Order, err error) SkippedShipOrder {
	row := SkippedShipOrder{OrderID: o.ID, InternalCode: o.InternalCode, Reason: err.Error()}
	var se *ShipError
	if errors.As(err, &se) {
		row.Reason, row.Code = se.Message, se.Code
	} else if ae, ok := apperr.As(err); ok {
		row.Reason = ae.Message
	}
	return row
}

// orderByScanCode resolves what the scanner read into an order. The QR on the
// order sheet carries the order's internal code ("100048"); the tem on each
// product carries the item code ("100048_1/3"). Both name exactly one order, so
// both are accepted — the operator scans whichever label is on top.
func (s *PackingService) orderByScanCode(code string) (*models.Order, error) {
	id, found, err := s.repo.Order.IDByInternalCode(code)
	if err != nil {
		return nil, err
	}
	if !found {
		if id, found, err = s.repo.OrderItem.OrderIDByCode(code); err != nil {
			return nil, err
		}
	}
	if !found {
		return nil, apperr.NotFound("Không tìm thấy đơn nào khớp mã vừa quét")
	}
	return s.repo.Order.FindByID(id)
}

// shipBlockReason explains, in the operator's language, why an order cannot go
// to the carrier yet. Empty string means it can.
func shipBlockReason(o *models.Order) string { return shipBlockReasonFor(o, false) }

const externalLabelBlockReason = "Đơn đã có label mua ngoài (nhập từ Excel) — in bằng Quét in label; muốn dùng label THE thì gỡ link label ngoài ở chi tiết đơn trước"

// shipBlockReasonFor is shipBlockReason; forLabel = the send only creates the THE
// label, so an order that already left the warehouse (XK) is still fine.
func shipBlockReasonFor(o *models.Order, forLabel bool) string {
	if o.ReviewStatus != models.ReviewApproved {
		return "Đơn chưa được duyệt"
	}
	if o.CancellationStatus == models.CancellationApproved || o.CancellationStatus == models.CancellationSeller {
		return "Đơn đã huỷ"
	}
	if o.SellerStatus.HandedOver() && !forLabel {
		return "Đơn đã gửi cho THE rồi"
	}
	// Label bought outside already covers the parcel: a THE label would be a
	// second paid label for one box. Export (XK) is not a label, so it stays open.
	if forLabel && strings.TrimSpace(o.ExternalLabelURL) != "" {
		return externalLabelBlockReason
	}
	live := activeOrderItems(o.Items)
	if len(live) == 0 {
		return "Đơn không còn sản phẩm nào"
	}
	waiting := 0
	for _, it := range live {
		if it.InternalStatus != models.StatusQCPassed {
			waiting++
		}
	}
	if waiting > 0 {
		return fmt.Sprintf("Còn %d/%d sản phẩm chưa QC đạt", waiting, len(live))
	}
	return ""
}

// shipOne records the handoff for a single order inside one transaction.
func (s *PackingService) shipOne(actor Actor, order *models.Order) (*models.Handoff, error) {
	return s.shipOneNote(actor, order, "Gửi hàng cho THE sau QC")
}

// shipOneNote is shipOne with the handoff's note (the XK scan writes its own).
func (s *PackingService) shipOneNote(actor Actor, order *models.Order, note string) (*models.Handoff, error) {
	var handoff *models.Handoff
	now := time.Now()
	// Kept so a rolled-back transaction does not leave the in-memory order looking
	// handed over — the caller uses that struct to decide whether to push to the
	// tracking provider.
	previousStatus := order.SellerStatus

	err := s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)

		// Claim the order first, with the "not yet out" state IN the WHERE. Two
		// scans of one parcel that land together (scanner double-fire, two
		// stations) both passed the in-memory check above; Postgres makes the
		// second UPDATE wait on the row lock, re-check the WHERE after the first
		// commits and touch 0 rows — so only one handoff is ever written
		// (order 107816 got two, 33 ms apart, on 22/11/2026).
		claim := tx.Model(&models.Order{}).
			Where("id = ? AND seller_status NOT IN ?", order.ID, models.HandedOverStatuses).
			Updates(map[string]interface{}{
				"seller_status":  models.SellerStatusHandedOff,
				"handed_over_at": gorm.Expr("COALESCE(handed_over_at, ?)", now),
			})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected == 0 {
			return errOrderAlreadyOut
		}

		handoff = &models.Handoff{
			OrderID: &order.ID, Carrier: s.carrier.Name(),
			Status: models.HandoffHandedOff, HandedOffByID: actor.IDPtr(), HandedOffAt: now,
			Note: note,
		}
		if err := txRepo.Handoff.Create(handoff); err != nil {
			return err
		}
		// The code embeds the id, so it can only be written after the insert.
		handoff.Code = fmt.Sprintf("THE-HO-%06d", handoff.ID)
		if err := txRepo.Handoff.Update(handoff); err != nil {
			return err
		}

		old := string(order.SellerStatus)
		order.SellerStatus = models.SellerStatusHandedOff
		if order.HandedOverAt == nil {
			order.HandedOverAt = &now
		}
		if err := txRepo.Order.Update(order); err != nil {
			return err
		}
		_ = recordStatus(txRepo, models.EntityOrder, order.ID, old,
			string(models.SellerStatusHandedOff), actor, "shipped to "+s.carrier.Name())
		return nil
	})
	if err != nil {
		order.SellerStatus = previousStatus
		if errors.Is(err, errOrderAlreadyOut) {
			return nil, s.alreadyOutError(order)
		}
		return nil, fmt.Errorf("không ghi được bàn giao: %w", err)
	}

	action, msg := "ORDER_SHIP_TO_CARRIER", fmt.Sprintf("Đơn %s gửi cho %s (handoff %s)", order.InternalCode, s.carrier.Name(), handoff.Code)
	if note == exportNote {
		action, msg = "ORDER_EXPORT", fmt.Sprintf("Đơn %s xuất kho (handoff %s)", order.InternalCode, handoff.Code)
	}
	s.audit.Log(actor, action, "order", &order.ID, msg, nil)
	return handoff, nil
}

// canShipToCarrier: sending finished goods out is the "Chờ gửi hàng" screen's
// action — by role default OWNER, ADMIN, OPS, PACKING and SHIPPING, not QC or
// the print floor.
func canShipToCarrier(a Actor) bool {
	return a.Can(models.Manage(models.FeatShipQueue))
}

// (dedupeIDs lives in catalog_service.go — same job, same package.)

// ErrCodeOrderAlreadyOut is the error.code of a scan refused because the order
// already left the warehouse ("Đơn đã xuất kho / đã gửi rồi"). The scan screen
// keys its red banner + error beep off it (anh Kiên 16/12/2026: "đơn đã đi rồi
// vẫn quét được, trùng nhiều quá").
const ErrCodeOrderAlreadyOut = "don_da_xuat"

// errOrderAlreadyOut: the conditional claim in shipOneNote touched no row — a
// concurrent scan got there first.
var errOrderAlreadyOut = errors.New("order already handed over")

// AlreadyOutDetails is error.details of a don_da_xuat refusal: when, by whom and
// how the order went out the first time, so the station can tell a double scan
// from a wrong parcel.
type AlreadyOutDetails struct {
	OrderID      uint       `json:"order_id"`
	InternalCode string     `json:"internal_code"`
	SellerStatus string     `json:"seller_status"`
	HandoffCode  string     `json:"handoff_code,omitempty"`
	Note         string     `json:"note,omitempty"`
	At           *time.Time `json:"at,omitempty"`
	ByName       string     `json:"by_name,omitempty"`
	ByEmail      string     `json:"by_email,omitempty"`
}

// alreadyOutError builds the 409 don_da_xuat answer from the order's latest
// handoff (falls back to handed_over_at when there is none, e.g. a status the
// tracking sync moved).
func (s *PackingService) alreadyOutError(order *models.Order) error {
	d := AlreadyOutDetails{OrderID: order.ID, InternalCode: order.InternalCode, SellerStatus: string(models.SellerStatusHandedOff)}
	var cur models.Order
	if err := s.repo.DB.Select("id", "seller_status", "handed_over_at").First(&cur, order.ID).Error; err == nil {
		if cur.SellerStatus != "" {
			d.SellerStatus = string(cur.SellerStatus)
		}
		d.At = cur.HandedOverAt
	}
	var h models.Handoff
	if err := s.repo.DB.Where("order_id = ?", order.ID).Order("handed_off_at DESC, id DESC").First(&h).Error; err == nil {
		at := h.HandedOffAt
		d.At, d.HandoffCode, d.Note = &at, h.Code, h.Note
		if h.HandedOffByID != nil {
			var u models.User
			if err := s.repo.DB.Select("id", "email", "full_name").First(&u, *h.HandedOffByID).Error; err == nil {
				d.ByName, d.ByEmail = u.FullName, u.Email
			}
		}
	}
	msg := "Đơn " + order.InternalCode + " đã xuất kho / đã gửi rồi"
	if d.At != nil {
		msg += " lúc " + d.At.In(vnZone()).Format("15:04 02/01")
	}
	if d.ByName != "" {
		msg += " bởi " + d.ByName
	} else if d.ByEmail != "" {
		msg += " bởi " + d.ByEmail
	}
	return apperr.New(http.StatusConflict, ErrCodeOrderAlreadyOut, msg).WithDetails(d)
}

func vnZone() *time.Location {
	if loc, err := time.LoadLocation("Asia/Ho_Chi_Minh"); err == nil {
		return loc
	}
	return time.FixedZone("ICT", 7*3600)
}
