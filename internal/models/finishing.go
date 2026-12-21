package models

import "time"

// FinishingTransfer ghi một lần "chuyển sang hoàn thiện" (anh Kiên 21/12/2026):
// người ở khu cắt bê sản phẩm đã cắt sang khu hoàn thiện và quét tem để ghi lại
// ai chuyển, lúc nào. Một dòng cho mỗi (sản phẩm, lần sản xuất): sản phẩm QC fail
// rồi làm lại (Attempt tăng) phải được chuyển lại — lần chuyển cũ vẫn giữ làm lịch
// sử. Bảng chỉ thêm, không sửa gì bảng cũ: gỡ tính năng = bỏ code, bảng để nguyên
// hoặc DROP TABLE finishing_transfers.
type FinishingTransfer struct {
	ID          uint `json:"id" gorm:"primaryKey"`
	OrderItemID uint `json:"order_item_id" gorm:"not null;index;uniqueIndex:uniq_finishing_item_attempt"`
	OrderID     uint `json:"order_id" gorm:"not null;index"`
	// Attempt: lần sản xuất lớn nhất trong các phần còn sống của sản phẩm lúc quét.
	Attempt int `json:"attempt" gorm:"not null;default:1;uniqueIndex:uniq_finishing_item_attempt"`
	// ProductionSite: nơi sản xuất của các phần lúc quét (BG / HN), để lọc theo xưởng.
	ProductionSite  string    `json:"production_site" gorm:"size:8;not null;default:'';index"`
	TransferredByID *uint     `json:"transferred_by_id"`
	TransferredAt   time.Time `json:"transferred_at" gorm:"not null;index"`
}

func (FinishingTransfer) TableName() string { return "finishing_transfers" }
