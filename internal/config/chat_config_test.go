package config

import "testing"

// File chat (anh Kiên 03/12): mặc định 100 MB/file và tự xoá sau 4 ngày;
// CHAT_FILE_RETENTION_DAYS=0 tắt tự xoá, số âm coi như 0; cỡ file <= 0 về 100.
func TestLoad_ChatFileDefaults(t *testing.T) {
	cases := []struct {
		maxMB, days      string
		wantMB, wantDays int
	}{
		{"", "", 100, 4},
		{"50", "0", 50, 0},
		{"0", "-3", 100, 0},
		{"200", "7", 200, 7},
	}
	for _, c := range cases {
		t.Setenv("CHAT_FILE_MAX_MB", c.maxMB)
		t.Setenv("CHAT_FILE_RETENTION_DAYS", c.days)
		cfg := Load()
		if cfg.ChatFileMaxMB != c.wantMB || cfg.ChatFileRetentionDays != c.wantDays {
			t.Fatalf("MAX_MB=%q DAYS=%q → %d MB, %d ngày; want %d MB, %d ngày",
				c.maxMB, c.days, cfg.ChatFileMaxMB, cfg.ChatFileRetentionDays, c.wantMB, c.wantDays)
		}
	}
}
