package repositories

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// Đo danh sách sản phẩm (màn Đơn hàng) trên một Postgres cục bộ đã có dữ liệu,
// trên CÙNG MỘT kết nối, bỏ 8 lần đầu (câu dựng sẵn chuyển sang kế hoạch chung
// từ lần chạy thứ 6), lấy trung vị của 9 lần sau. Chỉ ĐỌC. Chỉ chạy khi có
// FFM_PERF_DSN, ví dụ:
//
//	FFM_PERF_DSN='host=/tmp port=55432 user=ffm dbname=ffm_perf sslmode=disable' \
//	FFM_PERF_PREPARE=1 go test ./internal/repositories -run ItemListPlanCachePerf -v
//
// FFM_PERF_PREPARE=1 (mặc định) bật gorm PrepareStmt như database.Connect; =0 tắt.
// Tham số chế độ chạy câu lệnh đặt ngay trong DSN, ví dụ
// `default_query_exec_mode=simple_protocol` hoặc `options='-c plan_cache_mode=force_custom_plan'`.
// Từ chối DB không phải máy này hoặc tên DB không có "perf".
func TestItemListPlanCachePerf(t *testing.T) {
	dsn := os.Getenv("FFM_PERF_DSN")
	if dsn == "" {
		t.Skip("FFM_PERF_DSN không đặt — bỏ qua phép đo")
	}
	if !strings.Contains(dsn, "perf") || strings.Contains(dsn, "supabase") {
		t.Fatalf("từ chối: chỉ DB cục bộ có tên chứa 'perf'")
	}
	if !localPerfDSN(dsn) {
		t.Skip("FFM_PERF_DSN không trỏ vào socket / localhost — bỏ qua")
	}
	prepare := os.Getenv("FFM_PERF_PREPARE") != "0"
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent), PrepareStmt: prepare})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1) // mọi lần chạy trên cùng một kết nối
	repo := &OrderItemRepository{db: db}

	now := time.Now()
	cases := []struct {
		name string
		f    ItemFilter
	}{
		{"no-filter", ItemFilter{Page: Page{Page: 1, PageSize: 20}}},
		{"date-wide-400d", ItemFilter{Page: Page{Page: 1, PageSize: 20}, DateFrom: tp(now.AddDate(0, 0, -400)), DateBefore: tp(now.AddDate(0, 0, 1))}},
		{"date-narrow-7d", ItemFilter{Page: Page{Page: 1, PageSize: 20}, DateFrom: tp(now.AddDate(0, 0, -7)), DateBefore: tp(now.AddDate(0, 0, 1))}},
	}
	var mode string
	db.Raw("SHOW plan_cache_mode").Scan(&mode)
	fmt.Printf("prepareStmt=%v plan_cache_mode=%s\n", prepare, mode)
	for _, c := range cases {
		c.f.WithSeller, c.f.WithFilesReady = true, true
		var total int64
		for i := 0; i < 8; i++ {
			if _, total, err = repo.List(c.f); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
		var ds []time.Duration
		for i := 0; i < 9; i++ {
			st := time.Now()
			if _, _, err = repo.List(c.f); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			ds = append(ds, time.Since(st))
		}
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		fmt.Printf("%-16s median %7.1f ms  min %7.1f  max %7.1f  (tổng %d)\n", c.name, ms(ds[4]), ms(ds[0]), ms(ds[8]), total)
	}
	var gen int64
	db.Raw("SELECT coalesce(sum(generic_plans),0) FROM pg_prepared_statements").Scan(&gen)
	fmt.Printf("pg_prepared_statements: tổng lần dùng kế hoạch chung = %d\n", gen)
}

// localPerfDSN: host là socket (bắt đầu bằng /) hoặc localhost / 127.0.0.1 / ::1.
func localPerfDSN(dsn string) bool {
	for _, f := range strings.Fields(dsn) {
		if v, ok := strings.CutPrefix(f, "host="); ok {
			return strings.HasPrefix(v, "/") || v == "localhost" || v == "127.0.0.1" || v == "::1"
		}
	}
	return false
}

func tp(t time.Time) *time.Time  { return &t }
func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
