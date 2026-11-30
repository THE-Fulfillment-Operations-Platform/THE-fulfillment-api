package database

import (
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"the-fulfillment/backend/internal/models"
)

// The "Đơn vị gửi" deploy on a REAL Postgres, at production size (30/11/2026:
// ~8,600 orders without an outside label, 1,242 GKE links, 2 OneDrive links).
// Runs only with FFM_PG_TEST_DSN, e.g.
//
//	FFM_PG_TEST_DSN='postgres://ffm@127.0.0.1:55432/ffm_test?sslmode=disable' go test ./internal/database -run TestShippingChannelsPostgres -v
//
// It WIPES the public schema of that database, so it refuses anything but a
// local host and a database name ending in "_test" (same guard as the warranty
// Postgres test).
func TestShippingChannelsPostgres(t *testing.T) {
	dsn := os.Getenv("FFM_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("FFM_PG_TEST_DSN không đặt — bỏ qua test Postgres")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("DSN: %v", err)
	}
	host := u.Hostname()
	if (host != "127.0.0.1" && host != "localhost" && host != "::1") || !strings.HasSuffix(strings.TrimPrefix(u.Path, "/"), "_test") {
		t.Fatalf("từ chối chạy: chỉ DB local có tên *_test (host=%q db=%q)", host, u.Path)
	}
	// PrepareStmt as in database.Connect: every migration statement must pass the
	// extended protocol production uses.
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent), PrepareStmt: true})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Two statements: PrepareStmt (as in production) refuses a multi-command Exec.
	for _, q := range []string{"DROP SCHEMA public CASCADE", "CREATE SCHEMA public"} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatalf("reset schema: %v", err)
		}
	}

	// 1. A database as it is before this deploy: today's schema minus everything
	//    "Đơn vị gửi" added, holding production-sized data.
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("migrate (fresh): %v", err)
	}
	for _, q := range []string{
		`ALTER TABLE orders DROP CONSTRAINT fk_orders_shipping_channel`,
		`ALTER TABLE orders DROP COLUMN shipping_channel_id, DROP COLUMN shipping_channel_explicit`,
		`DROP TABLE shipping_channels`,
		`DELETE FROM data_migrations WHERE name = '2026-11-30-shipping-channels-seed'`,
		`INSERT INTO sellers (code, name, status, created_at, updated_at) VALUES ('S1', 'Seller', 'active', now(), now())`,
		`INSERT INTO orders (internal_code, store_order_id, seller_id, external_label_url, created_at, updated_at)
		 SELECT 'N' || g, 'SO-N' || g, 1, CASE WHEN g % 10 = 0 THEN '   ' ELSE '' END, now(), '2026-11-01 08:00:00+07'
		   FROM generate_series(1, 8600) g`,
		`INSERT INTO orders (internal_code, store_order_id, seller_id, external_label_url, created_at, updated_at)
		 SELECT 'G' || g, 'SO-G' || g, 1, 'https://file.gkelogistics.com/labels/' || g || '.pdf', now(), '2026-11-01 08:00:00+07'
		   FROM generate_series(1, 1242) g`,
		`INSERT INTO orders (internal_code, store_order_id, seller_id, external_label_url, created_at, updated_at) VALUES
		 ('O1', 'SO-O1', 1, 'https://1drv.ms/b/s!AbC', now(), '2026-11-01 08:00:00+07'),
		 ('O2', 'SO-O2', 1, 'https://1drv.ms/b/s!XyZ', now(), '2026-11-01 08:00:00+07')`,
		// A soft-deleted order is left alone.
		`INSERT INTO orders (internal_code, store_order_id, seller_id, created_at, updated_at, deleted_at)
		 VALUES ('D1', 'SO-D1', 1, now(), now(), now())`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatalf("set up the pre-deploy database: %v\n%s", err, q)
		}
	}

	// 2. The deploy: the start-up migration.
	start := time.Now()
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("migrate (deploy): %v", err)
	}
	t.Logf("deploy migration on 9,845 orders took %s", time.Since(start).Round(time.Millisecond))

	var fk int64
	db.Raw(`SELECT COUNT(*) FROM pg_constraint WHERE conname = 'fk_orders_shipping_channel'`).Scan(&fk)
	if fk != 1 {
		t.Fatal("foreign key fk_orders_shipping_channel missing")
	}
	var idx []string
	db.Raw(`SELECT indexname FROM pg_indexes WHERE indexname IN
		('uniq_shipping_channels_name', 'uniq_shipping_channels_default', 'idx_orders_shipping_channel_id') ORDER BY 1`).Scan(&idx)
	if len(idx) != 3 {
		t.Fatalf("indexes = %v", idx)
	}
	var chans []models.ShippingChannel
	db.Order("sort_order").Find(&chans)
	if len(chans) != 2 || chans[0].Name != "THE" || !chans[0].IsDefaultNoLabel || chans[1].Name != "GKE" ||
		len(chans[1].Domains) != 1 || chans[1].Domains[0] != "gkelogistics.com" {
		t.Fatalf("seeded = %+v", chans)
	}
	counts := func() map[string]int64 {
		var rows []struct {
			Name string
			N    int64
		}
		db.Raw(`SELECT COALESCE(c.name, '(chưa rõ)') AS name, COUNT(*) AS n
			  FROM orders o LEFT JOIN shipping_channels c ON c.id = o.shipping_channel_id
			 WHERE o.deleted_at IS NULL GROUP BY 1`).Scan(&rows)
		out := map[string]int64{}
		for _, r := range rows {
			out[r.Name] = r.N
		}
		return out
	}
	got := counts()
	if got["THE"] != 8600 || got["GKE"] != 1242 || got["(chưa rõ)"] != 2 || len(got) != 3 {
		t.Fatalf("after deploy: %v, want THE 8600, GKE 1242, chưa rõ 2", got)
	}
	var moved, explicit, deletedSet int64
	db.Raw(`SELECT COUNT(*) FROM orders WHERE updated_at <> '2026-11-01 08:00:00+07' AND deleted_at IS NULL`).Scan(&moved)
	db.Raw(`SELECT COUNT(*) FROM orders WHERE shipping_channel_explicit`).Scan(&explicit)
	db.Raw(`SELECT COUNT(*) FROM orders WHERE deleted_at IS NOT NULL AND shipping_channel_id IS NOT NULL`).Scan(&deletedSet)
	if moved != 0 || explicit != 0 || deletedSet != 0 {
		t.Fatalf("updated_at moved on %d, explicit on %d, deleted orders given a channel %d — all must be 0", moved, explicit, deletedSet)
	}

	// 3. The next boot: nothing to do, nothing written.
	start = time.Now()
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("migrate (second boot): %v", err)
	}
	t.Logf("second boot took %s", time.Since(start).Round(time.Millisecond))
	if again := counts(); again["THE"] != 8600 || again["GKE"] != 1242 || again["(chưa rõ)"] != 2 {
		t.Fatalf("second boot changed: %v", again)
	}
	var n int64
	db.Model(&models.ShippingChannel{}).Count(&n)
	if n != 2 {
		t.Fatalf("%d channels after a second boot", n)
	}

	// 4. The foreign key holds.
	if err := db.Exec(`UPDATE orders SET shipping_channel_id = 999999 WHERE internal_code = 'O1'`).Error; err == nil {
		t.Fatal("an order accepted a channel id that does not exist")
	}
}
