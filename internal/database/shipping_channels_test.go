package database

import (
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

func newChannelDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	if err := db.AutoMigrate(&models.ShippingChannel{}, &models.Order{}, &models.DataMigration{}); err != nil {
		t.Fatal(err)
	}
	if err := ensureShippingChannelSchema(db); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return db
}

func channelByName(t *testing.T, db *gorm.DB, name string) models.ShippingChannel {
	t.Helper()
	var c models.ShippingChannel
	if err := db.Where("name = ?", name).First(&c).Error; err != nil {
		t.Fatalf("channel %s: %v", name, err)
	}
	return c
}

// THE (default no-label) and GKE (gkelogistics.com) are created once; a second
// boot, or one after somebody renamed GKE, creates nothing.
func TestSeedShippingChannels_Once(t *testing.T) {
	db := newChannelDB(t)
	if err := seedShippingChannels(db); err != nil {
		t.Fatalf("seed: %v", err)
	}
	the, gke := channelByName(t, db, "THE"), channelByName(t, db, "GKE")
	if !the.IsDefaultNoLabel || !the.IsActive || gke.IsDefaultNoLabel || len(gke.Domains) != 1 || gke.Domains[0] != "gkelogistics.com" {
		t.Fatalf("seeded THE=%+v GKE=%+v", the, gke)
	}
	if err := db.Model(&gke).Update("name", "GKE Logistics").Error; err != nil {
		t.Fatal(err)
	}
	if err := seedShippingChannels(db); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	var n int64
	db.Model(&models.ShippingChannel{}).Count(&n)
	if n != 2 {
		t.Fatalf("%d channels after a second boot, want 2 (no GKE re-created)", n)
	}
}

// A channel already named "the" (any case) is not duplicated, and is not made
// the default when another live channel already is.
func TestSeedShippingChannels_RespectsExisting(t *testing.T) {
	db := newChannelDB(t)
	pre := models.ShippingChannel{Name: "Bưu điện", Color: "green", IsDefaultNoLabel: true, IsActive: true}
	if err := db.Create(&pre).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ShippingChannel{Name: "the", Color: "blue", IsActive: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := seedShippingChannels(db); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var rows []models.ShippingChannel
	db.Order("id").Find(&rows)
	if len(rows) != 3 || rows[2].Name != "GKE" {
		t.Fatalf("channels = %+v, want Bưu điện, the, GKE", rows)
	}
	var defaults int64
	db.Model(&models.ShippingChannel{}).Where("is_default_no_label = ?", true).Count(&defaults)
	if defaults != 1 {
		t.Fatalf("%d defaults, want exactly 1", defaults)
	}
}

// The indexes the service relies on: one name per live channel whatever its
// case, and a single no-label default.
func TestShippingChannelSchema_UniqueNameAndDefault(t *testing.T) {
	db := newChannelDB(t)
	if err := seedShippingChannels(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ShippingChannel{Name: "gke", Color: "teal", IsActive: true}).Error; err == nil {
		t.Error("a second live channel named gke was accepted")
	}
	if err := db.Create(&models.ShippingChannel{Name: "Other", Color: "teal", IsActive: true, IsDefaultNoLabel: true}).Error; err == nil {
		t.Error("a second no-label default was accepted")
	}
	// A deleted channel frees its name.
	gke := channelByName(t, db, "GKE")
	if err := db.Delete(&gke).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ShippingChannel{Name: "GKE", Color: "teal", IsActive: true}).Error; err != nil {
		t.Errorf("name of a deleted channel not reusable: %v", err)
	}
}

// The start-up backfill (01/12/2026): only an unlabelled order without a channel
// gets the default (THE). A labelled one stays NULL — never derived from its
// link's host, whatever the host — and nothing stated / already set / deleted
// is touched, nor its updated_at. A second run changes nothing.
func TestBackfillShippingChannels_Idempotent(t *testing.T) {
	db := newChannelDB(t)
	if err := seedShippingChannels(db); err != nil {
		t.Fatal(err)
	}
	the, gke := channelByName(t, db, "THE"), channelByName(t, db, "GKE")
	stamp := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	mk := func(code, label string, channel *uint, explicit bool) *models.Order {
		o := &models.Order{InternalCode: code, StoreOrderID: "S-" + code, SellerID: 1,
			ExternalLabelURL: label, ShippingChannelID: channel, ShippingChannelExplicit: explicit}
		if err := db.Create(o).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(o).UpdateColumn("updated_at", stamp).Error; err != nil {
			t.Fatal(err)
		}
		return o
	}
	noLabel := mk("1", "", nil, false)
	blank := mk("2", "   ", nil, false)
	gkeA := mk("3", "https://file.gkelogistics.com/labels/A.pdf", nil, false)
	gkeB := mk("4", "https://gkelogistics.com/B.pdf", nil, false)
	oneDrive := mk("5", "https://1drv.ms/b/s!AbC", nil, false)
	stated := mk("6", "https://file.gkelogistics.com/labels/C.pdf", &the.ID, true) // someone chose THE
	statedNone := mk("7", "https://1drv.ms/b/s!XyZ", nil, true)                    // explicit flag, no channel: left alone
	alreadySet := mk("8", "", &gke.ID, false)
	deleted := mk("9", "", nil, false)
	if err := db.Delete(deleted).Error; err != nil {
		t.Fatal(err)
	}

	res, err := repositories.BackfillShippingChannels(db)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if res.NoLabel != 2 || res.Unknown != 3 {
		t.Fatalf("first run = %+v, want 2 no-label → THE, 3 labelled left unknown", res)
	}
	get := func(o *models.Order) models.Order {
		var got models.Order
		if err := db.Unscoped().First(&got, o.ID).Error; err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := map[*models.Order]*uint{
		noLabel: &the.ID, blank: &the.ID, gkeA: nil, gkeB: nil, oneDrive: nil,
		stated: &the.ID, statedNone: nil, alreadySet: &gke.ID, deleted: nil,
	}
	for o, w := range want {
		got := get(o)
		if (w == nil) != (got.ShippingChannelID == nil) || (w != nil && *w != *got.ShippingChannelID) {
			t.Errorf("order %s: channel %v, want %v", o.InternalCode, got.ShippingChannelID, w)
		}
		if !got.UpdatedAt.Equal(stamp) {
			t.Errorf("order %s: updated_at moved to %v — a backfill is not an edit", o.InternalCode, got.UpdatedAt)
		}
	}
	if got := get(stated); !got.ShippingChannelExplicit {
		t.Error("explicit flag lost on the stated order")
	}

	res, err = repositories.BackfillShippingChannels(db)
	if err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if res.NoLabel != 0 || res.Unknown != 3 {
		t.Fatalf("second run = %+v, want nothing written (3 still unknown)", res)
	}

	// The wrapper the boot calls is the same thing, quiet when there is nothing.
	if err := backfillShippingChannels(db); err != nil {
		t.Fatal(err)
	}
}
