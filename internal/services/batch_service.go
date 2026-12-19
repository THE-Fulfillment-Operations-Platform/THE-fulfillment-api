package services

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
	"gorm.io/gorm"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/apptypes"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// BatchService creates production batches (grouped by material) and drives the
// internal production status machine.
type BatchService struct {
	repo  *repositories.Repositories
	audit *AuditService
	// appBaseURL is the public web app origin, used for the "Link design"
	// column of the exported batch-links sheet. Empty (as in tests) falls back
	// to a relative path.
	appBaseURL string
}

// CreateBatchInput creates one batch for a single material from selected items.
// A combo item that needs several materials is handled by creating one batch per
// material (call this endpoint once per material).
type CreateBatchInput struct {
	MaterialID   uint           `json:"material_id" binding:"required"`
	OrderItemIDs []uint         `json:"order_item_ids" binding:"required,min=1"`
	Priority     string         `json:"priority"`
	DueDate      *apptypes.Date `json:"due_date"`
	Note         string         `json:"note"`
	// ProductionSite: ô "Nơi SX" của form Tạo batch (anh Kiên 08/12: tạo thẳng
	// batch cho xưởng HN khỏi phải chuyển sau). Bỏ trống = Bắc Giang như trước.
	ProductionSite string `json:"production_site"`
}

// Create builds the production batches for one material — one flat batch per
// sheet, as planBatchSplitByQuota lays them out — and their batch items. Items
// whose SKU does not include the material, or that are already scheduled for
// that material, are skipped and reported back so the caller knows exactly what
// was batched. Returns every batch created, in sheet order.
func (s *BatchService) Create(actor Actor, in CreateBatchInput) ([]*models.Batch, []uint, error) {
	material, err := s.repo.Material.FindByID(in.MaterialID)
	if err != nil {
		return nil, nil, apperr.BadRequest("material_id does not reference an existing material")
	}
	// A repeated id would become two parts of the same (item, material, attempt)
	// and die on the unique index as a 500; zero is no item at all.
	in.OrderItemIDs = dedupeIDs(in.OrderItemIDs)
	if len(in.OrderItemIDs) == 0 {
		return nil, nil, apperr.Unprocessable("Chưa chọn sản phẩm nào để tạo batch.")
	}

	priority := models.Priority(in.Priority)
	switch priority {
	case models.PriorityNormal, models.PriorityHigh, models.PriorityUrgent:
	default:
		priority = models.PriorityNormal
	}
	site := models.NormalizeSite(in.ProductionSite)
	if site == "" {
		site = models.DefaultProductionSite
	}
	if !models.IsKnownSite(site) {
		return nil, nil, apperr.BadRequest("Nơi sản xuất không hợp lệ: " + in.ProductionSite)
	}

	// The quota is per (SKU, material) pair: how many products of that SKU one
	// sheet of this material yields — declared by the factory, else estimated
	// from the two sizes (models.ProductionQuotaSource).
	quotaFor := func(it *models.OrderItem) int {
		return resolveProductionQuota(it.SKU, material)
	}

	var created []*models.Batch
	var skipped []uint

	err = s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)

		// Parts already scheduled, read INSIDE the transaction: read before it, a
		// double click (or two people on the same pool) could both pass the check
		// and batch the same products twice — the second run just takes attempt 2.
		existing, err := txRepo.Batch.ExistingActiveItemMaterial(in.OrderItemIDs)
		if err != nil {
			return err
		}

		// Bulk-load every selected item (order + SKU materials) in one query set —
		// the per-item checks below then run entirely in memory instead of issuing
		// a fully-preloaded FindByID per item.
		itemsByID, err := txRepo.OrderItem.FindForBatching(in.OrderItemIDs)
		if err != nil {
			return err
		}

		// Resolve eligible items in the caller's order (so the quota split groups them
		// in that same order); everything ineligible is reported back as skipped —
		// WITH the reason, because "không có sản phẩm hợp lệ" on its own leaves the
		// user staring at a list the screen just offered them.
		var eligible []*models.OrderItem
		reasons := map[uint]string{} // itemID → vì sao bị loại
		label := func(itemID uint) string {
			if it := itemsByID[itemID]; it != nil && it.InternalCode != "" {
				return it.InternalCode
			}
			return fmt.Sprintf("#%d", itemID)
		}
		skip := func(itemID uint, reason string) {
			skipped = append(skipped, itemID)
			reasons[itemID] = reason
		}
		for _, itemID := range in.OrderItemIDs {
			item, ok := itemsByID[itemID]
			if !ok {
				skip(itemID, "không tìm thấy sản phẩm")
				continue
			}
			// Only approved orders may enter production.
			if item.Order == nil || item.Order.ReviewStatus != models.ReviewApproved {
				skip(itemID, "đơn chưa được duyệt")
				continue
			}
			if itemCancelled(item.CancellationStatus) {
				skip(itemID, "sản phẩm đã huỷ")
				continue
			}
			// The item's SKU must include this material.
			if !skuHasMaterial(item.SKU, material.ID) {
				skip(itemID, "SKU không dùng NVL "+material.Code)
				continue
			}
			// Skip if already scheduled for this material. Parts scrapped after a QC
			// fail don't count — that is what lets a re-made product be batched again.
			if existing[itemID] != nil && existing[itemID][material.ID] {
				skip(itemID, "đã nằm trong một batch khác của NVL này")
				continue
			}
			// Same two guards as the create-batch pool (designReadyUnbatchedSubquery),
			// so a stale screen or a hand-made request can't batch what the pool
			// no longer offers.
			if item.Order.SellerStatus != models.SellerStatusProduction {
				skip(itemID, "đơn đã đóng gói / bàn giao, không gom batch lại")
				continue
			}
			if livePartsCoverSKU(item.SKU, existing[itemID]) {
				skip(itemID, "đã nằm trong batch NVL cũ của SKU (SKU đổi NVL sau khi gom) — muốn làm lại bằng NVL mới thì xoá batch cũ trước")
				continue
			}
			eligible = append(eligible, item)
		}
		if len(eligible) == 0 {
			return apperr.Unprocessable("Không gom được sản phẩm nào vào batch: " + describeSkips(in.OrderItemIDs, reasons, label))
		}

		groups := planBatchSplitByQuota(eligible, quotaFor)

		// newBatch builds a batch carrying the shared attributes; createWithItems
		// persists a batch, stamps its code, attaches items and records history.
		newBatch := func() *models.Batch {
			return &models.Batch{
				MaterialID: material.ID, Status: models.StatusPending, Priority: priority,
				DueDate: in.DueDate.TimePtr(), Note: in.Note, CreatedByID: actor.IDPtr(),
				ProductionSite: site,
			}
		}
		attachItems := func(batch *models.Batch, items []*models.OrderItem) error {
			// A product can be produced more than once (QC fail → re-make), so each
			// new part carries the next attempt number for its (item, material). One
			// query for the whole batch; first-time items simply get attempt 1.
			itemIDs := make([]uint, 0, len(items))
			for _, item := range items {
				itemIDs = append(itemIDs, item.ID)
			}
			nextAttempt, err := txRepo.Batch.NextAttempts(material.ID, itemIDs)
			if err != nil {
				return err
			}
			batchItems := make([]models.BatchItem, 0, len(items))
			for _, item := range items {
				attempt := nextAttempt[item.ID]
				if attempt < 1 {
					attempt = 1
				}
				batchItems = append(batchItems, models.BatchItem{
					BatchID: batch.ID, OrderItemID: item.ID, MaterialID: material.ID,
					Status: models.StatusPending, Attempt: attempt,
				})
			}
			if err := txRepo.Batch.CreateItems(batchItems); err != nil {
				return err
			}
			history := make([]models.StatusHistory, 0, len(batchItems))
			for _, bi := range batchItems {
				history = append(history, models.StatusHistory{
					EntityType: models.EntityBatchItem, EntityID: bi.ID,
					ToStatus: string(models.StatusPending), ChangedByID: actor.IDPtr(),
					Note: "added to batch " + batch.Code,
				})
			}
			return txRepo.Status.CreateBulk(history)
		}

		// One flat batch per sheet. Codes "#101<id>" come from the row's own id, so
		// every batch is a first-class citizen of the list — no parent wrapper, no
		// "-1/-2" suffixes (khách chốt 24/09/2026: "bỏ lớp mẹ đi, để nó ra một
		// batch mới cho dễ quản lý").
		for _, group := range groups {
			// Never a batch without a part: a header with nothing to make is what
			// "batch rỗng 0 sản phẩm" looks like on the list (#6380).
			if len(group) == 0 {
				continue
			}
			batch := newBatch()
			if err := txRepo.Batch.Create(batch); err != nil {
				return err
			}
			batch.Code = fmt.Sprintf("#%d", 101000+batch.ID)
			if err := txRepo.Batch.Update(batch); err != nil {
				return err
			}
			if err := attachItems(batch, group); err != nil {
				return err
			}
			_ = recordStatus(txRepo, models.EntityBatch, batch.ID, "", string(models.StatusPending), actor, "batch created")
			created = append(created, batch)
		}
		if len(created) == 0 {
			return apperr.Unprocessable("Không gom được sản phẩm nào vào batch.")
		}
		return nil
	})
	if err != nil {
		if ae, ok := apperr.As(err); ok {
			return nil, nil, ae
		}
		return nil, nil, apperr.Internal("could not create batch").Wrap(err)
	}

	// Recompute affected items' internal status outside the create transaction.
	_, _ = recomputeOrderItemStatuses(s.repo, in.OrderItemIDs, actor)

	out := make([]*models.Batch, 0, len(created))
	codes := make([]string, 0, len(created))
	for _, b := range created {
		full, err := s.repo.Batch.FindByID(b.ID)
		if err != nil {
			return nil, nil, apperr.Internal("could not reload batch").Wrap(err)
		}
		out = append(out, full)
		codes = append(codes, full.Code)
	}
	s.audit.Log(actor, "BATCH_CREATE", "batch", &out[0].ID,
		fmt.Sprintf("Created %d batch (%s) (material=%s)", len(out), strings.Join(codes, ", "), material.Code),
		models.JSONMap{"skipped": skipped, "batch_codes": codes})
	return out, skipped, nil
}

// resolveProductionQuota returns the production quota that applies to one
// (SKU, material) pair: how many products of that SKU a single sheet of the
// material yields — the declared number when the factory typed one, else the
// size estimate (models.ProductionQuota). 0 means neither → no quota → the
// SKU is never split.
//
// The quota MUST be resolved per pair, not per material: the same mica sheet
// yields ten small trays but only four large ones, so batching every SKU of a
// material against one number silently overfills or wastes sheets.
func resolveProductionQuota(sku *models.SKU, material *models.Material) int {
	return models.ProductionQuota(sku, material)
}

// itemProducts is how many products one order line represents (a line always
// counts as at least one).
func itemProducts(it *models.OrderItem) int {
	if it.Quantity < 1 {
		return 1
	}
	return it.Quantity
}

// planBatchSplitByQuota partitions items into production batches — the rule
// the customer laid out on 2026-09-24:
//
//  1. Items are grouped into FAMILIES: the SKU's parent SKU, or the SKU itself
//     when it has no parent. Products of different families never share a
//     batch (different product lines → different print/cut files).
//  2. Inside a family the lines are ordered by SKU (first seen first), so a
//     SKU's own products fill a sheet before anything else is added.
//  3. A sheet is filled by SHARE: each product takes 1/quota of the sheet —
//     the pair's quota, how many of that SKU one sheet of this material yields
//     — and when a SKU runs out with room to spare, its sibling SKUs (same
//     parent) top the sheet up: 20 of a 40-per-sheet SKU leave half a sheet,
//     which takes 10 of a sibling at 20 per sheet. A line that no longer fits
//     opens the next batch. Shares are added as exact fractions (math/big.Rat)
//     so 1/3+1/3+1/3 is exactly one sheet, not 0.999….
//  4. A SKU with no quota (quotaFor returns 0) can't be measured against a
//     sheet, so its lines form one batch of their own.
//
// A single line that on its own exceeds the quota keeps its own over-quota
// batch — splitting one order line across batches is a business decision the
// customer has not made, so the line stays whole and visible instead.
//
// History: 18/09 let ANY SKUs share a sheet by share — on a mixed pool a sheet
// almost never filled, so nothing ever split; 24/09 morning grouped strictly
// per SKU; the customer then asked for siblings to top up the leftover space,
// which is this version.
func planBatchSplitByQuota(items []*models.OrderItem, quotaFor func(*models.OrderItem) int) [][]*models.OrderItem {
	if len(items) == 0 {
		return nil
	}
	skuKey := func(it *models.OrderItem) uint {
		if it.SKU != nil {
			return it.SKU.ID
		}
		if it.SKUID != nil {
			return *it.SKUID
		}
		return 0
	}
	familyKey := func(it *models.OrderItem) uint {
		if it.SKU != nil && it.SKU.ParentID != nil {
			return *it.SKU.ParentID
		}
		return skuKey(it)
	}

	// Families in first-seen order; inside each, SKUs in first-seen order.
	var familyOrder []uint
	families := map[uint][]uint{}           // family → SKU keys in order
	lines := map[uint][]*models.OrderItem{} // SKU key → its lines in order
	for _, it := range items {
		f := familyKey(it)
		k := skuKey(it)
		if _, seen := lines[k]; !seen {
			if _, fseen := families[f]; !fseen {
				familyOrder = append(familyOrder, f)
			}
			families[f] = append(families[f], k)
		}
		lines[k] = append(lines[k], it)
	}

	var groups [][]*models.OrderItem
	one := new(big.Rat).SetInt64(1)
	for _, f := range familyOrder {
		var current []*models.OrderItem
		used := new(big.Rat) // share of the sheet consumed by `current`
		flush := func() {
			if len(current) > 0 {
				groups = append(groups, current)
				current = nil
				used = new(big.Rat)
			}
		}
		for _, k := range families[f] {
			quota := quotaFor(lines[k][0]) // same SKU, same material → same quota for every line
			if quota <= 0 {
				// Unmeasurable: its own batch, outside the shared sheet.
				flush()
				groups = append(groups, lines[k])
				continue
			}
			for _, it := range lines[k] {
				share := big.NewRat(int64(itemProducts(it)), int64(quota))
				next := new(big.Rat).Add(used, share)
				if len(current) > 0 && next.Cmp(one) > 0 {
					flush()
					next = share
				}
				current = append(current, it)
				used = next
			}
		}
		flush()
	}
	return groups
}

func (s *BatchService) Get(id uint) (*models.Batch, error) {
	b, err := s.repo.Batch.FindByID(id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperr.NotFound("Batch not found")
		}
		return nil, apperr.Internal("lookup failed").Wrap(err)
	}
	return b, nil
}

func (s *BatchService) List(f repositories.BatchFilter) ([]models.Batch, int64, error) {
	f.Page = f.Page.Normalize()
	days, now, err := prepareDeadline(s.repo)
	if err != nil {
		return nil, 0, err
	}
	f.Deadlines, f.Now = days, now
	rows, total, err := s.repo.Batch.List(f)
	if err != nil {
		return rows, total, err
	}
	return rows, total, annotateBatchDeadlines(s.repo, rows, days, now)
}

// StageCountsResult: số batch mỗi chặng dưới bộ lọc hiện tại. Stages có ĐỦ mọi
// chặng đã biết (0 nếu không có) cộng chặng lạ nếu DB có; ByStatus tách theo trạng
// thái lưu (cột mặc định của Bảng sản xuất); Rows là bảng gốc.
type StageCountsResult struct {
	Stages   map[string]int64               `json:"stages"`
	ByStatus map[string]map[string]int64    `json:"by_status"`
	Rows     []repositories.BatchStageCount `json:"rows"`
	Order    []string                       `json:"order"`
}

// StageCounts đếm batch theo chặng (GET /api/batches/stage-counts).
func (s *BatchService) StageCounts(f repositories.BatchFilter) (*StageCountsResult, error) {
	rows, err := s.repo.Batch.StageCounts(f)
	if err != nil {
		return nil, err
	}
	out := &StageCountsResult{
		Stages:   map[string]int64{},
		ByStatus: map[string]map[string]int64{},
		Rows:     rows,
		Order:    append([]string(nil), repositories.AllBatchStages...),
	}
	if out.Rows == nil {
		out.Rows = []repositories.BatchStageCount{}
	}
	for _, st := range repositories.AllBatchStages {
		out.Stages[st] = 0
	}
	for _, r := range rows {
		out.Stages[r.Stage] += r.Count
		if out.ByStatus[r.Status] == nil {
			out.ByStatus[r.Status] = map[string]int64{}
		}
		out.ByStatus[r.Status][r.Stage] += r.Count
		if !repositories.IsBatchStage(r.Stage) && !containsStr(out.Order, r.Stage) {
			out.Order = append(out.Order, r.Stage)
		}
	}
	return out, nil
}

// FilterOptions: chất liệu / seller / ưu tiên lấy từ chính các batch (GET /api/batches/filter-options).
func (s *BatchService) FilterOptions() (*repositories.BatchFilterOptions, error) {
	return s.repo.Batch.FilterOptions()
}

// FilterOptionsForSite: như FilterOptions, chỉ tính batch của nơi sản xuất site
// (tài khoản bị giới hạn); site rỗng = mọi batch.
func (s *BatchService) FilterOptionsForSite(site string) (*repositories.BatchFilterOptions, error) {
	return s.repo.Batch.FilterOptionsForSite(site)
}

func containsStr(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// UpdateStatusInput sets a new production status on a batch.
type UpdateStatusInput struct {
	Status string `json:"status" binding:"required"`
	Note   string `json:"note"`
}

// UpdateStatus moves a batch (and all its batch items) to a new internal status
// and recomputes the affected items. Used by the production board / batch detail
// for Pending → Đã in → Đã cắt → Đã QC.
func (s *BatchService) UpdateStatus(actor Actor, batchID uint, in UpdateStatusInput) (*models.Batch, error) {
	newStatus := models.InternalStatus(in.Status)
	if !newStatus.Valid() {
		return nil, apperr.BadRequest("Invalid status (PENDING|PRINTED|CUT|QC_PASSED)")
	}
	// The production board only advances fabrication stages (PENDING/PRINTED/CUT).
	// QC_PASSED is a product-level gate set exactly once at the QC station when the
	// whole finished product (every material part) is done — not per-material batch.
	// A batch still reaches QC_PASSED, but only by rolling up from its QC-passed items.
	if newStatus == models.StatusQCPassed {
		return nil, apperr.Unprocessable("Không đặt 'Đã QC' ở bảng sản xuất. QC được thực hiện 1 lần ở trạm QC khi cả sản phẩm (mọi NVL) đã sản xuất xong.")
	}
	// The guards below need the batch row and (for fabrication stages) which links
	// exist — not the full detail payload with every association preloaded, which
	// cost a handful of round trips to the remote DB before being thrown away.
	batch, err := s.repo.Batch.FindLite(batchID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperr.NotFound("Batch not found")
		}
		return nil, apperr.Internal("lookup failed").Wrap(err)
	}
	// A QC-passed batch is finished; the board never edits it (undoing QC is a
	// deliberate QC-station action, not a status click). Mirrors the FE lock.
	if batch.Status == models.StatusQCPassed {
		return nil, apperr.Unprocessable("Batch đã QC — không cập nhật trạng thái ở bảng sản xuất nữa.")
	}
	// Batch đã đóng (huỷ cả tấm, hoặc mọi phần đã bị huỷ ở QC) không còn gì để
	// sản xuất — hàng làm lại nằm ở batch mới.
	if batch.ClosedAt != nil {
		return nil, apperr.Unprocessable("Batch " + batch.Code + " đã đóng — không cập nhật trạng thái nữa. Hàng làm lại nằm ở batch mới.")
	}
	// Production moves forward: a batch never regresses to an earlier stage, which
	// protects the QC gate (regressing a CUT batch would un-finish its items). The
	// one exception is OWNER, who may step a batch back to fix a mistaken advance.
	// Rework is remake + a note, not a status rollback.
	if newStatus.Rank() < batch.Status.Rank() && !actor.Role.IsSuper() {
		return nil, apperr.Unprocessable("Sản xuất chỉ tiến, không lùi: batch đang ở '" + string(batch.Status) + "', không thể hạ về '" + string(newStatus) + "'. (Chỉ OWNER / Kỹ thuật viên được sửa khi bấm nhầm.)")
	}
	if err := cutNeedsPrint(batch.Code, batch.Status, newStatus); err != nil {
		return nil, err
	}
	// Entering fabrication requires the batch's shared production files. The print
	// and cut files are ganged once per batch, so nobody can have printed or cut
	// without them on record — and marking a stage done without them would strand
	// the batch in the design queue, which only clears once both links exist.
	if newStatus == models.StatusPrinted || newStatus == models.StatusCut {
		kinds, err := s.repo.Batch.LinkKindsForBatch(batch.ID)
		if err != nil {
			return nil, apperr.Internal("could not read batch links").Wrap(err)
		}
		var hasPrint, hasCut bool
		for _, k := range kinds {
			switch k {
			case models.BatchLinkPrint:
				hasPrint = true
			case models.BatchLinkCut:
				hasCut = true
			}
		}
		if !hasPrint || !hasCut {
			var missing []string
			if !hasPrint {
				missing = append(missing, "link in")
			}
			if !hasCut {
				missing = append(missing, "link cắt")
			}
			return nil, apperr.Unprocessable("Batch chưa có " + strings.Join(missing, " và ") +
				". Thêm link sản xuất dùng chung trước khi chuyển sang '" + string(newStatus) + "'.")
		}
	}

	affectedItems := map[uint]bool{}
	err = s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)
		// Đọc lại batch có khoá dòng, ngay trong transaction. Mọi guard ở trên chạy
		// trên bản đọc trước transaction, nên giữa lúc render màn hình và lúc ghi,
		// batch có thể đã bị huỷ (đóng) hoặc đã được đẩy trạng thái ở nơi khác —
		// và không có vòng này thì lệnh vẫn ghi đè lên trạng thái mới đó.
		locked, err := txRepo.Batch.FindLiteManyForUpdate([]uint{batch.ID})
		if err != nil {
			return err
		}
		if len(locked) == 0 {
			return apperr.NotFound("Batch not found")
		}
		fresh := locked[0]
		if fresh.ClosedAt != nil {
			return apperr.Unprocessable("Batch " + fresh.Code + " vừa bị huỷ/đóng — tải lại bảng sản xuất.")
		}
		if fresh.Status == models.StatusQCPassed {
			return apperr.Unprocessable("Batch đã QC — không cập nhật trạng thái ở bảng sản xuất nữa.")
		}
		if newStatus.Rank() < fresh.Status.Rank() && !actor.Role.IsSuper() {
			return apperr.Unprocessable("Sản xuất chỉ tiến, không lùi: batch đang ở '" + string(fresh.Status) + "', không thể hạ về '" + string(newStatus) + "'. (Chỉ OWNER / Kỹ thuật viên được sửa khi bấm nhầm.)")
		}
		// Same gate on the locked row: a concurrent change may have moved it.
		if err := cutNeedsPrint(fresh.Code, fresh.Status, newStatus); err != nil {
			return err
		}
		batch.Status = fresh.Status
		// Cancelled parts are filtered out by the query itself — the cascade never
		// touches them, so there is no reason to fetch them and their cancellation
		// status in a second statement.
		items, err := txRepo.Batch.ActiveBatchItemsForBatch(batch.ID)
		if err != nil {
			return err
		}
		var history []models.StatusHistory
		moved := make([]uint, 0, len(items))
		for i := range items {
			bi := &items[i]
			// Never let a board change touch an already QC-passed part. In a mixed
			// batch (one order QC-passed while another still in production) this stops
			// a batch move — especially an OWNER regression — from silently un-QC'ing it.
			if bi.Status == models.StatusQCPassed {
				continue
			}
			if bi.Status == newStatus {
				continue
			}
			old := string(bi.Status)
			bi.Status = newStatus
			moved = append(moved, bi.ID)
			history = append(history, models.StatusHistory{
				EntityType: models.EntityBatchItem, EntityID: bi.ID,
				FromStatus: old, ToStatus: string(newStatus),
				ChangedByID: actor.IDPtr(), Note: in.Note,
			})
			affectedItems[bi.OrderItemID] = true
		}
		// Every moved part lands on the same status, so it is one UPDATE regardless
		// of batch size (this used to be one statement per item).
		if err := txRepo.Batch.UpdateBatchItemStatuses(moved, newStatus); err != nil {
			return err
		}
		oldBatch := string(batch.Status)
		batch.Status = newStatus
		if err := txRepo.Batch.UpdateStatusColumn(batch.ID, newStatus); err != nil {
			return err
		}
		history = append(history, models.StatusHistory{
			EntityType: models.EntityBatch, EntityID: batch.ID,
			FromStatus: oldBatch, ToStatus: string(newStatus),
			ChangedByID: actor.IDPtr(), Note: in.Note,
		})
		return txRepo.Status.CreateBulk(history)
	})
	if err != nil {
		return nil, apperr.Internal("could not update batch status").Wrap(err)
	}

	itemIDs := make([]uint, 0, len(affectedItems))
	for itemID := range affectedItems {
		itemIDs = append(itemIDs, itemID)
	}
	_, _ = recomputeOrderItemStatuses(s.repo, itemIDs, actor)

	s.audit.Log(actor, "BATCH_STATUS_UPDATE", "batch", &batch.ID,
		fmt.Sprintf("Batch %s -> %s", batch.Code, newStatus), nil)
	return s.Get(batch.ID)
}

// cutNeedsPrint: "Đã cắt" only after "Đã in". A sheet is printed, then cut —
// marking a never-printed batch cut is how a step gets skipped unnoticed (the
// factory asked for the lock on 2026-10-06: "khoá giúp A là in xong mới ấn được
// cắt, tránh vượt rào"). Applies to every role; an owner fixing a mistake simply
// clicks "Đã in" first. Moving back (owner) and re-sending CUT are untouched.
func cutNeedsPrint(code string, current, next models.InternalStatus) error {
	if next != models.StatusCut || current == models.StatusPrinted || current == models.StatusCut {
		return nil
	}
	if current.Rank() > models.StatusCut.Rank() {
		return nil // past CUT (QC'd): the regression rules above decide
	}
	return apperr.Unprocessable("Batch " + code + " chưa in — bấm \"Đã in\" trước, in xong mới được chuyển sang \"Đã cắt\".")
}

// Delete removes a batch that production has not touched yet, releasing its
// items back to the batching pool (they reappear on the create-batch screen and
// can be re-grouped).
//
// The guard is deliberately narrow: the batch must still be PENDING (and not
// closed), and every part either untouched (PENDING, not scrapped) or belonging
// to an order item whose cancellation was APPROVED.
// A batch that was printed or cut for a live order represents physical goods and
// spent material — that is the scrap/close flow's job, not delete's. Any tem QR
// printed for the deleted batch becomes waste paper; the replacement batch prints
// its own.
//
// Ngoại lệ hàng đã duyệt huỷ (anh Kiên 11/11, batch #102178/#102183): hàng đã
// in/cắt/QC rồi đơn mới bị huỷ và huỷ được duyệt. Màn chi tiết ẩn dòng đã huỷ nên
// batch trông rỗng mà không xoá được. Phần của item đã duyệt huỷ không còn là
// việc của xưởng, nên không chặn xoá; nhưng item giữ nguyên internal_status
// (recomputeOrderItemStatuses không hạ item đã duyệt huỷ) làm bằng chứng đã sản
// xuất, và nhật ký BATCH_DELETE ghi lại từng phần bị xoá cùng trạng thái của nó.
func (s *BatchService) Delete(actor Actor, batchID uint) error {
	batch, err := s.repo.Batch.FindLite(batchID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperr.NotFound("Batch not found")
		}
		return apperr.Internal("lookup failed").Wrap(err)
	}
	var (
		itemIDs []uint
		parts   []repositories.BatchDeletePart
		links   []models.BatchLink
	)
	err = s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)
		ids := []uint{batch.ID}

		// Re-read inside the transaction: the board may have advanced the batch
		// between the screen render and the click, and the header alone can lag
		// (a PENDING batch whose part a QC action already moved), so the guard
		// checks both the header and every part.
		rows, err := txRepo.Batch.FindLiteMany(ids)
		if err != nil {
			return err
		}
		for _, b := range rows {
			if b.Status != models.StatusPending {
				return apperr.Unprocessable("Batch " + b.Code + " đã vào sản xuất (đang ở '" + string(b.Status) + "') — chỉ xoá được batch chưa sản xuất. Hàng in lỗi/bỏ đi xử lý qua QC (scrap), không qua xoá batch.")
			}
			if b.ClosedAt != nil {
				return apperr.Unprocessable("Batch " + b.Code + " đã đóng — được giữ làm lịch sử sản xuất, không xoá.")
			}
		}
		itemIDs, parts, links, err = deleteBatchesTx(txRepo, ids)
		return err
	})
	if err != nil {
		if ae, ok := apperr.As(err); ok {
			return ae
		}
		return apperr.Internal("could not delete batch").Wrap(err)
	}

	// The released items derive their status from whatever parts remain in other
	// batches — none left means back to PENDING and the batching pool. Items whose
	// cancellation was approved are skipped by the roll-up itself and keep the
	// status they reached (CUT, QC_PASSED…).
	_, _ = recomputeOrderItemStatuses(s.repo, itemIDs, actor)

	summary, meta := batchDeleteAudit(batch.Code, itemIDs, parts, links)
	s.audit.Log(actor, "BATCH_DELETE", "batch", &batch.ID, summary, meta)
	return nil
}

// deleteBatchesTx là phần ghi của lệnh xoá batch, dùng chung cho xoá một batch
// (Delete) và xoá nhiều batch (BulkDelete): chặn phần đã sản xuất của dòng đơn
// chưa duyệt huỷ, gỡ link in/cắt khỏi item, xoá cứng phần batch, xoá mềm link +
// header. Caller đã kiểm header (PENDING, chưa đóng) trong cùng transaction.
func deleteBatchesTx(txRepo *repositories.Repositories, ids []uint) (itemIDs []uint, parts []repositories.BatchDeletePart, links []models.BatchLink, err error) {
	err = func() error {
		// Một phần đã sản xuất (hoặc ghi bỏ ở QC) chỉ được đi theo batch khi dòng
		// đơn của nó đã DUYỆT HUỶ. Còn một phần như thế của dòng chưa huỷ là chặn.
		parts, err = txRepo.Batch.PartsForDelete(ids)
		if err != nil {
			return err
		}
		if blocked := deleteBlockingParts(parts); len(blocked) > 0 {
			return apperr.Unprocessable("Batch có phần đã được sản xuất hoặc đã huỷ tại QC — chỉ xoá được batch chưa sản xuất.")
		}

		itemIDs, err = txRepo.Batch.OrderItemIDsForBatches(ids)
		if err != nil {
			return err
		}

		// Un-stamp the batch's shared print/cut file from its items BEFORE the
		// parts go away (the item set is derived from batch_items). Otherwise the
		// stale URL survives on the item and the production export's item-level
		// fallback would offer the deleted batch's file to the next batch.
		for _, id := range ids {
			batchLinks, err := txRepo.Batch.LinksForBatch(id)
			if err != nil {
				return err
			}
			links = append(links, batchLinks...)
			for _, link := range batchLinks {
				column := "print_file_url"
				if link.Kind == models.BatchLinkCut {
					column = "cut_file_url"
				}
				if _, err := txRepo.OrderItem.ClearProductionFileForBatch(id, column, link.URL); err != nil {
					return err
				}
			}
		}

		// Parts are hard-deleted (idx_item_material_attempt has no deleted_at
		// predicate — see HardDeleteBatchItems); headers and links soft-delete so
		// the batch stays traceable. Status history is append-only and stays.
		if err := txRepo.Batch.HardDeleteBatchItems(ids); err != nil {
			return err
		}
		if err := txRepo.Batch.SoftDeleteLinks(ids); err != nil {
			return err
		}
		return txRepo.Batch.SoftDeleteBatches(ids)
	}()
	return itemIDs, parts, links, err
}

// deleteBlockingParts trả các phần chặn xoá batch: đã sản xuất (qua PENDING hoặc
// đã ghi bỏ ở QC) mà dòng đơn CHƯA duyệt huỷ.
func deleteBlockingParts(parts []repositories.BatchDeletePart) []repositories.BatchDeletePart {
	var blocked []repositories.BatchDeletePart
	for _, p := range parts {
		if p.Started() && !p.CancelApproved() {
			blocked = append(blocked, p)
		}
	}
	return blocked
}

// batchDeleteAudit dựng tóm tắt + metadata cho nhật ký BATCH_DELETE: từng phần bị
// xoá với trạng thái của nó, các item giữ nguyên trạng thái vì đã duyệt huỷ, link
// in/cắt của batch, và cờ only_cancelled_items = mọi phần đều thuộc dòng đơn đã
// duyệt huỷ (batch "chỉ còn hàng đã huỷ").
func batchDeleteAudit(code string, itemIDs []uint, parts []repositories.BatchDeletePart, links []models.BatchLink) (string, models.JSONMap) {
	onlyCancelled := len(parts) > 0
	producedCancelled := 0
	keptSeen := map[uint]bool{}
	keptItemIDs := []uint{}
	for _, p := range parts {
		if !p.CancelApproved() {
			onlyCancelled = false
			continue
		}
		if p.Started() {
			producedCancelled++
		}
		if !keptSeen[p.OrderItemID] {
			keptSeen[p.OrderItemID] = true
			keptItemIDs = append(keptItemIDs, p.OrderItemID)
		}
	}
	linkMeta := make([]models.JSONMap, 0, len(links))
	for _, l := range links {
		linkMeta = append(linkMeta, models.JSONMap{"kind": string(l.Kind), "url": l.URL})
	}
	if parts == nil {
		parts = []repositories.BatchDeletePart{}
	}
	summary := fmt.Sprintf("Deleted batch %s", code)
	if onlyCancelled {
		summary += " (chỉ còn hàng đã duyệt huỷ)"
	}
	return summary, models.JSONMap{
		"released_item_ids":        itemIDs,
		"parts":                    parts,
		"only_cancelled_items":     onlyCancelled,
		"produced_cancelled_parts": producedCancelled,
		"status_kept_item_ids":     keptItemIDs,
		"links":                    linkMeta,
	}
}

// ---------- Batch links (print / cut) ----------

// SetBatchLinkInput sets (or replaces) a batch's print or cut link.
type SetBatchLinkInput struct {
	Kind string `json:"kind" binding:"required"` // PRINT | CUT
	URL  string `json:"url" binding:"required"`
	// Reason is required when the call REPLACES an existing link with a
	// different URL — swapping a production file is a deliberate act.
	Reason string `json:"reason"`
}

// SetBatchLink attaches a print or cut link to a whole batch. The link is entered
// once per batch (shared by every design in it) rather than repeated per item.
// Re-adding the same kind updates the existing row (never creating a duplicate,
// enforced by the partial unique index), recording who changed it and when. The
// URL must be a valid http(s) link; an empty string is rejected.
//
// The link is also stamped onto every item in the batch (print_file_url for PRINT,
// cut_file_url for CUT). A designer gangs many personalised designs onto a single
// sheet, so the resulting print/cut file belongs to the batch, not to any one item
// — this is what saves entering it once per order.
func (s *BatchService) SetBatchLink(actor Actor, batchID uint, in SetBatchLinkInput) (*models.BatchLink, error) {
	kind := models.BatchLinkKind(strings.ToUpper(strings.TrimSpace(in.Kind)))
	if !kind.Valid() {
		return nil, apperr.BadRequest("kind phải là PRINT hoặc CUT")
	}
	rawURL := strings.TrimSpace(in.URL)
	if rawURL == "" {
		return nil, apperr.BadRequest("URL không được để trống")
	}
	if !isValidHTTPURL(rawURL) {
		return nil, apperr.BadRequest("URL không hợp lệ (phải là http hoặc https)")
	}
	reason := strings.TrimSpace(in.Reason)
	if len(reason) > maxLinkReasonLen {
		return nil, apperr.BadRequest(fmt.Sprintf("Lý do quá dài (tối đa %d ký tự)", maxLinkReasonLen))
	}
	batch, err := s.Get(batchID)
	if err != nil {
		return nil, err
	}
	// Same lock rules as the pair endpoint: parent / closed / past-PENDING
	// batches never take a link change (production already ran on the old file).
	if err := batchLinkLockedGuard(batch); err != nil {
		return nil, err
	}

	now := time.Now()
	// The per-item column this kind fans out to. Fixed literals, never user input.
	column := "print_file_url"
	if kind == models.BatchLinkCut {
		column = "cut_file_url"
	}

	var link *models.BatchLink
	action := "BATCH_LINK_ADD"
	oldURL := ""
	// Saving the link and stamping it onto the items is one unit of work: a batch
	// whose link says one thing while its items say another is worse than neither.
	if err := s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)

		// Guard "batch đã đóng" phải nằm trong transaction: một batch bị huỷ ngay
		// sau khi màn hình được render mà vẫn nhận link mới thì lệnh fan-out bên
		// dưới sẽ đóng dấu lại URL lên đúng những sản phẩm vừa được gỡ ra.
		locked, err := txRepo.Batch.FindLiteManyForUpdate([]uint{batchID})
		if err != nil {
			return apperr.Internal("could not lock batch").Wrap(err)
		}
		if len(locked) == 0 {
			return apperr.NotFound("Batch not found")
		}
		if err := batchLinkLockedGuard(&locked[0]); err != nil {
			return err
		}

		existing, err := txRepo.Batch.FindLink(batchID, kind)
		if err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return apperr.Internal("could not look up batch link").Wrap(err)
			}
			link = &models.BatchLink{BatchID: batchID, Kind: kind, URL: rawURL, UpdatedByID: actor.IDPtr(), LinkUpdatedAt: now}
			if err := txRepo.Batch.CreateLink(link); err != nil {
				return apperr.Internal("could not add batch link").Wrap(err)
			}
		} else {
			action = "BATCH_LINK_UPDATE"
			oldURL = existing.URL
			// Swapping a production file for a DIFFERENT one needs a reason —
			// the audit keeps who, what and why. Re-saving the same URL doesn't.
			if existing.URL != rawURL && reason == "" {
				return apperr.Unprocessable("Batch đã có link này — cần lý do khi thay thế bằng link khác.")
			}
			existing.URL = rawURL
			existing.UpdatedByID = actor.IDPtr()
			existing.LinkUpdatedAt = now
			if err := txRepo.Batch.UpdateLink(existing); err != nil {
				return apperr.Internal("could not update batch link").Wrap(err)
			}
			link = existing
		}

		// Fan the shared file out onto every item in the batch: the production
		// export, QR labels and QC all read the per-item column, so this is what
		// makes "same batch → same print/cut file" true for them. Replacing a link
		// re-stamps every item, so the batch never ends up half-updated.
		if _, err := txRepo.OrderItem.SetProductionFileForBatch(batchID, column, rawURL); err != nil {
			return apperr.Internal("could not apply batch link to items").Wrap(err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	s.audit.Log(actor, action, "batch", &batchID,
		fmt.Sprintf("Set %s link on batch %d", kind, batchID),
		models.JSONMap{"kind": string(kind), "url": rawURL, "old_url": oldURL, "reason": reason})

	links, _ := s.repo.Batch.LinksForBatch(batchID)
	for i := range links {
		if links[i].ID == link.ID {
			return &links[i], nil
		}
	}
	return link, nil
}

func skuHasMaterial(sku *models.SKU, materialID uint) bool {
	if sku == nil {
		return false
	}
	for _, m := range sku.Materials {
		if m.MaterialID == materialID {
			return true
		}
	}
	return false
}

// livePartsCoverSKU reports whether an item's live production parts (scrapped
// ones excluded; liveMaterials = the materials they sit on) already cover its SKU:
// as many distinct materials as the SKU maps to now. That holds for a normally
// finished schedule, and also when the SKU's materials were edited after the
// item was batched (anh Kiên 17/11/2026: Basswood 5 ly → 3 ly) — the item is
// being, or was, made on the old material and needs no part on the new one. A
// combo half-way through (part on A, none yet on B) is not covered, so B is still
// required. SQL twin: repositories.livePartsCoverSKUSQL — change both together.
func livePartsCoverSKU(sku *models.SKU, liveMaterials map[uint]bool) bool {
	if sku == nil || len(sku.Materials) == 0 {
		return false
	}
	return len(liveMaterials) >= len(sku.Materials)
}

// skuMaterialsAllIn reports whether every material the SKU maps to now is in the
// given set. Together with livePartsCoverSKU it tells "fully scheduled on the
// SKU's own materials" (true) from "scheduled on materials the SKU has since
// dropped" (false).
func skuMaterialsAllIn(sku *models.SKU, materials map[uint]bool) bool {
	if sku == nil {
		return false
	}
	for _, sm := range sku.Materials {
		if !materials[sm.MaterialID] {
			return false
		}
	}
	return true
}

// ---------- Legacy production-template export ----------

// productionTemplateHeaders is the exact, ordered legacy production-template
// header row. The workshop's existing spreadsheet relies on this precise column
// order and spelling — note "Mã nội bộ" intentionally appears twice (positions 1
// and 13) for legacy compatibility. Do not reorder or rename.
var productionTemplateHeaders = []string{
	"Mã nội bộ",
	"SỐ Batch",
	"Ngày",
	"Order ID",
	"SKU",
	"Loại VL",
	"Mô tả Sp để QC (Hiện lên phần QC)",
	"Mã ảnh (copy bên TĐN Ctr + Ship + V...)",
	"Số thứ tự",
	"Số lượng",
	"Link ảnh",
	"Mock up",
	"Mã nội bộ",
	"Tên khách",
	"Tên File",
	"Link in",
	"Link cắt",
}

// productionBackDesignHeader is an 18th column (R), present only when the
// batch holds a two-sided product — AFTER the 17 legacy columns, so a sheet
// that reads columns by position keeps working.
//
// History: on 2026-10-04 the export was cut down to five columns after the
// factory wrote "ko cần hết. Chủ yếu là: tên batch/mã nội bộ/sku/sl/link
// design". "Chủ yếu là" meant "mostly these", not "only these": two days later
// the factory reported the sheet "thiếu mất mấy trường dữ liệu". The 17 columns
// are back, unchanged; do not trim them on a "chủ yếu" again.
const productionBackDesignHeader = "Link design mặt sau"

// seqStr renders the batch sequence (STT), leaving 0 (not numbered) blank.
func seqStr(n int) string {
	if n == 0 {
		return ""
	}
	return itoa(n)
}

// ProductionTemplateGrid builds the legacy production-template grid — the header
// row followed by one row per batch item — for a fully-loaded batch (with
// Items.OrderItem.Order and Items.Material preloaded). It is a pure function so
// the column order and per-field mapping can be unit-tested without a database.
func ProductionTemplateGrid(batch *models.Batch) [][]string {
	date := batch.CreatedAt.Format("2006-01-02")
	grid := make([][]string, 0, len(batch.Items)+1)
	grid = append(grid, productionTemplateHeaders)
	batchPrintURL, batchCutURL := batchProductionLinks(batch)
	var backs []string // per data row, for the optional back-design column
	twoSided := false

	// Cùng hàm đánh STT với API chi tiết batch: cột "Số thứ tự" của Excel khớp
	// cột STT trên bảng và thứ tự tem QR. Gọi lại ở đây để hàm thuần này đúng
	// kể cả khi caller đưa vào batch chưa đánh số.
	models.NumberBatchItems(batch.Items)
	for _, bi := range batch.Items {
		it := bi.OrderItem
		if it == nil || itemCancelled(it.CancellationStatus) {
			continue
		}
		back := strings.TrimSpace(it.BackDesignURL)
		backs = append(backs, back)
		if back != "" {
			twoSided = true
		}
		// Loại VL comes from the batch's material (batches are material-scoped).
		materialName := batch.Material.Name
		if bi.Material != nil {
			if bi.Material.Name != "" {
				materialName = bi.Material.Name
			} else {
				materialName = bi.Material.Code
			}
		}
		var orderID, customer string
		if it.Order != nil {
			orderID = it.Order.StoreOrderID
			customer = it.Order.ShippingName
		}
		printURL, cutURL := batchPrintURL, batchCutURL
		if printURL == "" {
			printURL = it.PrintFileURL
		}
		if cutURL == "" {
			cutURL = it.CutFileURL
		}
		grid = append(grid, []string{
			it.InternalCode,       // Mã nội bộ
			batch.Code,            // SỐ Batch
			date,                  // Ngày
			orderID,               // Order ID
			it.SKUCode,            // SKU
			materialName,          // Loại VL
			it.QCDescription,      // Mô tả Sp để QC
			it.ImageCode,          // Mã ảnh
			seqStr(bi.Sequence),   // Số thứ tự = vị trí trong batch = thứ tự tem QR
			itoa(it.Quantity),     // Số lượng
			it.DesignURL,          // Link ảnh
			it.MockupURL,          // Mock up
			it.InternalCode,       // Mã nội bộ (legacy 2nd copy)
			customer,              // Tên khách
			it.ProductionFileName, // Tên File
			printURL,              // Link in (batch link overrides legacy item link)
			cutURL,                // Link cắt (batch link overrides legacy item link)
		})
	}
	if twoSided {
		// Copy the header: appending to the package-level slice could write into
		// its spare capacity and change the header of every later export.
		grid[0] = append(append([]string{}, productionTemplateHeaders...), productionBackDesignHeader)
		for i := 1; i < len(grid); i++ {
			grid[i] = append(grid[i], backs[i-1])
		}
	}
	return grid
}

// batchProductionLinks returns the canonical shared links for a batch. Legacy
// item-level links remain as a fallback for batches created before BatchLink.
func batchProductionLinks(batch *models.Batch) (printURL, cutURL string) {
	for _, link := range batch.Links {
		switch link.Kind {
		case models.BatchLinkPrint:
			printURL = link.URL
		case models.BatchLinkCut:
			cutURL = link.URL
		}
	}
	return strings.TrimSpace(printURL), strings.TrimSpace(cutURL)
}

// productionColumnWidths sets sensible Excel column widths (in characters) for the
// 17 production-template columns, keeping URL columns wide and codes/counts compact
// so the sheet is readable without manual resizing.
var productionColumnWidths = []float64{
	16, // A  Mã nội bộ
	10, // B  SỐ Batch
	12, // C  Ngày
	22, // D  Order ID
	16, // E  SKU
	18, // F  Loại VL
	32, // G  Mô tả QC
	22, // H  Mã ảnh
	9,  // I  Số thứ tự
	9,  // J  Số lượng
	42, // K  Link ảnh
	42, // L  Mock up
	16, // M  Mã nội bộ
	20, // N  Tên khách
	22, // O  Tên File
	42, // P  Link in
	42, // Q  Link cắt
	42, // R  Link design mặt sau (only when the batch has a two-sided item)
}

// GetWithScrapHistory loads a batch for viewing/exporting và, với batch ĐÃ ĐÓNG,
// đọc cả những phần đã huỷ.
//
// Batch detail cố tình chỉ preload phần còn sống — trạng thái phải tính trên cái
// còn làm được. Nhưng batch đã đóng thì theo định nghĩa không còn phần nào sống,
// nên export của nó ra file rỗng: tải bảng sản xuất của một tấm vừa huỷ được một
// file chỉ có dòng tiêu đề, đúng lúc người ta cần nó nhất để đối chiếu xem tấm đó
// đã có những gì. Ở đây phần đã huỷ chính là nội dung.
func (s *BatchService) GetWithScrapHistory(batchID uint) (*models.Batch, error) {
	batch, err := s.Get(batchID)
	if err != nil {
		return nil, err
	}
	if len(batch.Items) > 0 || batch.ClosedAt == nil {
		return batch, nil
	}
	items, err := s.repo.Batch.AllBatchItemsDetailed(batch.ID)
	if err != nil {
		return nil, apperr.Internal("could not load scrapped batch items").Wrap(err)
	}
	batch.Items = items
	return batch, nil
}

// ProductionTemplateXLSX loads a batch and renders the legacy production template as
// a real .xlsx workbook. Unlike CSV, an xlsx always splits into columns cleanly in
// Excel regardless of the machine's locale/list separator, and Vietnamese headers
// need no BOM. The header row is bold on a light fill, frozen, and auto-filtered,
// with per-column widths so it is readable on open.
func (s *BatchService) ProductionTemplateXLSX(batchID uint) ([]byte, string, error) {
	batch, err := s.GetWithScrapHistory(batchID)
	if err != nil {
		return nil, "", err
	}
	grid := ProductionTemplateGrid(batch)

	f := excelize.NewFile()
	defer func() { _ = f.Close() }()
	const sheet = "Sản xuất"
	if err := f.SetSheetName("Sheet1", sheet); err != nil {
		return nil, "", apperr.Internal("could not build production workbook").Wrap(err)
	}

	for r, row := range grid {
		cell, _ := excelize.CoordinatesToCellName(1, r+1)
		cells := make([]interface{}, len(row))
		for i, v := range row {
			cells[i] = v
		}
		if err := f.SetSheetRow(sheet, cell, &cells); err != nil {
			return nil, "", apperr.Internal("could not write production rows").Wrap(err)
		}
	}

	lastCol, _ := excelize.ColumnNumberToName(len(grid[0]))
	for i, w := range productionColumnWidths[:len(grid[0])] {
		name, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetColWidth(sheet, name, name, w)
	}

	if style, err := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Color: "1F2A44"},
		Fill:      excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"E9EDF5"}},
		Alignment: &excelize.Alignment{Vertical: "center"},
	}); err == nil {
		_ = f.SetCellStyle(sheet, "A1", lastCol+"1", style)
	}
	_ = f.SetRowHeight(sheet, 1, 22)
	_ = f.SetPanes(sheet, &excelize.Panes{
		Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft",
	})
	_ = f.AutoFilter(sheet, "A1:"+lastCol+itoa(len(grid)), []excelize.AutoFilterOptions{})

	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, "", apperr.Internal("could not render production workbook").Wrap(err)
	}
	filename := "production-" + strings.ReplaceAll(batch.Code, "#", "") + ".xlsx"
	return buf.Bytes(), filename, nil
}

// BatchZipName returns the download filename for a batch asset ZIP, e.g.
// "Batch_101000.zip", derived from the batch code (# stripped).
func BatchZipName(batch *models.Batch) string {
	return "Batch_" + sanitizeZipComponent(batch.Code) + ".zip"
}

// StreamBatchAssetsZip streams a batch's asset URLs into a ZIP archive.
//
// When designOnly is true it bundles ONLY the original design files (front + back)
// into a single "Batch_<code>" folder, each named "SKU_INTERNALCODE_QUANTITY[_SIDE].EXT"
// (see designFileName) and written in SKU order — no mockup, no print/cut —
// matching the "download design" requirement. When false it keeps
// the full production bundle (design, mockup, print, cut) with the legacy flat
// naming plus a manifest, so the existing "Download ZIP" on the batch board is
// unchanged. A single broken/blocked asset URL is skipped (recorded), not fatal.
func (s *BatchService) StreamBatchAssetsZip(ctx context.Context, w io.Writer, batchID uint, designOnly bool) error {
	batch, err := s.GetWithScrapHistory(batchID)
	if err != nil {
		return err
	}

	// Closed only on the success paths below, never deferred: Close writes the
	// end-of-archive record even for an empty archive, and those 22 bytes commit a
	// 200 — the handler could then no longer turn "no file downloaded" into an
	// error, and the user saved an empty Batch_<code>.zip instead of the reason.
	zw := zip.NewWriter(w)

	// SSRF-safe client: refuses to connect to non-public IPs (see safeurl.go).
	// Asset URLs come from seller import data, so a plain client would be an SSRF sink.
	client := newSafeAssetClient(30 * time.Second)
	manifest := make([]string, 0)
	usedNames := map[string]int{}
	written := 0
	batchPrintURL, batchCutURL := batchProductionLinks(batch)
	// Design-only downloads gather every file into one "Batch_<code>" folder so the
	// designer can tell one batch's pull from another; matches BatchZipName's .zip.
	designFolder := "Batch_" + sanitizeZipComponent(batch.Code)

	if designOnly {
		// Written in SKU order so the archive matches how the extracted folder
		// sorts (see sortDesignItemsBySKU) — batch.Items is in batch-line order.
		ordered := make([]*models.OrderItem, 0, len(batch.Items))
		for _, bi := range batch.Items {
			it := bi.OrderItem
			if it == nil || itemCancelled(it.CancellationStatus) {
				continue
			}
			ordered = append(ordered, it)
		}
		sortDesignItemsBySKU(ordered)

		failed := make([]assetFailure, 0)
		for _, it := range ordered {
			for _, a := range designAssetsForItem(it) {
				entryBase := designFileBase(designFolder, it.InternalCode, it.SKUCode, it.Quantity, a.side)
				if err := writeURLToZipEntry(ctx, client, zw, a.url, entryBase, usedNames); err != nil {
					// Skip one broken design file, keep the rest — but list it in the note.
					failed = append(failed, describeAssetFailure(it, a, err))
					continue
				}
				written++
			}
		}

		if written == 0 {
			return noDesignFilesError(failed)
		}
		if err := writeZipErrorNote(zw, designFolder, failed); err != nil {
			return err
		}
		return zw.Close()
	}

	for _, bi := range batch.Items {
		it := bi.OrderItem
		if it == nil || itemCancelled(it.CancellationStatus) {
			continue
		}

		printURL, cutURL := batchPrintURL, batchCutURL
		if printURL == "" {
			printURL = it.PrintFileURL
		}
		if cutURL == "" {
			cutURL = it.CutFileURL
		}
		assets := []struct {
			url   string
			type_ string
		}{
			{it.DesignURL, "design"},
			{it.BackDesignURL, "design-back"},
			{it.MockupURL, "mockup"},
			{printURL, "print"},
			{cutURL, "cut"},
		}
		code := sanitizeZipComponent(it.InternalCode)
		if code == "" {
			code = sanitizeZipComponent(batch.Code)
		}
		for _, asset := range assets {
			if strings.TrimSpace(asset.url) == "" {
				continue
			}
			if err := writeURLToZipEntry(ctx, client, zw, asset.url, code+"-"+asset.type_, usedNames); err != nil {
				continue
			}
			manifest = append(manifest, fmt.Sprintf("%s,%s,%s", code, asset.type_, asset.url))
			written++
		}
	}

	if written == 0 {
		return apperr.Unprocessable("No assets available for batch ZIP download")
	}

	m, err := zw.Create("manifest.txt")
	if err != nil {
		return apperr.Internal("could not write ZIP manifest").Wrap(err)
	}
	if _, err := io.WriteString(m, strings.Join(manifest, "\n")); err != nil {
		return apperr.Internal("could not write ZIP manifest").Wrap(err)
	}

	return zw.Close()
}

// writeURLToZipEntry downloads one asset and writes it into the archive as
// entryBase + the extension resolved from the response (see resolveAssetExt).
// entryBase carries NO extension: the real type is only knowable after the fetch,
// and naming an opaque download link ".bin" up front is what left designers with
// files their OS would not open.
func writeURLToZipEntry(ctx context.Context, client *http.Client, zw *zip.Writer, rawURL, entryBase string, usedNames map[string]int) error {
	// A folder is never one file, and Drive answers a folder link with a web page
	// whatever it is shared as — say so without spending a fetch on it.
	if isDriveFolderLink(rawURL) {
		return assetLinkError(assetReasonDriveFolder, driveFolderMessage)
	}
	// A pasted share link points at a viewer page, not at the bytes — rewrite it
	// to the direct-download URL before fetching (see normalizeAssetURL).
	fetchURL := normalizeAssetURL(rawURL)

	// Reject non-http(s) schemes and private/loopback hosts before dialing. The
	// client's dial-time guard is the authoritative SSRF check (also covers
	// redirects + rebinding); this gives an early, clear rejection.
	u, err := validatePublicHTTPURL(fetchURL)
	if err != nil {
		return assetLinkError(assetReasonBadURL, "Link không hợp lệ — phải là link http(s) công khai").Wrap(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return apperr.Internal("could not download asset").Wrap(err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return assetLinkError(assetReasonUnreachable, "Không kết nối được tới link (hết thời gian chờ hoặc bị từ chối)").Wrap(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return assetLinkError(httpStatusReason(resp.StatusCode))
	}
	// Refuse an oversized file outright instead of silently truncating it at the
	// cap and handing over a corrupt half-file.
	if resp.ContentLength > maxAssetBytes {
		return assetLinkError(assetReasonTooLarge, "File vượt quá giới hạn 100MB")
	}

	// The ORIGINAL url is passed on: it is the one that may carry a real extension
	// (a Dropbox link keeps ".png" in its path) and the one a user must fix if the
	// fetch turns out to be a web page.
	return writeResponseToZipEntry(zw, resp, rawURL, entryBase, usedNames)
}

// writeResponseToZipEntry is the half of the download that needs no network, so
// it can be tested directly: name the entry from what came back, then stream the
// body into it.
func writeResponseToZipEntry(zw *zip.Writer, resp *http.Response, rawURL, entryBase string, usedNames map[string]int) error {
	// Peek at the first bytes so the type can be sniffed when neither the URL nor
	// the headers name it — then put them back in front of the body.
	head := make([]byte, sniffLen)
	n, err := io.ReadFull(resp.Body, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return apperr.Internal("could not read asset").Wrap(err)
	}
	head = head[:n]

	// A web page is never a design file: putting it in the ZIP is how a Drive
	// viewer page ended up masquerading as artwork. Fail the asset instead.
	if isHTMLResponse(resp.Header, head) {
		return assetLinkError(webPageReason(rawURL))
	}

	entryName := reserveZipName(usedNames, entryBase, resolveAssetExt(rawURL, resp.Header, head))
	entry, err := zw.Create(entryName)
	if err != nil {
		return apperr.Internal("could not write ZIP entry").Wrap(err)
	}

	// Cap per-asset size so a hostile/huge remote file can't exhaust resources.
	body := io.MultiReader(bytes.NewReader(head), resp.Body)
	if _, err = io.Copy(entry, io.LimitReader(body, maxAssetBytes)); err != nil {
		return apperr.Internal("could not stream asset into ZIP").Wrap(err)
	}
	return nil
}

// sniffLen is what http.DetectContentType reads at most.
const sniffLen = 512

func sanitizeZipComponent(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "#", "")
	value = strings.ReplaceAll(value, "/", "-")
	value = strings.ReplaceAll(value, " ", "_")
	return value
}

// describeSkips turns the per-item skip reasons into one readable sentence —
// "100001_3/3 (đã nằm trong một batch khác của NVL này); 100002_1/1 (đơn chưa
// được duyệt)" — so the user sees which product failed which rule instead of a
// generic refusal listing every rule at once.
func describeSkips(order []uint, reasons map[uint]string, label func(uint) string) string {
	const maxShown = 3
	parts := make([]string, 0, maxShown)
	shown := 0
	for _, id := range order {
		reason, ok := reasons[id]
		if !ok {
			continue
		}
		if shown < maxShown {
			parts = append(parts, label(id)+" ("+reason+")")
		}
		shown++
	}
	out := strings.Join(parts, "; ")
	if shown > maxShown {
		out += fmt.Sprintf(" … và %d sản phẩm khác", shown-maxShown)
	}
	return out
}
