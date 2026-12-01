package services

import (
	"net/http"
	"sync"
	"testing"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/database"
	"the-fulfillment/backend/internal/models"
)

// Chạy trên Postgres THẬT khi có FFM_PG_TEST_DSN (cùng cổng an toàn với
// TestWarrantyPostgres: chỉ DB local tên *_test, schema bị xoá sạch), ví dụ:
//
//	FFM_PG_TEST_DSN='postgres://127.0.0.1:5432/ffm_bokhoi_test?sslmode=disable' go test ./internal/services -run TestBatchRemoveItemsPostgres -v
//
// SQLite bỏ qua FOR UPDATE (khoá cả file khi ghi), nên test song song ở
// batch_remove_items_test.go chỉ chứng minh logic đọc-lại; ở đây nhiều kết nối
// thật đua nhau trên dòng batch bị khoá: bấm đúp "Bỏ khỏi batch", hai người bỏ
// hai mã khác nhau cùng lúc, và "Đã in" ở bảng sản xuất chen vào giữa.
func TestBatchRemoveItemsPostgres(t *testing.T) {
	db := openWarrantyPG(t)
	if err := database.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(8)
	if err := db.Create(&models.Seller{Code: "S1", Name: "S1"}).Error; err != nil {
		t.Fatalf("seller: %v", err)
	}
	// Postgres có khoá ngoại thật (created_by, changed_by…): id 1 = designer,
	// id 3 = thợ sản xuất của các actor dưới.
	for _, r := range []models.Role{models.RoleDesigner, models.RoleOps, models.RoleProduction} {
		u := &models.User{Email: string(r) + "@t", PasswordHash: "x", FullName: string(r), Role: r, IsActive: true}
		if err := db.Create(u).Error; err != nil {
			t.Fatalf("user %s: %v", r, err)
		}
	}
	svc := newBatchService(db)
	batch, ids, parts := createDeleteFixture(t, db, svc, removeDesigner, 6)
	setBothLinks(t, svc, batch.ID)

	const rounds = 3
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	start := make(chan struct{})
	run := func(f func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- f()
		}()
	}
	// Bấm đúp cùng một mã: đúng một lần thắng.
	for i := 0; i < rounds; i++ {
		run(func() error {
			_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[0]].ID}})
			return err
		})
	}
	// Người thứ hai bỏ mã khác cùng lúc: phải được (khoá xếp hàng, không chặn oan).
	run(func() error {
		_, err := svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{parts[ids[1]].ID}})
		return err
	})
	close(start)
	wg.Wait()
	close(errs)
	ok, conflicts := 0, 0
	for err := range errs {
		if err == nil {
			ok++
			continue
		}
		if ae, isApp := apperr.As(err); isApp && ae.Status == http.StatusConflict {
			conflicts++
			continue
		}
		t.Fatalf("lỗi không mong đợi: %v", err)
	}
	if ok != 2 || conflicts != rounds-1 {
		t.Fatalf("want 2 lần thắng (1 bấm đúp + 1 mã khác) và %d lần 409, got ok=%d conflict=%d", rounds-1, ok, conflicts)
	}
	if n := partCount(t, db, batch.ID); n != 4 {
		t.Fatalf("batch phải còn 4 phần, got %d", n)
	}
	if n := auditCount(t, db, "BATCH_REMOVE_ITEMS"); n != 2 {
		t.Fatalf("2 dòng nhật ký, got %d", n)
	}

	// Đua với "Đã in": ai trước cũng được, nhưng mã đã bỏ không bao giờ bị in và
	// mã đã in không bao giờ bị bỏ.
	target := parts[ids[2]]
	var removeErr, printErr error
	var wg2 sync.WaitGroup
	start2 := make(chan struct{})
	wg2.Add(2)
	go func() {
		defer wg2.Done()
		<-start2
		_, removeErr = svc.RemoveItems(removeDesigner, batch.ID, RemoveBatchItemsInput{BatchItemIDs: []uint{target.ID}})
	}()
	go func() {
		defer wg2.Done()
		<-start2
		_, printErr = svc.UpdateStatus(Actor{ID: 3, Role: models.RoleProduction}, batch.ID, UpdateStatusInput{Status: string(models.StatusPrinted)})
	}()
	close(start2)
	wg2.Wait()
	if printErr != nil {
		t.Fatalf("Đã in phải chạy được: %v", printErr)
	}
	var stillThere int64
	db.Model(&models.BatchItem{}).Where("id = ?", target.ID).Count(&stillThere)
	st := itemStatuses(t, db, ids)
	switch {
	case removeErr == nil:
		if stillThere != 0 || st[ids[2]] != models.StatusPending {
			t.Fatalf("bỏ thắng: phần phải mất, sản phẩm PENDING; got part=%d status=%s", stillThere, st[ids[2]])
		}
	default:
		if stillThere != 1 || st[ids[2]] != models.StatusPrinted {
			t.Fatalf("in thắng: phần còn và đã in; got part=%d status=%s (err %v)", stillThere, st[ids[2]], removeErr)
		}
	}
	var printedPending int64
	db.Model(&models.BatchItem{}).Where("batch_id = ? AND status <> ?", batch.ID, models.StatusPrinted).Count(&printedPending)
	if printedPending != 0 {
		t.Fatalf("sau Đã in, mọi phần còn trong batch phải đã in, còn %d phần chưa", printedPending)
	}
	t.Logf("đua Đã in: bỏ mã %s", map[bool]string{true: "thắng", false: "tới sau (422)"}[removeErr == nil])
}
