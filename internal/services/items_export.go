package services

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// Items export ("Xuất Excel" on the Đơn hàng / Sản phẩm screen).
//
// Replaces the browser-side CSV, which Excel on a machine whose list separator is
// not a comma (Vietnamese regional settings) opened as ONE column. This is a real
// .xlsx: one row per item for EVERY item matching the screen's filters (not just
// the visible page), dates as real Excel date-times in Vietnam time, and the code
// columns formatted as Text so a long number is never turned into 9.4E+21.

// MaxItemsExportRows caps one export (the workbook is built in memory).
const MaxItemsExportRows = 10000

const (
	itemsColCode       = "Mã sản phẩm"
	itemsColStoreOrder = "Mã đơn shop"
	itemsColSeller     = "Seller"
	itemsColSKU        = "SKU"
	itemsColProduct    = "Sản phẩm"
	itemsColQty        = "Số lượng"
	itemsColMaterial   = "NVL"
	itemsColBatch      = "Batch"
	itemsColCreated    = "Ngày tạo (giờ VN)"
	itemsColStatus     = "Trạng thái"
	itemsColLastStep   = "Khâu cuối"
	itemsColLastStepAt = "Giờ khâu cuối (giờ VN)"
	itemsColFiles      = "File SX"
	itemsColTracking   = "Mã vận đơn"
	itemsColChannel    = "Đơn vị gửi"
	itemsColHandedOver = "Xuất kho (giờ VN)"
	itemsColStoreDup   = "Trùng StoreOrderID"
)

var itemsExportHeaders = []string{
	itemsColCode, itemsColStoreOrder, itemsColSeller, itemsColSKU, itemsColProduct,
	itemsColQty, itemsColMaterial, itemsColBatch, itemsColCreated, itemsColStatus,
	itemsColLastStep, itemsColLastStepAt, itemsColFiles, itemsColTracking, itemsColHandedOver, itemsColStoreDup,
	itemsColChannel,
}

var itemsExportWidths = []float64{18, 20, 20, 18, 34, 10, 14, 24, 18, 22, 12, 20, 10, 30, 18, 12, 14}

// itemsChannelText is the "Đơn vị gửi" cell: the channel's name; "Chưa rõ" for
// an outside label nobody could place; blank only for an order with neither.
func itemsChannelText(names map[uint]models.ShippingChannel, o *models.Order) string {
	if o.ShippingChannelID == nil && strings.TrimSpace(o.ExternalLabelURL) == "" {
		return ""
	}
	return channelLabel(names, o.ShippingChannelID)
}

var itemsInternalStatusLabel = map[models.InternalStatus]string{
	models.StatusPending:  "Chờ xử lý",
	models.StatusPrinted:  "Đã in",
	models.StatusCut:      "Đã cắt",
	models.StatusQCPassed: "Đã QC",
}

// itemsStatusLabel is the screen's "Trạng thái" chip — the Go twin of
// orderStatusBadge + the "Đã có file SX" replacement in the web's orders page.
func itemsStatusLabel(it *models.OrderItem) string {
	o := it.Order
	if o == nil {
		return labelOr(itemsInternalStatusLabel, it.InternalStatus)
	}
	if o.CancellationStatus == models.CancellationSeller || o.ReviewStatus == models.ReviewCancelled {
		return journeyReviewStatusLabel[models.ReviewCancelled]
	}
	if o.ReviewStatus != "" && o.ReviewStatus != models.ReviewApproved {
		return labelOr(journeyReviewStatusLabel, o.ReviewStatus)
	}
	if o.SellerStatus.HandedOver() {
		if o.TrackingStatus != "" && o.TrackingStatus != models.TrackingNone {
			return labelOr(journeyTrackingStatusLabel, o.TrackingStatus)
		}
		return labelOr(journeySellerStatusLabel, o.SellerStatus)
	}
	if it.InternalStatus != "" && o.SellerStatus == models.SellerStatusProduction {
		if it.InternalStatus == models.StatusPending && it.ProductionFilesReady {
			return "Đã có file SX"
		}
		return labelOr(itemsInternalStatusLabel, it.InternalStatus)
	}
	if o.SellerStatus == "" {
		return journeySellerStatusLabel[models.SellerStatusProduction]
	}
	return labelOr(journeySellerStatusLabel, o.SellerStatus)
}

// itemsFilesLabel: Có = every production part sits in a batch with print + cut
// links; Không only for a still-pending line (older lines that passed the shop
// without batch links stay blank rather than claim something false).
func itemsFilesLabel(it *models.OrderItem) string {
	if it.ProductionFilesReady {
		return "Có"
	}
	if it.InternalStatus == models.StatusPending {
		return "Không"
	}
	return ""
}

// itemsMaterialText mirrors the web's itemMaterial: distinct material codes of the
// item's batch parts.
func itemsMaterialText(it *models.OrderItem) string {
	seen := map[string]bool{}
	var out []string
	for _, b := range it.BatchItems {
		if b.Material == nil || b.Material.Code == "" || seen[b.Material.Code] {
			continue
		}
		seen[b.Material.Code] = true
		out = append(out, b.Material.Code)
	}
	return strings.Join(out, " + ")
}

// itemsBatchText mirrors the web's itemBatchesText(it, false): every batch code
// (live parts first), "(đã huỷ)" when every part of that batch was written off.
func itemsBatchText(it *models.OrderItem) string {
	parts := append([]models.BatchItem(nil), it.BatchItems...)
	sort.SliceStable(parts, func(i, j int) bool {
		a, b := parts[i].ScrappedAt != nil, parts[j].ScrappedAt != nil
		if a != b {
			return !a
		}
		return parts[i].ID < parts[j].ID
	})
	type entry struct {
		label    string
		scrapped bool
	}
	var order []string
	byKey := map[string]*entry{}
	for _, p := range parts {
		code := p.BatchCode
		if code == "" && p.Batch != nil {
			code = p.Batch.Code
		}
		label := code
		if label == "" && p.BatchID != 0 {
			label = fmt.Sprintf("id %d", p.BatchID)
		}
		key := fmt.Sprintf("id:%d", p.BatchID)
		if p.BatchID == 0 {
			key = "code:" + code
		}
		if e, ok := byKey[key]; ok {
			e.scrapped = e.scrapped && p.ScrappedAt != nil
			continue
		}
		byKey[key] = &entry{label: label, scrapped: p.ScrappedAt != nil}
		order = append(order, key)
	}
	labels := make([]string, 0, len(order))
	for _, k := range order {
		e := byKey[k]
		if e.scrapped {
			labels = append(labels, e.label+" (đã huỷ)")
		} else {
			labels = append(labels, e.label)
		}
	}
	return strings.Join(labels, ", ")
}

// itemsStepLabel is the wording of the order screen's progress stepper
// (pages/orders/[id].vue timeline), so the file reads like the screen.
var itemsStepLabel = map[string]string{
	StepImport:   "Nhập đơn",
	StepApproved: "Đã duyệt",
	StepBatched:  "Batch",
	StepPrinted:  "Đã in",
	StepCut:      "Đã cắt",
	StepQCPassed: "Đã QC",
	StepHandoff:  "Xuất kho",
}

// itemLastStep answers "which is the furthest stage of the stepper this product
// has finished, and when" — anh Kiên 30/11: "thời gian cuối cùng của khâu cuối
// cùng, vd QC là thời gian nào". Same rules as OrderTimeline, judged on this one
// product instead of the whole order:
//
//   - a stage is finished exactly when the stepper ticks it (Xuất kho: the order
//     is handed over; in / cắt / QC: the product's current status is at or past
//     it; Batch: it has a batch part; Đã duyệt: the order is APPROVED);
//   - its time is the FIRST time it got there (a QC fail sent back does not move
//     it), from the status history; Batch = its first batch part; Xuất kho = the
//     order's first HANDED_OFF, else handed_over_at; Nhập đơn = order created_at.
//
// orderHist / itemHist are the order's and the product's history, oldest first.
// at is nil when the stage is finished but the history that would tell is missing
// (old data) — the stage still shows, the time stays blank rather than guessed.
func itemLastStep(it *models.OrderItem, orderHist, itemHist []models.StatusHistory) (string, *time.Time) {
	o := it.Order
	if o == nil {
		o = &models.Order{}
	}
	firstOrder := func(to string) *time.Time {
		for i := range orderHist {
			if orderHist[i].ToStatus == to {
				return ptrTime(orderHist[i].CreatedAt)
			}
		}
		return nil
	}
	reached := func(st models.InternalStatus) *time.Time {
		if h := firstReached(itemHist, st); h != nil {
			return ptrTime(h.CreatedAt)
		}
		return nil
	}
	rank := it.InternalStatus.Rank()
	switch {
	case o.SellerStatus.HandedOver():
		at := firstOrder(string(models.SellerStatusHandedOff))
		if at == nil {
			at = o.HandedOverAt
		}
		return itemsStepLabel[StepHandoff], at
	case rank >= models.StatusQCPassed.Rank():
		return itemsStepLabel[StepQCPassed], reached(models.StatusQCPassed)
	case rank >= models.StatusCut.Rank():
		return itemsStepLabel[StepCut], reached(models.StatusCut)
	case rank >= models.StatusPrinted.Rank():
		return itemsStepLabel[StepPrinted], reached(models.StatusPrinted)
	case len(it.BatchItems) > 0:
		var first *time.Time
		for i := range it.BatchItems {
			if c := it.BatchItems[i].CreatedAt; !c.IsZero() && (first == nil || c.Before(*first)) {
				first = ptrTime(c)
			}
		}
		return itemsStepLabel[StepBatched], first
	case o.ReviewStatus == models.ReviewApproved:
		return itemsStepLabel[StepApproved], firstOrder(string(models.ReviewApproved))
	default:
		if o.CreatedAt.IsZero() {
			return itemsStepLabel[StepImport], nil
		}
		return itemsStepLabel[StepImport], ptrTime(o.CreatedAt)
	}
}

// itemsHistories loads, in two indexed reads, the status history of every
// exported product and of their orders (oldest first, grouped by entity).
func itemsHistories(repo *repositories.Repositories, items []models.OrderItem) (orders, products map[uint][]models.StatusHistory, err error) {
	seen := map[uint]bool{}
	var orderIDs, itemIDs []uint
	for i := range items {
		itemIDs = append(itemIDs, items[i].ID)
		if id := items[i].OrderID; id != 0 && !seen[id] {
			seen[id] = true
			orderIDs = append(orderIDs, id)
		}
	}
	oh, err := repo.Status.ListByEntities(models.EntityOrder, orderIDs)
	if err != nil {
		return nil, nil, err
	}
	ih, err := repo.Status.ListByEntities(models.EntityOrderItem, itemIDs)
	if err != nil {
		return nil, nil, err
	}
	return historyByEntity(oh), historyByEntity(ih), nil
}

// ItemsExportXLSX renders every item matching f (the orders screen's filters) into
// a spreadsheet. f.Page is ignored; sort follows the screen.
func (s *OrderService) ItemsExportXLSX(f repositories.ItemFilter) ([]byte, string, error) {
	f.Page = repositories.Page{}
	f.WithSeller = true
	rows, total, err := s.repo.OrderItem.ListForExport(f, MaxItemsExportRows)
	if err != nil {
		return nil, "", apperr.Internal("could not load items for export").Wrap(err)
	}
	if total > MaxItemsExportRows {
		return nil, "", apperr.BadRequest(fmt.Sprintf(
			"Bộ lọc đang khớp %d sản phẩm — mỗi lần xuất tối đa %d. Thu hẹp bộ lọc (seller, ngày…) rồi xuất lại.",
			total, MaxItemsExportRows))
	}
	if len(rows) == 0 {
		return nil, "", apperr.BadRequest("Không có sản phẩm nào khớp bộ lọc để xuất")
	}
	FillItemProductNames(rows)
	orders := make([]*models.Order, 0, len(rows))
	for i := range rows {
		if rows[i].Order != nil {
			orders = append(orders, rows[i].Order)
		}
	}
	if err := annotateStoreOrderDup(s.repo, orders); err != nil {
		return nil, "", apperr.Internal("could not load items for export").Wrap(err)
	}
	if err := annotateProductionFilesReady(s.repo, rows); err != nil {
		return nil, "", apperr.Internal("could not load items for export").Wrap(err)
	}
	orderHist, itemHist, err := itemsHistories(s.repo, rows)
	if err != nil {
		return nil, "", apperr.Internal("could not load items for export").Wrap(err)
	}
	channels, err := s.repo.ShippingChannel.Names()
	if err != nil {
		return nil, "", apperr.Internal("could not load items for export").Wrap(err)
	}
	data, err := buildItemsExportXLSX(rows, orderHist, itemHist, channels)
	if err != nil {
		return nil, "", err
	}
	return data, "san-pham-" + time.Now().In(AppLocation()).Format("2006-01-02-1504") + ".xlsx", nil
}

func buildItemsExportXLSX(items []models.OrderItem, orderHist, itemHist map[uint][]models.StatusHistory, channels map[uint]models.ShippingChannel) ([]byte, error) {
	const sheet = "Đơn hàng - Sản phẩm"
	fail := func(err error) ([]byte, error) {
		return nil, apperr.Internal("could not build items export").Wrap(err)
	}
	f := excelize.NewFile()
	defer func() { _ = f.Close() }()
	if err := f.SetSheetName("Sheet1", sheet); err != nil {
		return fail(err)
	}
	colName := func(header string) string {
		for i, h := range itemsExportHeaders {
			if h == header {
				name, _ := excelize.ColumnNumberToName(i + 1)
				return name
			}
		}
		panic("items export: unknown column " + header)
	}
	lastCol, _ := excelize.ColumnNumberToName(len(itemsExportHeaders))
	lastRow := len(items) + 1

	// Code columns are Text — set as the column default before values are written.
	textStyle, err := f.NewStyle(&excelize.Style{NumFmt: 49})
	if err != nil {
		return fail(err)
	}
	for _, h := range []string{itemsColCode, itemsColStoreOrder, itemsColSKU, itemsColBatch, itemsColTracking} {
		if err := f.SetColStyle(sheet, colName(h), textStyle); err != nil {
			return fail(err)
		}
	}
	for i, w := range itemsExportWidths {
		name, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetColWidth(sheet, name, name, w)
	}

	header := make([]interface{}, len(itemsExportHeaders))
	for i, h := range itemsExportHeaders {
		header[i] = h
	}
	if err := f.SetSheetRow(sheet, "A1", &header); err != nil {
		return fail(err)
	}
	dateCell := func(t *time.Time) interface{} {
		if t == nil || t.IsZero() {
			return nil
		}
		return excelWallClock(*t)
	}
	for i := range items {
		it := &items[i]
		o := it.Order
		if o == nil {
			o = &models.Order{}
		}
		seller := o.Seller.Name
		if seller == "" {
			seller = o.Seller.Code
		}
		storeOrder := o.StoreOrderID
		dup := ""
		if o.StoreOrderDup {
			dup = "Có"
		}
		created := o.CreatedAt
		lastStep, lastAt := itemLastStep(it, orderHist[it.OrderID], itemHist[it.ID])
		values := []interface{}{
			it.InternalCode,
			storeOrder,
			seller,
			it.SKUCode,
			it.ProductName,
			it.Quantity,
			itemsMaterialText(it),
			itemsBatchText(it),
			dateCell(&created),
			itemsStatusLabel(it),
			lastStep,
			dateCell(lastAt),
			itemsFilesLabel(it),
			o.TrackingNumber,
			dateCell(o.HandedOverAt),
			dup,
			itemsChannelText(channels, o),
		}
		cell, _ := excelize.CoordinatesToCellName(1, i+2)
		if err := f.SetSheetRow(sheet, cell, &values); err != nil {
			return fail(err)
		}
	}

	dateFmt := journeyExcelDateTimeFmt
	dateStyle, err := f.NewStyle(&excelize.Style{CustomNumFmt: &dateFmt})
	if err != nil {
		return fail(err)
	}
	for _, h := range []string{itemsColCreated, itemsColLastStepAt, itemsColHandedOver} {
		c := colName(h)
		if err := f.SetCellStyle(sheet, c+"2", c+itoa(lastRow), dateStyle); err != nil {
			return fail(err)
		}
	}
	headStyle, err := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Color: "1F2A44"},
		Fill:      excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"E9EDF5"}},
		Alignment: &excelize.Alignment{Vertical: "center"},
	})
	if err != nil {
		return fail(err)
	}
	_ = f.SetCellStyle(sheet, "A1", lastCol+"1", headStyle)
	_ = f.SetRowHeight(sheet, 1, 22)
	_ = f.SetPanes(sheet, &excelize.Panes{
		Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft",
	})
	_ = f.AutoFilter(sheet, "A1:"+lastCol+itoa(lastRow), []excelize.AutoFilterOptions{})

	buf, err := f.WriteToBuffer()
	if err != nil {
		return fail(err)
	}
	return buf.Bytes(), nil
}
