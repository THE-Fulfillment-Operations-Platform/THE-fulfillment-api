package models

import "testing"

func chID(id uint) *uint { return &id }

func testChannels() []ShippingChannel {
	return []ShippingChannel{
		{Base: Base{ID: 1}, Name: "THE", IsDefaultNoLabel: true, IsActive: true, SortOrder: 10},
		{Base: Base{ID: 2}, Name: "GKE", Domains: DomainList{"gkelogistics.com"}, IsActive: true, SortOrder: 20},
		{Base: Base{ID: 3}, Name: "Cũ", Domains: DomainList{"old-forwarder.com"}, IsActive: false, SortOrder: 30},
	}
}

// The rule, case by case: (a) stated → it; (b) no label → THE; (c) host match →
// that channel; (d) anything else → nil ("Chưa rõ").
func TestResolveShippingChannel(t *testing.T) {
	chs := testChannels()
	cases := []struct {
		name         string
		explicit     *uint
		label        string
		wantID       uint // 0 = nil
		wantExplicit bool
	}{
		{"stated wins over label", chID(1), "https://file.gkelogistics.com/a.pdf", 1, true},
		{"stated without label", chID(2), "", 2, true},
		{"no label → default", nil, "", 1, false},
		{"blank label → default", nil, "   ", 1, false},
		{"subdomain matches", nil, "https://file.gkelogistics.com/labels/A.pdf", 2, false},
		{"apex matches", nil, "https://gkelogistics.com/A.pdf", 2, false},
		{"host case + port + trailing dot", nil, "HTTPS://File.GKELogistics.COM.:8443/A.pdf", 2, false},
		{"lookalike prefix does not match", nil, "https://evilgkelogistics.com/A.pdf", 0, false},
		{"domain in the path does not match", nil, "https://evil.com/file.gkelogistics.com/A.pdf", 0, false},
		{"domain as a prefix of the host does not match", nil, "https://gkelogistics.com.evil.com/A.pdf", 0, false},
		{"OneDrive is unknown", nil, "https://1drv.ms/b/s!AbCdEf", 0, false},
		{"inactive channel never auto-matches", nil, "https://x.old-forwarder.com/a.pdf", 0, false},
		{"unparseable link is unknown", nil, "::not a url", 0, false},
	}
	for _, tc := range cases {
		id, explicit := ResolveShippingChannel(chs, tc.explicit, tc.label)
		switch {
		case tc.wantID == 0 && id != nil:
			t.Errorf("%s: got channel %d, want none", tc.name, *id)
		case tc.wantID != 0 && (id == nil || *id != tc.wantID):
			t.Errorf("%s: got %v, want %d", tc.name, id, tc.wantID)
		}
		if explicit != tc.wantExplicit {
			t.Errorf("%s: explicit = %v, want %v", tc.name, explicit, tc.wantExplicit)
		}
	}
	// No default configured: a no-label order has no channel rather than a guess.
	if id, _ := ResolveShippingChannel(chs[1:], nil, ""); id != nil {
		t.Errorf("no default: got %d, want nil", *id)
	}
}

// Two channels claiming hosts of one label: the most specific domain decides.
func TestChannelForLabelHost_MostSpecificDomainWins(t *testing.T) {
	chs := []ShippingChannel{
		{Base: Base{ID: 7}, Name: "Broad", Domains: DomainList{"gke.com"}, IsActive: true, SortOrder: 1},
		{Base: Base{ID: 8}, Name: "Narrow", Domains: DomainList{"file.gke.com"}, IsActive: true, SortOrder: 2},
	}
	if c := ChannelForLabelHost(chs, "file.gke.com"); c == nil || c.ID != 8 {
		t.Fatalf("file.gke.com → %+v, want Narrow", c)
	}
	if c := ChannelForLabelHost(chs, "x.gke.com"); c == nil || c.ID != 7 {
		t.Fatalf("x.gke.com → %+v, want Broad", c)
	}
}

func TestNormalizeChannelDomain(t *testing.T) {
	good := map[string]string{
		"gkelogistics.com":                       "gkelogistics.com",
		"  GKELogistics.com ":                    "gkelogistics.com",
		"*.gkelogistics.com":                     "gkelogistics.com",
		".gkelogistics.com":                      "gkelogistics.com",
		"https://file.gkelogistics.com/labels/a": "file.gkelogistics.com",
		"1drv.ms":                                "1drv.ms",
	}
	for in, want := range good {
		if got, ok := NormalizeChannelDomain(in); !ok || got != want {
			t.Errorf("%q → %q,%v want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "localhost", "gke logistics.com", "gke..com", "-gke.com", "gke_x.com", "https://"} {
		if got, ok := NormalizeChannelDomain(bad); ok {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

func TestChannelNameKey(t *testing.T) {
	// NFD "Bưu điện" (macOS) and extra spaces / case all compare equal.
	nfd := "Bưu điện"
	if ChannelNameKey("  bưu   ĐIỆN ") != ChannelNameKey(nfd) {
		t.Fatalf("%q vs %q", ChannelNameKey("  bưu   ĐIỆN "), ChannelNameKey(nfd))
	}
	if CleanChannelName("  GKE   Express ") != "GKE Express" {
		t.Fatalf("clean = %q", CleanChannelName("  GKE   Express "))
	}
}

func TestDomainList_ValueScan(t *testing.T) {
	v, err := DomainList(nil).Value()
	if err != nil || v != "[]" {
		t.Fatalf("nil list stored as %v (%v), want []", v, err)
	}
	var d DomainList
	if err := d.Scan(`["a.com","b.com"]`); err != nil || len(d) != 2 || d[1] != "b.com" {
		t.Fatalf("scan: %v %v", d, err)
	}
	if err := d.Scan(nil); err != nil || d == nil || len(d) != 0 {
		t.Fatalf("scan NULL: %#v %v", d, err)
	}
}
