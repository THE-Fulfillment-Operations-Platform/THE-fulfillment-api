package repositories

import (
	"testing"

	"the-fulfillment/backend/internal/models"
)

// Lọc theo nơi sản xuất trên Postgres THẬT. Chỉ chạy khi có FFM_PG_TEST_DSN (xem
// openHandoverPG): XOÁ SẠCH schema public của DB *_test cục bộ đó.
func TestSiteScopeRepoPostgres(t *testing.T) {
	db := openHandoverPG(t)
	if err := db.AutoMigrate(
		&models.Seller{}, &models.Material{}, &models.SKU{}, &models.SKUMaterial{},
		&models.Order{}, &models.OrderItem{},
		&models.Batch{}, &models.BatchItem{}, &models.BatchLink{}, &models.Note{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	checkSiteScopeRepo(t, db)
}
