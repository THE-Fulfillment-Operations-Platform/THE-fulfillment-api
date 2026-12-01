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

// The "Đơn vị gửi" boot on a REAL Postgres, at production size, as production is
// now (01/12/2026): the first version already stored THE on ~8,600 unlabelled
// orders and GKE on 1,242 GKE-labelled ones; 2 OneDrive orders stayed NULL. New
// orders without a channel arrive too. The boot must keep every stored value,
// give the unlabelled newcomers THE, and derive NOTHING from a link's host.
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

	// 1. Production as it is: schema + channels in place, v1 values stored.
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("migrate (fresh): %v", err)
	}
	for _, q := range []string{
		`INSERT INTO sellers (code, name, status, created_at, updated_at) VALUES ('S1', 'Seller', 'active', now(), now())`,
		// v1: unlabelled → THE, GKE-labelled → GKE (both derived, not explicit).
		`INSERT INTO orders (internal_code, store_order_id, seller_id, external_label_url, shipping_channel_id, order_date, daily_seq, created_at, updated_at)
		 SELECT 'N' || g, 'SO-N' || g, 1, '', (SELECT id FROM shipping_channels WHERE name = 'THE'), '2026-11-01', g, now(), '2026-11-01 08:00:00+07'
		   FROM generate_series(1, 8600) g`,
		`INSERT INTO orders (internal_code, store_order_id, seller_id, external_label_url, shipping_channel_id, order_date, daily_seq, created_at, updated_at)
		 SELECT 'G' || g, 'SO-G' || g, 1, 'https://file.gkelogistics.com/labels/' || g || '.pdf',
		        (SELECT id FROM shipping_channels WHERE name = 'GKE'), '2026-11-02', g, now(), '2026-11-01 08:00:00+07'
		   FROM generate_series(1, 1242) g`,
		`INSERT INTO orders (internal_code, store_order_id, seller_id, external_label_url, order_date, daily_seq, created_at, updated_at) VALUES
		 ('O1', 'SO-O1', 1, 'https://1drv.ms/b/s!AbC', '2026-11-03', 1, now(), '2026-11-01 08:00:00+07'),
		 ('O2', 'SO-O2', 1, 'https://1drv.ms/b/s!XyZ', '2026-11-03', 2, now(), '2026-11-01 08:00:00+07')`,
		// Newcomers without a channel: 50 unlabelled (→ THE), 3 with a GKE link (stay NULL).
		`INSERT INTO orders (internal_code, store_order_id, seller_id, external_label_url, order_date, daily_seq, created_at, updated_at)
		 SELECT 'M' || g, 'SO-M' || g, 1, CASE WHEN g % 10 = 0 THEN '   ' ELSE '' END, '2026-12-01', g, now(), '2026-11-01 08:00:00+07'
		   FROM generate_series(1, 50) g`,
		`INSERT INTO orders (internal_code, store_order_id, seller_id, external_label_url, order_date, daily_seq, created_at, updated_at)
		 SELECT 'L' || g, 'SO-L' || g, 1, 'https://file.gkelogistics.com/labels/new-' || g || '.pdf', '2026-12-01', 100 + g, now(), '2026-11-01 08:00:00+07'
		   FROM generate_series(1, 3) g`,
		// A soft-deleted order is left alone. (Every row has its order_date, as in
		// production — otherwise the unrelated one-time "STT trong ngày" backfill
		// runs and dominates the timing.)
		`INSERT INTO orders (internal_code, store_order_id, seller_id, order_date, daily_seq, created_at, updated_at, deleted_at)
		 VALUES ('D1', 'SO-D1', 1, '2026-12-01', 999, now(), now(), now())`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatalf("set up the database: %v\n%s", err, q)
		}
	}

	// 2. The deploy: the start-up migration.
	start := time.Now()
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("migrate (deploy): %v", err)
	}
	t.Logf("boot migration on 9,898 orders took %s", time.Since(start).Round(time.Millisecond))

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
	if got["THE"] != 8650 || got["GKE"] != 1242 || got["(chưa rõ)"] != 5 || len(got) != 3 {
		t.Fatalf("after deploy: %v, want THE 8650 (8600 kept + 50 new), GKE 1242 kept, chưa rõ 5 (2 OneDrive + 3 new GKE links — never by host)", got)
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
	if again := counts(); again["THE"] != 8650 || again["GKE"] != 1242 || again["(chưa rõ)"] != 5 {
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
