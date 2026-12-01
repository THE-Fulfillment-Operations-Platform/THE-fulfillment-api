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

// The rule (01/12/2026): a stated channel, else the default — the label link
// plays no part, whatever its host.
func TestResolveShippingChannel(t *testing.T) {
	chs := testChannels()
	if id, explicit := ResolveShippingChannel(chs, chID(2)); id == nil || *id != 2 || !explicit {
		t.Errorf("stated GKE → %v explicit=%v", id, explicit)
	}
	if id, explicit := ResolveShippingChannel(chs, nil); id == nil || *id != 1 || explicit {
		t.Errorf("blank → %v explicit=%v, want THE (default), not explicit", id, explicit)
	}
	// No default configured: no channel rather than a guess.
	if id, _ := ResolveShippingChannel(chs[1:], nil); id != nil {
		t.Errorf("no default: got %d, want nil", *id)
	}
}

// Domains only say which channel a link belongs to (used to refuse a mismatch):
// the host must equal the domain or end with "."+domain.
func TestChannelForLabelHost_DomainSuffix(t *testing.T) {
	chs := testChannels()
	cases := map[string]uint{ // 0 = no channel
		"https://file.gkelogistics.com/labels/A.pdf":   2,
		"https://gkelogistics.com/A.pdf":               2,
		"HTTPS://File.GKELogistics.COM.:8443/A.pdf":    2,
		"https://evilgkelogistics.com/A.pdf":           0,
		"https://evil.com/file.gkelogistics.com/A.pdf": 0,
		"https://gkelogistics.com.evil.com/A.pdf":      0,
		"https://1drv.ms/b/s!AbCdEf":                   0,
		"https://x.old-forwarder.com/a.pdf":            0, // inactive channel
		"::not a url":                                  0,
	}
	for link, want := range cases {
		c := ChannelForLabelHost(chs, LabelURLHost(link))
		switch {
		case want == 0 && c != nil:
			t.Errorf("%s → %s, want none", link, c.Name)
		case want != 0 && (c == nil || c.ID != want):
			t.Errorf("%s → %v, want channel %d", link, c, want)
		}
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
