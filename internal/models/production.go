package models

import (
	"math/big"
	"sort"
	"time"

	"gorm.io/gorm"
)

// Batch is a production order grouped by a single material. A combo item that
// uses several materials is split across several batches (one batch line per
// material), which is why batches are material-scoped.
type Batch struct {
	Base
	Code        string         `json:"code" gorm:"uniqueIndex;size:32;not null"`
	MaterialID  uint           `json:"material_id" gorm:"index;not null"`
	Material    Material       `json:"material,omitempty" gorm:"foreignKey:MaterialID"`
	Status      InternalStatus `json:"status" gorm:"size:20;not null;index;default:'PENDING'"`
	Priority    Priority       `json:"priority" gorm:"size:20;not null;default:'NORMAL'"`
	DueDate     *time.Time     `json:"due_date"`
	Note        string         `json:"note" gorm:"size:500"`
	CreatedByID *uint          `json:"created_by_id"` // the Designer who created the batch
	CreatedBy   *User          `json:"created_by,omitempty" gorm:"foreignKey:CreatedByID"`
	// ProductionSite: xưởng in / cắt batch này (production_site.go), "BG" mặc định
	// — cột NOT NULL DEFAULT 'BG' nên mọi batch cũ là Bắc Giang. Admin đổi bằng
	// PATCH /api/batches/production-site; tài khoản bị giới hạn chỉ thấy batch
	// cùng nơi.
	ProductionSite string `json:"production_site" gorm:"size:8;not null;default:'BG'"`

	Items []BatchItem `json:"items,omitempty" gorm:"foreignKey:BatchID"`
	Links []BatchLink `json:"links,omitempty" gorm:"foreignKey:BatchID"`

	// ClosedAt marks a production run that has nothing left to produce because
	// every piece it made was scrapped at QC. Without it such a batch sits on the
	// board forever showing zero items and whatever status it had reached — it can
	// never advance (no live parts) and never disappear. Re-making the product
	// happens in a NEW batch, so this one is simply finished.
	ClosedAt    *time.Time `json:"closed_at,omitempty" gorm:"index"`
	CloseReason string     `json:"close_reason,omitempty" gorm:"size:120"`

	// ScrappedCount is not stored: list/detail queries fill it so the UI can say
	// "0 còn lại · 1 đã huỷ" instead of showing a batch that looks empty.
	ScrappedCount int `json:"scrapped_count" gorm:"-"`
	// HandedOver is not stored: the batch list fills it. True = QC_PASSED and every
	// live part belongs to an order already handed off / shipped / delivered (the
	// "Đã bàn giao" badge). Same rule as BatchFilter.Handover = "done".
	HandedOver bool `json:"handed_over" gorm:"-"`
	// Stage là chặng suy ra, loại trừ nhau (repositories/batch_stage.go): FILES_MISSING,
	// FILES_READY, PRINTED, CUT, QC_PASSED, PACKED, HANDED_OFF, SHIPPED, DELIVERED,
	// CLOSED, NO_ITEMS. Không lưu; danh sách điền bằng một câu SELECT cho cả trang.
	Stage string `json:"stage,omitempty" gorm:"-"`
	// Deadline: batch trễ vì giữ phần của đơn quá hạn (deadline.go). Không lưu;
	// danh sách điền, nil = không trễ.
	Deadline *DeadlineInfo `json:"deadline,omitempty" gorm:"-"`
	// MaterialUnits is how many sheets of the material this batch needs:
	// ⌈Σ quantity / quota⌉ over its live parts, quota per product from the
	// (SKU, material) pair — declared, else estimated from the sizes. nil when
	// any part has no quota — the list then shows "—" instead of a number nobody
	// can vouch for. Not stored; list/detail queries fill it.
	MaterialUnits *int `json:"material_units" gorm:"-"`
	// Sellers: các seller có hàng trong batch (bỏ trùng, xếp theo tên). Không lưu;
	// danh sách/chi tiết điền bằng MỘT câu SELECT gom theo batch. Phần đã huỷ ở QC
	// và đơn seller đã huỷ không tính.
	Sellers []BatchSeller `json:"sellers" gorm:"-"`

	// One batch = one sheet of one material, flat. The parent/child ("batch
	// mẹ – con") layer of 18–24/09/2026 is gone at the customer's request
	// ("bỏ lớp mẹ đi, để nó ra một batch mới cho dễ quản lý"): its columns
	// (parent_batch_id, is_parent, sequence, child_count) still exist in the
	// database — AutoMigrate never drops one — but nothing reads or writes them;
	// database.flattenParentBatches detached the old children once.
}

// BatchSeller là tên gọn của một seller hiện cạnh batch.
type BatchSeller struct {
	ID   uint   `json:"id"`
	Code string `json:"code"`
	Name string `json:"name"`
}

func (Batch) TableName() string { return "batches" }

// FillMaterialUnits computes MaterialUnits from the batch's loaded live parts:
// ⌈Σ quantity / quota⌉ with each part's quota from its SKU and `material` (the
// batch's own). Items must be loaded with their OrderItem and its SKU (with
// the pair's declared quota when there is one — see attachPairQuotas). nil
// when any part has no quota (nothing declared and a size missing on either
// side) — the screen then shows "—" instead of a number nobody can vouch for.
// The sum is added as exact fractions: at the boundary where a sheet is
// precisely full, float rounding would turn "one sheet" into two.
func (b *Batch) FillMaterialUnits(material *Material) {
	b.MaterialUnits = nil
	sum := new(big.Rat)
	for i := range b.Items {
		it := b.Items[i].OrderItem
		if it == nil {
			return
		}
		quota := ProductionQuota(it.SKU, material)
		if quota == 0 {
			return
		}
		qty := it.Quantity
		if qty < 1 {
			qty = 1
		}
		sum.Add(sum, big.NewRat(int64(qty), int64(quota)))
	}
	// ⌈num/den⌉ in integers.
	num, den := new(big.Int).Set(sum.Num()), sum.Denom()
	num.Add(num, den).Sub(num, big.NewInt(1)).Quo(num, den)
	n := int(num.Int64())
	b.MaterialUnits = &n
}

// BatchItem is one (order item, material) production unit inside a batch. The
// unique index on (order_item_id, material_id) prevents the same item-material
// from being scheduled into two batches at once.
type BatchItem struct {
	Base
	BatchID     uint           `json:"batch_id" gorm:"index;not null"`
	Batch       *Batch         `json:"batch,omitempty" gorm:"foreignKey:BatchID"`
	OrderItemID uint           `json:"order_item_id" gorm:"index;not null;uniqueIndex:idx_item_material_attempt"`
	OrderItem   *OrderItem     `json:"order_item,omitempty" gorm:"foreignKey:OrderItemID"`
	MaterialID  uint           `json:"material_id" gorm:"index;not null;uniqueIndex:idx_item_material_attempt"`
	Material    *Material      `json:"material,omitempty" gorm:"foreignKey:MaterialID"`
	Status      InternalStatus `json:"status" gorm:"size:20;not null;index;default:'PENDING'"`

	// Attempt is which production run of this (item, material) the row is: 1 for
	// the first, 2 after a QC fail sent it back to be re-made, and so on. It is
	// part of the unique key because a product CAN legitimately be produced more
	// than once — the original schema assumed once, which is exactly why a failed
	// item could never re-enter batching.
	Attempt int `json:"attempt" gorm:"not null;default:1;uniqueIndex:idx_item_material_attempt"`

	// ScrappedAt marks a part that failed QC and was written off. The row stays in
	// its batch — that is where the defective piece was actually produced, and the
	// QC record points at it — but it no longer counts anywhere: not in the item's
	// or batch's status roll-up (else the old batch could never close), and not in
	// the "already batched" test (else the item could never be re-batched).
	ScrappedAt   *time.Time `json:"scrapped_at,omitempty" gorm:"index"`
	ScrapReason  string     `json:"scrap_reason,omitempty" gorm:"size:60"`
	ScrappedByID *uint      `json:"scrapped_by_id,omitempty"`

	// Sequence là STT của phần trong batch (1, 2, 3…), không lưu DB: màn chi
	// tiết/Excel điền qua NumberBatchItems. Cùng thứ tự với tem QR (tem in theo
	// thứ tự phần trong batch, mỗi cái một tem). 0 = không có tem/không đánh số (phần đã huỷ ghi bỏ hoặc đơn đã huỷ).
	Sequence int `json:"sequence" gorm:"-"`

	// BatchCode là mã batch người dùng thấy (batches.code, vd "#102909"), KHÔNG
	// phải batch_id (số nội bộ, vd 1909). Không lưu DB: AfterFind chép từ Batch
	// mỗi khi câu truy vấn có nạp Batch (Joins/Preload), nên mọi API trả
	// batch_items kèm batch (danh sách /api/items, chi tiết sản phẩm, chi tiết đơn)
	// đều có sẵn mà không thêm câu lệnh nào. Rỗng (và bị bỏ khỏi JSON) khi Batch
	// không được nạp — như các phần trong chính màn chi tiết batch. Trước khi có
	// trường này, màn Đơn hàng rơi về "#"+batch_id và in "#1909", trùng dáng một
	// mã batch KHÁC hẳn (#101909) (Nghĩa 23/11/2026).
	BatchCode string `json:"batch_code,omitempty" gorm:"-"`
}

// AfterFind điền BatchCode từ Batch đã nạp (xem BatchCode). GORM gọi hook này
// sau khi đã nạp xong cả Joins lẫn Preload lồng (Items.BatchItems.Batch), nên
// Batch có mặt ở đây nếu câu truy vấn có xin.
func (b *BatchItem) AfterFind(*gorm.DB) error {
	if b.Batch != nil {
		b.BatchCode = b.Batch.Code
	}
	return nil
}

// Labelled là MỘT quy tắc duy nhất cho "phần này có tem / có STT": chưa bị ghi bỏ
// VÀ dòng đơn không bị huỷ (seller huỷ / duyệt huỷ). Tem QR, bảng và Excel đều
// theo đúng quy tắc này (web in tem cho các dòng có sequence > 0).
func (b BatchItem) Labelled() bool {
	if b.Scrapped() {
		return false
	}
	oi := b.OrderItem
	return oi == nil || (oi.CancellationStatus != CancellationSeller && oi.CancellationStatus != CancellationApproved)
}

// NumberBatchItems đánh STT 1..N liên tục, theo batch_items.id tăng dần (thứ tự
// tem QR), chỉ cho phần thoả Labelled(); phần còn lại có Sequence = 0 và không
// chiếm số. Sắp xếp tại chỗ; gọi lại nhiều lần cho kết quả y hệt.
func NumberBatchItems(items []BatchItem) {
	sort.SliceStable(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	n := 0
	for i := range items {
		if !items[i].Labelled() {
			items[i].Sequence = 0
			continue
		}
		n++
		items[i].Sequence = n
	}
}

// Scrapped reports whether this production part was written off after a QC fail.
func (b BatchItem) Scrapped() bool { return b.ScrappedAt != nil }

func (BatchItem) TableName() string { return "batch_items" }

// BatchLink is a production link (print or cut) attached to a whole batch, so a
// print/cut URL is entered once per batch rather than repeated on every item's
// design. Kind distinguishes PRINT vs CUT; the partial unique index
// idx_batch_link_kind on (batch_id, kind) WHERE deleted_at IS NULL prevents
// duplicate links for the same (batch, kind) — re-adding updates the existing row
// instead of creating a second one. Modelled as a row-per-kind (not two columns on
// batches) so a batch can carry additional link groups later without a schema
// change. UpdatedByID/LinkUpdatedAt record who last set the link and when.
type BatchLink struct {
	Base
	BatchID       uint          `json:"batch_id" gorm:"not null;uniqueIndex:idx_batch_link_kind,where:deleted_at IS NULL"`
	Batch         *Batch        `json:"batch,omitempty" gorm:"foreignKey:BatchID"`
	Kind          BatchLinkKind `json:"kind" gorm:"size:10;not null;uniqueIndex:idx_batch_link_kind,where:deleted_at IS NULL"`
	URL           string        `json:"url" gorm:"size:500;not null"`
	UpdatedByID   *uint         `json:"updated_by_id"`
	UpdatedBy     *User         `json:"updated_by,omitempty" gorm:"foreignKey:UpdatedByID"`
	LinkUpdatedAt time.Time     `json:"link_updated_at"`
}

func (BatchLink) TableName() string { return "batch_links" }

// StatusHistory is an append-only audit of every status transition on an order,
// item, batch or batch item.
type StatusHistory struct {
	Base
	EntityType  EntityType `json:"entity_type" gorm:"size:20;not null;index:idx_status_hist_entity"`
	EntityID    uint       `json:"entity_id" gorm:"not null;index:idx_status_hist_entity"`
	FromStatus  string     `json:"from_status" gorm:"size:20"`
	ToStatus    string     `json:"to_status" gorm:"size:20"`
	ChangedByID *uint      `json:"changed_by_id"`
	Note        string     `json:"note" gorm:"size:255"`
}

func (StatusHistory) TableName() string { return "status_histories" }

// QCRecord is one quality-control comparison of a produced item against the
// seller's mockup. A PASS releases the item toward packing; a FAIL spawns a
// required-attention note for rework.
type QCRecord struct {
	Base
	OrderItemID uint     `json:"order_item_id" gorm:"index;not null"`
	BatchItemID *uint    `json:"batch_item_id" gorm:"index"`
	Result      QCResult `json:"result" gorm:"size:10;not null;index"`
	MockupURL   string   `json:"mockup_url" gorm:"size:500"` // snapshot of the reference compared against
	DefectCode  string   `json:"defect_code" gorm:"size:60"`
	Note        string   `json:"note" gorm:"size:500"`
	CheckedByID *uint    `json:"checked_by_id"`
}

func (QCRecord) TableName() string { return "qc_records" }
