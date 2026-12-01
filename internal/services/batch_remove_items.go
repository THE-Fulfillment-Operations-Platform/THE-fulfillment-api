package services

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// RemoveBatchItemsInput: các phần sản xuất (batch_items.id — đúng `id` của mỗi
// dòng trong bảng chi tiết batch) cần bỏ ra khỏi batch.
//
// Nhận id của PHẦN chứ không phải id sản phẩm: thứ bị bỏ là phần của NVL của
// batch này; sản phẩm combo còn phần ở batch NVL khác thì phần đó ở nguyên. Id
// phần cũng chặn được màn hình cũ: batch đã bị xoá rồi gom lại thì phần mới mang
// id mới, lệnh gửi từ màn cũ không trúng nhầm.
type RemoveBatchItemsInput struct {
	BatchItemIDs []uint `json:"batch_item_ids"`
}

// RemoveBatchItemsResult tóm tắt một lần bỏ mã để màn chi tiết báo một dòng.
type RemoveBatchItemsResult struct {
	BatchID      uint     `json:"batch_id"`
	BatchCode    string   `json:"batch_code"`
	Removed      int      `json:"removed"`
	BatchItemIDs []uint   `json:"batch_item_ids"`
	OrderItemIDs []uint   `json:"order_item_ids"`
	ItemCodes    []string `json:"item_codes"`
	// Remaining là số sản phẩm (dòng có STT) còn lại trong batch sau khi bỏ.
	Remaining int `json:"remaining"`
	// ProductionFilesStale: batch đã có link in / link cắt. Bộ file đó dựng cho
	// danh sách cũ (còn chứa mã vừa bỏ), nên UI phải nhắc nộp lại file.
	ProductionFilesStale bool   `json:"production_files_stale"`
	Warning              string `json:"warning,omitempty"`
}

// batchFilesStaleWarning là câu UI hiện khi batch đã nộp bộ file mà vẫn bỏ mã.
const batchFilesStaleWarning = "Batch đã nộp bộ file — bỏ mã xong nhớ nộp lại file cho đúng số sản phẩm."

// RemoveItems bỏ một hoặc vài sản phẩm CHƯA sản xuất ra khỏi batch và trả chúng
// về hàng chờ "Tạo batch" (anh Kiên 01/12: "batch có 2 mã lỗi file, muốn bỏ ra để
// dàn file sản xuất" — trước giờ phải xoá cả batch rồi gom lại).
//
// Đây là Delete thu nhỏ — undo một phần của lệnh gom, KHÔNG phải huỷ:
//   - cùng cửa chặn "chưa sản xuất" của Delete: header batch còn PENDING, chưa
//     đóng, và từng phần được chọn chưa bị chạm tới (BatchDeletePart.Started —
//     cùng định nghĩa với StartedPartCount). Phần đã in/cắt/QC là hàng thật, việc
//     của trạm QC ("QC không đạt → Làm lại"), không phải của lệnh này;
//   - phần bị xoá THẬT như Delete (HardDeletePendingBatchItems), không có
//     rework_count, không ghi bỏ, không ghi chú — chưa có tấm nào được in;
//   - link in/cắt của batch được gỡ khỏi đúng các sản phẩm bị bỏ (chỉ chỗ còn là
//     link của batch này), như QC fail lẻ — nếu không batch sau của sản phẩm sẽ
//     được export ra bằng file của batch này qua nhánh dự phòng;
//   - link của batch GIỮ NGUYÊN: batch vẫn sống với các mã còn lại; kết quả mang
//     cờ ProductionFilesStale để UI nhắc nộp lại bộ file.
//
// Không bỏ hết: còn lại 0 sản phẩm thì từ chối và chỉ sang "Xoá batch". Batch
// rỗng là thứ #6380 đã dọn khỏi danh sách; xoá batch có cửa chặn, nhật ký và
// cách gỡ link riêng của nó — một lệnh tự biến thành xoá batch sẽ là con đường
// thứ hai làm cùng một việc, khác nhật ký, khác hộp xác nhận.
//
// STT không lưu ở đâu cả (models.NumberBatchItems đánh lại mỗi lần đọc) nên tự
// liền mạch sau khi bỏ; tem QR đã in thì STT các dòng sau mã bị bỏ lệch đi.
//
// Khoá như Scrap: dòng batch trước (xếp hàng với đổi trạng thái, nộp link, huỷ),
// rồi các dòng order_items của sản phẩm bị bỏ, rồi đọc lại.
func (s *BatchService) RemoveItems(actor Actor, batchID uint, in RemoveBatchItemsInput) (*RemoveBatchItemsResult, error) {
	// Route đã chặn theo quyền "Thao tác" màn Batch (cùng quyền Xoá batch); kiểm
	// lại ở đây để gọi thẳng service cũng không lách được.
	if !actor.Can(models.Manage(models.FeatBatches)) {
		return nil, apperr.Forbidden("Tài khoản chưa được cấp quyền thao tác màn Batch — không bỏ sản phẩm khỏi batch được.")
	}
	ids := dedupeIDs(in.BatchItemIDs)
	if len(ids) == 0 {
		return nil, apperr.BadRequest("Chưa chọn sản phẩm nào để bỏ khỏi batch.")
	}
	batch, err := s.repo.Batch.FindLite(batchID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperr.NotFound("Batch not found")
		}
		return nil, apperr.Internal("lookup failed").Wrap(err)
	}

	var (
		result  = &RemoveBatchItemsResult{BatchID: batch.ID, BatchCode: batch.Code}
		removed []repositories.BatchDeletePart
		itemIDs []uint
		links   []models.BatchLink
	)
	err = s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)

		locked, err := txRepo.Batch.FindLiteManyForUpdate([]uint{batch.ID})
		if err != nil {
			return err
		}
		if len(locked) == 0 {
			return apperr.NotFound("Batch not found")
		}
		b := locked[0]
		if b.ClosedAt != nil {
			return apperr.Unprocessable("Batch " + b.Code + " đã đóng — được giữ làm lịch sử sản xuất, không bỏ mã được nữa.")
		}
		if b.Status != models.StatusPending {
			return apperr.Unprocessable("Batch " + b.Code + " đã vào sản xuất (đang ở '" + statusLabelVN(b.Status) +
				"') — không bỏ mã khỏi batch được nữa. Hàng lỗi xử lý ở trạm QC: 'QC không đạt → Làm lại'.")
		}

		// Đọc một lượt để biết đụng tới sản phẩm nào, khoá các sản phẩm đó, rồi đọc
		// lại — giữa hai lần đọc không ai đẩy được phần nào của chúng đi.
		probe, err := txRepo.Batch.PartsForDelete([]uint{b.ID})
		if err != nil {
			return err
		}
		want := make(map[uint]bool, len(ids))
		for _, id := range ids {
			want[id] = true
		}
		var lockIDs []uint
		for _, p := range probe {
			if want[p.ID] {
				lockIDs = append(lockIDs, p.OrderItemID)
			}
		}
		if err := txRepo.OrderItem.LockForUpdate(lockIDs); err != nil {
			return apperr.Internal("Không khoá được sản phẩm để bỏ khỏi batch").Wrap(err)
		}
		parts, err := txRepo.Batch.PartsForDelete([]uint{b.ID})
		if err != nil {
			return err
		}

		byID := make(map[uint]repositories.BatchDeletePart, len(parts))
		for _, p := range parts {
			byID[p.ID] = p
		}
		var missing, produced []string
		for _, id := range ids {
			p, ok := byID[id]
			if !ok || itemCancelled(p.CancellationStatus) {
				// Không còn trong batch (đã bị bỏ/xoá ở màn khác) hoặc dòng đơn đã huỷ
				// — dòng đã huỷ không hiện ở bảng chi tiết nên không phải thứ người
				// dùng vừa chọn.
				label := fmt.Sprintf("#%d", id)
				if ok && p.ItemCode != "" {
					label = p.ItemCode
				}
				missing = append(missing, label)
				continue
			}
			if p.Started() {
				what := "đang ở '" + statusLabelVN(p.Status) + "'"
				if p.Scrapped {
					what = "đã huỷ ở QC"
				}
				produced = append(produced, p.ItemCode+" ("+what+")")
				continue
			}
			removed = append(removed, p)
		}
		if len(produced) > 0 {
			return apperr.Unprocessable("Không bỏ được sản phẩm đã sản xuất: " + listShort(produced) +
				". Hàng đã làm ra mà lỗi thì xử lý ở trạm QC: 'QC không đạt → Làm lại'.")
		}
		if len(missing) > 0 {
			return apperr.Conflict("Sản phẩm không còn trong batch " + b.Code + " (đã bị bỏ ra, đã huỷ, hoặc batch vừa đổi): " +
				listShort(missing) + " — tải lại trang rồi chọn lại.")
		}

		// Còn lại bao nhiêu sản phẩm ĐANG HIỆN ở bảng chi tiết (có STT): phần chưa
		// ghi bỏ của dòng đơn chưa huỷ. Hết sạch thì đây là xoá batch.
		remaining := 0
		for _, p := range parts {
			if !want[p.ID] && !p.Scrapped && !itemCancelled(p.CancellationStatus) {
				remaining++
			}
		}
		if remaining == 0 {
			return apperr.Unprocessable("Bỏ hết sản phẩm thì batch " + b.Code + " rỗng — dùng 'Xoá batch' để xoá cả batch " +
				"và trả mọi sản phẩm về Tạo batch.")
		}
		result.Remaining = remaining

		partIDs := make([]uint, 0, len(removed))
		seen := map[uint]bool{}
		for _, p := range removed {
			partIDs = append(partIDs, p.ID)
			if !seen[p.OrderItemID] {
				seen[p.OrderItemID] = true
				itemIDs = append(itemIDs, p.OrderItemID)
			}
		}

		// Gỡ link của batch khỏi sản phẩm TRƯỚC khi phần biến mất — chỉ chỗ cột vẫn
		// đang là link của batch này (sản phẩm combo có thể đang mang link của
		// batch NVL kia).
		links, err = txRepo.Batch.LinksForBatch(b.ID)
		if err != nil {
			return err
		}
		if err := unstampProductionFiles(txRepo, []uint{b.ID}, itemIDs); err != nil {
			return err
		}

		n, err := txRepo.Batch.HardDeletePendingBatchItems(b.ID, partIDs)
		if err != nil {
			return err
		}
		if int(n) != len(partIDs) {
			return apperr.Conflict("Batch " + b.Code + " vừa thay đổi ở nơi khác — tải lại trang rồi thử lại.")
		}

		// Lịch sử phần là append-only: dòng "added to batch" của phần đã có, thêm
		// dòng "bỏ khỏi batch" cho đủ hai đầu (phần đã xoá thật, như Delete).
		history := make([]models.StatusHistory, 0, len(removed))
		for _, p := range removed {
			history = append(history, models.StatusHistory{
				EntityType: models.EntityBatchItem, EntityID: p.ID,
				FromStatus: string(p.Status), ToStatus: "REMOVED",
				ChangedByID: actor.IDPtr(), Note: "bỏ khỏi batch " + b.Code,
			})
		}
		if err := txRepo.Status.CreateBulk(history); err != nil {
			return err
		}

		// Header theo các phần còn lại, trong cùng transaction. Batch phẳng (một tấm
		// một batch, lớp mẹ/con đã bỏ 24/09) nên không có batch mẹ nào để roll-up;
		// batch NVL khác của sản phẩm combo không mất phần nào nên không đổi.
		return recomputeBatchStatuses(txRepo, []uint{b.ID}, actor)
	})
	if err != nil {
		if ae, ok := apperr.As(err); ok {
			return nil, ae
		}
		return nil, apperr.Internal("Không bỏ được sản phẩm khỏi batch").Wrap(err)
	}

	// Sản phẩm mất phần của NVL này: tụt về trạng thái của các phần còn lại
	// (thường là PENDING) và hiện lại ở Tạo batch của NVL này.
	_, _ = recomputeOrderItemStatuses(s.repo, itemIDs, actor)

	for _, p := range removed {
		result.BatchItemIDs = append(result.BatchItemIDs, p.ID)
		result.ItemCodes = append(result.ItemCodes, p.ItemCode)
	}
	result.OrderItemIDs = itemIDs
	result.Removed = len(removed)
	if len(links) > 0 {
		result.ProductionFilesStale = true
		result.Warning = batchFilesStaleWarning
	}

	linkMeta := make([]models.JSONMap, 0, len(links))
	for _, l := range links {
		linkMeta = append(linkMeta, models.JSONMap{"kind": string(l.Kind), "url": l.URL})
	}
	s.audit.Log(actor, "BATCH_REMOVE_ITEMS", "batch", &batch.ID,
		fmt.Sprintf("Bỏ %d sản phẩm khỏi batch %s: %s", result.Removed, batch.Code, strings.Join(result.ItemCodes, ", ")),
		models.JSONMap{
			"batch_code":             batch.Code,
			"item_codes":             result.ItemCodes,
			"released_item_ids":      itemIDs,
			"parts":                  removed,
			"remaining":              result.Remaining,
			"links":                  linkMeta,
			"production_files_stale": result.ProductionFilesStale,
		})
	return result, nil
}

// statusLabelVN là nhãn tiếng Việt của chặng sản xuất cho câu báo lỗi.
func statusLabelVN(st models.InternalStatus) string {
	switch st {
	case models.StatusPending:
		return "Chờ sản xuất"
	case models.StatusPrinted:
		return "Đã in"
	case models.StatusCut:
		return "Đã cắt"
	case models.StatusQCPassed:
		return "Đã QC"
	}
	return string(st)
}

// listShort nối tối đa 5 mục rồi "… và N mục khác", để câu báo lỗi còn đọc được.
func listShort(items []string) string {
	const maxShown = 5
	if len(items) <= maxShown {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:maxShown], ", ") + fmt.Sprintf(" … và %d mã khác", len(items)-maxShown)
}
