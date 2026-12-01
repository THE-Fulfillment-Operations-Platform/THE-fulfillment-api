package models

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// ShippingChannel is one "Đơn vị gửi": the forwarder an order physically leaves
// the workshop with. Orders without an outside label go with THE (FFM buys the
// label); orders whose label was bought outside (orders.external_label_url) go
// with whichever forwarder sold that label — today almost always GKE.
//
// This is internal, workshop-side data. Towards the seller THE is the carrier
// (see the comment on Order.TrackingNumber), so no seller-facing response carries
// a channel.
type ShippingChannel struct {
	Base
	// Name is what the warehouse reads on the scan banner ("ĐI GKE") and what the
	// import's "Dịch vụ gửi" column is matched against: unique among live
	// channels, case-insensitively (uniq_shipping_channels_name).
	Name string `json:"name" gorm:"size:60;not null"`
	// Color is a key of ShippingChannelColors, never a raw CSS value: the web owns
	// the palette, so every key stays readable in light and dark mode.
	Color string `json:"color" gorm:"size:20;not null;default:'slate'"`
	// Domains are the label-link hosts of this channel's labels (gkelogistics.com).
	// Since 01/12/2026 they never ASSIGN a channel (only the "Dịch vụ gửi" column
	// or a pick does); they catch a mismatch — a link whose host equals or ends
	// with ".<domain>" belongs to this channel, so an order stated as another
	// channel is refused (services: channelRules.linkProblem).
	Domains DomainList `json:"domains"`
	// IsDefaultNoLabel marks THE default channel (THE): an order whose "Dịch vụ
	// gửi" is blank goes with it, and it never carries an outside label (FFM does
	// not send labelled orders to THE). Exactly one live channel carries it: the
	// service moves the flag rather than clearing it, and
	// uniq_shipping_channels_default backs that up.
	IsDefaultNoLabel bool `json:"is_default_no_label" gorm:"not null;default:false"`
	// IsActive=false retires a channel without touching the orders that used it:
	// it no longer auto-matches, is no longer offered in pickers and the import
	// no longer accepts its name. A channel still used by orders can only be
	// deactivated, never deleted.
	IsActive  bool `json:"is_active" gorm:"not null;default:true"`
	SortOrder int  `json:"sort_order" gorm:"not null;default:0"`

	// OrderCount is computed for the settings screen (live orders using it).
	OrderCount int64 `json:"order_count" gorm:"-"`
}

func (ShippingChannel) TableName() string { return "shipping_channels" }

// ShippingChannelColors is the fixed palette a channel's colour is picked from.
// Red is deliberately absent: a red banner on the scan screen means "Chưa rõ đơn
// vị gửi", and no real channel may look like that.
var ShippingChannelColors = []string{"blue", "orange", "green", "violet", "teal", "amber", "pink", "slate"}

// IsShippingChannelColor reports whether c is a palette key.
func IsShippingChannelColor(c string) bool {
	for _, k := range ShippingChannelColors {
		if k == c {
			return true
		}
	}
	return false
}

// MaxShippingChannelNameLen bounds a channel name (runes); the column is 60.
const MaxShippingChannelNameLen = 60

// MaxShippingChannelDomains bounds how many label hosts one channel lists.
const MaxShippingChannelDomains = 20

// CleanChannelName is the stored form of a channel name: NFC (macOS tools emit
// decomposed Vietnamese), trimmed, inner whitespace collapsed to one space.
func CleanChannelName(s string) string {
	return strings.Join(strings.Fields(norm.NFC.String(s)), " ")
}

// ChannelNameKey is the case-insensitive comparison key of a channel name — the
// import's "Dịch vụ gửi" cell " gke " finds the channel "GKE".
func ChannelNameKey(s string) string {
	return strings.ToLower(CleanChannelName(s))
}

// NormalizeChannelDomain turns what an operator typed into a bare lowercase
// host: "https://file.gkelogistics.com/x.pdf" → "file.gkelogistics.com",
// "*.gkelogistics.com" / ".gkelogistics.com" → "gkelogistics.com". ok=false when
// what is left is not a plausible host name (needs a dot, letters/digits/-/.
// only, no empty label).
func NormalizeChannelDomain(raw string) (string, bool) {
	d := strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(d, "://") {
		u, err := url.Parse(d)
		if err != nil {
			return "", false
		}
		d = u.Hostname()
	}
	d = strings.TrimPrefix(d, "*.")
	d = strings.Trim(d, ".")
	if d == "" || len(d) > 253 || !strings.Contains(d, ".") {
		return "", false
	}
	for _, label := range strings.Split(d, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return "", false
			}
		}
	}
	return d, true
}

// LabelURLHost is the lowercase host of a label link ("" when it has none).
func LabelURLHost(link string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}

// HostMatchesDomain: host is domain itself or a subdomain of it.
// file.gkelogistics.com matches gkelogistics.com; evilgkelogistics.com does not.
func HostMatchesDomain(host, domain string) bool {
	if host == "" || domain == "" {
		return false
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// DefaultNoLabelChannel is the channel for orders without an outside label, or
// nil when none of the given channels carries the flag.
func DefaultNoLabelChannel(channels []ShippingChannel) *ShippingChannel {
	for i := range channels {
		if channels[i].IsDefaultNoLabel && channels[i].IsActive {
			return &channels[i]
		}
	}
	return nil
}

// ChannelForLabelHost is the active channel whose domain list covers host. When
// several do, the most specific domain wins (file.gke.com beats gke.com), then
// the lower sort order, then the lower id — so the answer never depends on the
// order the rows came back in.
func ChannelForLabelHost(channels []ShippingChannel, host string) *ShippingChannel {
	var best *ShippingChannel
	bestLen := -1
	for i := range channels {
		c := &channels[i]
		if !c.IsActive {
			continue
		}
		for _, d := range c.Domains {
			if !HostMatchesDomain(host, d) {
				continue
			}
			better := len(d) > bestLen ||
				(len(d) == bestLen && (c.SortOrder < best.SortOrder || (c.SortOrder == best.SortOrder && c.ID < best.ID)))
			if better {
				best, bestLen = c, len(d)
			}
		}
	}
	return best
}

// ResolveShippingChannel is THE rule deciding a new order's channel (Nghĩa,
// 01/12/2026: one source, no guessing). Every path that creates an order goes
// through it (via services.channelRules), and so does the start-up backfill:
//
//	(a) explicitID set ("Dịch vụ gửi" column, a pick in "Tạo đơn lẻ", the scan
//	    screen or the order page) → that channel, explicit=true;
//	(b) else → the default channel (THE), explicit=false;
//	(c) no default configured → nil.
//
// The label link never decides or changes it: a link is only CHECKED against
// the channel (services: channelRules.linkProblem). channels is the ACTIVE list;
// the caller has already checked that explicitID names an active channel.
func ResolveShippingChannel(channels []ShippingChannel, explicitID *uint) (id *uint, explicit bool) {
	if explicitID != nil {
		v := *explicitID
		return &v, true
	}
	if def := DefaultNoLabelChannel(channels); def != nil {
		v := def.ID
		return &v, false
	}
	return nil, false
}

// SortShippingChannels orders a list the way every screen shows it.
func SortShippingChannels(list []ShippingChannel) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].SortOrder != list[j].SortOrder {
			return list[i].SortOrder < list[j].SortOrder
		}
		return list[i].ID < list[j].ID
	})
}

// DomainList is shipping_channels.domains: a JSON array of host names. Stored
// as "[]" when empty, never NULL, so the column reads the same on every row.
type DomainList []string

// Value implements driver.Valuer.
func (d DomainList) Value() (driver.Value, error) {
	if d == nil {
		d = DomainList{}
	}
	b, err := json.Marshal([]string(d))
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// Scan implements sql.Scanner.
func (d *DomainList) Scan(value interface{}) error {
	var raw []byte
	switch v := value.(type) {
	case nil:
		*d = DomainList{}
		return nil
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return errors.New("DomainList: unsupported scan type")
	}
	var out []string
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
	}
	if out == nil {
		out = []string{}
	}
	*d = out
	return nil
}

// MarshalJSON keeps an empty list "[]" in responses (the web reads .length).
func (d DomainList) MarshalJSON() ([]byte, error) {
	if d == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]string(d))
}

// GormDataType tells GORM the column type.
func (DomainList) GormDataType() string { return "jsonb" }
