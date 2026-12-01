package services

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// "Đơn vị gửi" — which forwarder an order leaves the workshop with (THE, GKE…).
//
// One source (Nghĩa, 01/12/2026): the channel is what the "Dịch vụ gửi" column
// or a pick states, else the default (THE) — models.ResolveShippingChannel,
// reached through channelRules.resolve by every path that creates an order. The
// label link never decides or changes it; wherever a channel and a link meet
// (order import, label import, a pick) they are checked together by
// channelRules.linkProblem, the one consistency rule.

// channelRules is the channel list as one operation sees it: loaded once per
// request (a file of a thousand orders costs one query, not a thousand).
type channelRules struct {
	all    []models.ShippingChannel // live channels, active or not
	active []models.ShippingChannel
}

func loadChannelRules(repo *repositories.Repositories) (channelRules, error) {
	all, err := repo.ShippingChannel.List()
	if err != nil {
		return channelRules{}, apperr.Internal("could not load shipping channels").Wrap(err)
	}
	r := channelRules{all: all}
	for _, c := range all {
		if c.IsActive {
			r.active = append(r.active, c)
		}
	}
	return r, nil
}

// resolve applies models.ResolveShippingChannel to the active list.
func (r channelRules) resolve(explicitID *uint) (*uint, bool) {
	return models.ResolveShippingChannel(r.active, explicitID)
}

// defaultChannel is the default (no-label) channel, nil when none is configured.
func (r channelRules) defaultChannel() *models.ShippingChannel {
	return models.DefaultNoLabelChannel(r.active)
}

// isDefault reports whether id is the default channel.
func (r channelRules) isDefault(id *uint) bool {
	def := r.defaultChannel()
	return def != nil && id != nil && *id == def.ID
}

// linkProblem is the one consistency rule between an order's channel and its
// outside label link ("" = consistent):
//
//   - a link on the DEFAULT channel (THE) is always a mistake — FFM refuses to
//     send an order with an outside label to THE;
//   - a link whose host belongs to channel X (X's domains) on another channel Y.
//
// stated says the channel comes from the line being judged ("Dịch vụ gửi ghi Y")
// rather than from the order as it is ("đơn đang đi Y"). A channel-less legacy
// order (nil) is let through: its channel is picked at the scan box.
func (r channelRules) linkProblem(channelID *uint, label string, stated bool) string {
	if strings.TrimSpace(label) == "" || channelID == nil {
		return ""
	}
	if r.isDefault(channelID) {
		def := r.defaultChannel().Name
		return fmt.Sprintf("Đơn có link label nhưng Dịch vụ gửi là %s — ghi đúng hãng của label (vd GKE), hoặc bỏ link nếu đi %s", def, def)
	}
	owner := models.ChannelForLabelHost(r.active, models.LabelURLHost(label))
	if owner == nil || owner.ID == *channelID {
		return ""
	}
	name := channelLabel(r.names(), channelID)
	if stated {
		return fmt.Sprintf("Link label là của %s nhưng Dịch vụ gửi ghi %s", owner.Name, name)
	}
	return fmt.Sprintf("Link label là của %s nhưng đơn đang đi %s — ghi Dịch vụ gửi đúng hãng trong file", owner.Name, name)
}

// codeChannelLinkMismatch is the error / issue code of every linkProblem.
const codeChannelLinkMismatch = "CHANNEL_LINK_MISMATCH"

// labelLineProblem judges one line of the label import ("Gắn mã từ Excel") by
// the state it would leave the order in. newLabel / stated are what the line
// sets ("" / nil = leaves it); current / currentLabel are the order as it is. A
// line that changes neither the link nor the channel is not judged — a tracking
// number must not be refused over an older inconsistency.
func (r channelRules) labelLineProblem(current *uint, currentLabel, newLabel string, stated *uint) string {
	if newLabel == "" && stated == nil {
		return ""
	}
	label := currentLabel
	if newLabel != "" {
		label = newLabel
	}
	if stated != nil {
		return r.linkProblem(stated, label, true)
	}
	if r.isDefault(current) {
		return fmt.Sprintf("Đơn đang đi %s — gắn link label thì ghi Dịch vụ gửi (vd GKE) trong file", r.defaultChannel().Name)
	}
	return r.linkProblem(current, label, false)
}

// byName finds a live channel by its name, case- and spacing-insensitively.
func (r channelRules) byName(name string) *models.ShippingChannel {
	key := models.ChannelNameKey(name)
	if key == "" {
		return nil
	}
	for i := range r.all {
		if models.ChannelNameKey(r.all[i].Name) == key {
			return &r.all[i]
		}
	}
	return nil
}

// byID finds a live channel (active or not) by id; nil id or unknown = nil.
func (r channelRules) byID(id *uint) *models.ShippingChannel {
	if id == nil {
		return nil
	}
	for i := range r.all {
		if r.all[i].ID == *id {
			return &r.all[i]
		}
	}
	return nil
}

// names maps the live channels by id (for ChannelView / channelLabel).
func (r channelRules) names() map[uint]models.ShippingChannel {
	out := make(map[uint]models.ShippingChannel, len(r.all))
	for _, c := range r.all {
		out[c.ID] = c
	}
	return out
}

// activeByID finds an active channel by id.
func (r channelRules) activeByID(id uint) *models.ShippingChannel {
	for i := range r.active {
		if r.active[i].ID == id {
			return &r.active[i]
		}
	}
	return nil
}

// explicitByName resolves an import cell ("Dịch vụ gửi") to an active channel,
// or returns the operator-facing reason it cannot be used.
func (r channelRules) explicitByName(name string) (*models.ShippingChannel, string) {
	c := r.byName(name)
	switch {
	case c == nil:
		return nil, fmt.Sprintf("Dịch vụ gửi \"%s\" không có trong danh mục Đơn vị gửi", models.CleanChannelName(name))
	case !c.IsActive:
		return nil, fmt.Sprintf("Dịch vụ gửi \"%s\" đang ngừng dùng trong danh mục Đơn vị gửi", c.Name)
	}
	return c, ""
}

// ChannelView is how a screen shows an order's "Đơn vị gửi". ChannelUnknown =
// no channel (a legacy labelled order of the first version): the scan screen
// refuses to print until someone picks one.
type ChannelView struct {
	ShippingChannelID       *uint  `json:"shipping_channel_id"`
	ShippingChannelName     string `json:"shipping_channel_name,omitempty"`
	ShippingChannelColor    string `json:"shipping_channel_color,omitempty"`
	ShippingChannelExplicit bool   `json:"shipping_channel_explicit"`
	ChannelUnknown          bool   `json:"channel_unknown"`
}

func channelViewOf(names map[uint]models.ShippingChannel, id *uint, explicit bool) ChannelView {
	v := ChannelView{ShippingChannelID: id, ShippingChannelExplicit: explicit, ChannelUnknown: id == nil}
	if id != nil {
		if c, ok := names[*id]; ok {
			v.ShippingChannelName, v.ShippingChannelColor = c.Name, c.Color
		}
	}
	return v
}

// channelLabel is the "Đơn vị gửi" cell of an export: the name, or "Chưa rõ".
func channelLabel(names map[uint]models.ShippingChannel, id *uint) string {
	if id == nil {
		return "Chưa rõ"
	}
	if c, ok := names[*id]; ok {
		return c.Name
	}
	return ""
}

// ---------- the list itself (Cài đặt → Đơn vị gửi) ----------

// ShippingChannelService manages the "Đơn vị gửi" list. Reading is open to every
// internal account (filters and the scan screen need it); writing is Master
// Data's "manage" tick.
type ShippingChannelService struct {
	repo  *repositories.Repositories
	audit *AuditService
}

func canManageChannels(a Actor) bool { return a.Can(models.Manage(models.FeatMasterData)) }

// ShippingChannelInput creates or edits a channel. Nil = unchanged (on create:
// the default — colour slate, active, no domains, not the no-label default).
type ShippingChannelInput struct {
	Name             *string   `json:"name"`
	Color            *string   `json:"color"`
	Domains          *[]string `json:"domains"`
	IsDefaultNoLabel *bool     `json:"is_default_no_label"`
	IsActive         *bool     `json:"is_active"`
	SortOrder        *int      `json:"sort_order"`
}

// List returns every live channel; withCounts adds how many live orders use each.
func (s *ShippingChannelService) List(withCounts bool) ([]models.ShippingChannel, error) {
	rows, err := s.repo.ShippingChannel.List()
	if err != nil {
		return nil, apperr.Internal("could not list shipping channels").Wrap(err)
	}
	if withCounts {
		counts, err := s.repo.ShippingChannel.OrderCounts()
		if err != nil {
			return nil, apperr.Internal("could not count orders per channel").Wrap(err)
		}
		for i := range rows {
			rows[i].OrderCount = counts[rows[i].ID]
		}
	}
	return rows, nil
}

// cleanDomains normalises and de-duplicates a domain list.
func cleanDomains(in []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, raw := range in {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		d, ok := models.NormalizeChannelDomain(raw)
		if !ok {
			return nil, apperr.Unprocessable(fmt.Sprintf("Tên miền \"%s\" không hợp lệ — ghi dạng gkelogistics.com", strings.TrimSpace(raw)))
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	if len(out) > models.MaxShippingChannelDomains {
		return nil, apperr.Unprocessable(fmt.Sprintf("Tối đa %d tên miền mỗi đơn vị", models.MaxShippingChannelDomains))
	}
	return out, nil
}

// checkChannel validates c against the rest of the list (others = every other
// live channel): unique name, palette colour, no domain claimed twice by active
// channels — two channels answering for one label host would make "which one"
// depend on a tie-break nobody sees.
func checkChannel(c *models.ShippingChannel, others []models.ShippingChannel) error {
	if c.Name == "" {
		return apperr.Unprocessable("Nhập tên đơn vị gửi")
	}
	if utf8.RuneCountInString(c.Name) > models.MaxShippingChannelNameLen {
		return apperr.Unprocessable(fmt.Sprintf("Tên đơn vị gửi tối đa %d ký tự", models.MaxShippingChannelNameLen))
	}
	if !models.IsShippingChannelColor(c.Color) {
		return apperr.Unprocessable("Màu không có trong bảng màu")
	}
	key := models.ChannelNameKey(c.Name)
	for _, o := range others {
		if models.ChannelNameKey(o.Name) == key {
			return apperr.Conflict(fmt.Sprintf("Đã có đơn vị gửi tên \"%s\"", o.Name))
		}
	}
	if !c.IsActive {
		return nil
	}
	for _, d := range c.Domains {
		for _, o := range others {
			if !o.IsActive {
				continue
			}
			for _, od := range o.Domains {
				if od == d {
					return apperr.Conflict(fmt.Sprintf("Tên miền %s đã thuộc đơn vị %s", d, o.Name))
				}
			}
		}
	}
	return nil
}

func (s *ShippingChannelService) othersThan(id uint) ([]models.ShippingChannel, error) {
	all, err := s.repo.ShippingChannel.List()
	if err != nil {
		return nil, apperr.Internal("could not list shipping channels").Wrap(err)
	}
	out := make([]models.ShippingChannel, 0, len(all))
	for _, c := range all {
		if c.ID != id {
			out = append(out, c)
		}
	}
	return out, nil
}

// Create adds a channel.
func (s *ShippingChannelService) Create(actor Actor, in ShippingChannelInput) (*models.ShippingChannel, error) {
	if !canManageChannels(actor) {
		return nil, apperr.Forbidden("Bạn không có quyền sửa danh mục Đơn vị gửi")
	}
	c := &models.ShippingChannel{Color: "slate", Domains: models.DomainList{}, IsActive: true}
	if err := applyChannelInput(c, in); err != nil {
		return nil, err
	}
	others, err := s.othersThan(0)
	if err != nil {
		return nil, err
	}
	if err := checkChannel(c, others); err != nil {
		return nil, err
	}
	if c.IsDefaultNoLabel && !c.IsActive {
		return nil, apperr.Unprocessable("Đơn vị mặc định cho đơn không có label phải đang dùng")
	}
	err = s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)
		if err := txRepo.ShippingChannel.Create(c); err != nil {
			return err
		}
		if c.IsDefaultNoLabel {
			return txRepo.ShippingChannel.ClearDefaultExcept(c.ID)
		}
		return nil
	})
	if err != nil {
		return nil, apperr.Internal("could not create shipping channel").Wrap(err)
	}
	s.audit.Log(actor, "SHIPPING_CHANNEL_CREATE", "shipping_channel", &c.ID, "Thêm đơn vị gửi "+c.Name, c)
	return c, nil
}

// applyChannelInput copies the sent fields onto c, cleaned.
func applyChannelInput(c *models.ShippingChannel, in ShippingChannelInput) error {
	if in.Name != nil {
		c.Name = models.CleanChannelName(*in.Name)
	}
	if in.Color != nil {
		c.Color = strings.TrimSpace(*in.Color)
	}
	if in.Domains != nil {
		d, err := cleanDomains(*in.Domains)
		if err != nil {
			return err
		}
		c.Domains = d
	}
	if in.IsActive != nil {
		c.IsActive = *in.IsActive
	}
	if in.IsDefaultNoLabel != nil {
		c.IsDefaultNoLabel = *in.IsDefaultNoLabel
	}
	if in.SortOrder != nil {
		c.SortOrder = *in.SortOrder
	}
	return nil
}

// Update edits a channel. The no-label default can only MOVE: ticking it on one
// channel takes it off the previous one; unticking it, or deactivating the
// default, is refused — there must always be exactly one.
func (s *ShippingChannelService) Update(actor Actor, id uint, in ShippingChannelInput) (*models.ShippingChannel, error) {
	if !canManageChannels(actor) {
		return nil, apperr.Forbidden("Bạn không có quyền sửa danh mục Đơn vị gửi")
	}
	c, err := s.repo.ShippingChannel.FindByID(id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperr.NotFound("Không tìm thấy đơn vị gửi")
		}
		return nil, apperr.Internal("lookup failed").Wrap(err)
	}
	before := *c
	if err := applyChannelInput(c, in); err != nil {
		return nil, err
	}
	if before.IsDefaultNoLabel && !c.IsDefaultNoLabel {
		return nil, apperr.Conflict("Luôn phải có một đơn vị mặc định cho đơn không có label — muốn đổi thì đánh dấu đơn vị khác làm mặc định")
	}
	if c.IsDefaultNoLabel && !c.IsActive {
		if before.IsDefaultNoLabel {
			return nil, apperr.Conflict("Không ngừng dùng được đơn vị mặc định cho đơn không có label — chọn đơn vị khác làm mặc định trước")
		}
		return nil, apperr.Unprocessable("Đơn vị mặc định cho đơn không có label phải đang dùng — tick \"Đang dùng\" trước")
	}
	others, err := s.othersThan(id)
	if err != nil {
		return nil, err
	}
	if err := checkChannel(c, others); err != nil {
		return nil, err
	}
	err = s.repo.DB.Transaction(func(tx *gorm.DB) error {
		txRepo := repositories.New(tx)
		if c.IsDefaultNoLabel && !before.IsDefaultNoLabel {
			if err := txRepo.ShippingChannel.ClearDefaultExcept(c.ID); err != nil {
				return err
			}
		}
		return txRepo.ShippingChannel.UpdateFields(c.ID, map[string]interface{}{
			"name": c.Name, "color": c.Color, "domains": c.Domains, "is_default_no_label": c.IsDefaultNoLabel,
			"is_active": c.IsActive, "sort_order": c.SortOrder,
		})
	})
	if err != nil {
		return nil, apperr.Internal("could not update shipping channel").Wrap(err)
	}
	s.audit.Log(actor, "SHIPPING_CHANNEL_UPDATE", "shipping_channel", &c.ID, "Sửa đơn vị gửi "+c.Name,
		models.JSONMap{"before": before, "after": c})
	saved, err := s.repo.ShippingChannel.FindByID(id)
	if err != nil {
		return nil, apperr.Internal("lookup failed").Wrap(err)
	}
	return saved, nil
}

// Delete removes a channel no order uses. A used one can only be deactivated:
// deleting it would orphan the orders' history, and the FK refuses it anyway.
func (s *ShippingChannelService) Delete(actor Actor, id uint) error {
	if !canManageChannels(actor) {
		return apperr.Forbidden("Bạn không có quyền sửa danh mục Đơn vị gửi")
	}
	c, err := s.repo.ShippingChannel.FindByID(id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperr.NotFound("Không tìm thấy đơn vị gửi")
		}
		return apperr.Internal("lookup failed").Wrap(err)
	}
	if c.IsDefaultNoLabel {
		return apperr.Conflict("Không xoá được đơn vị mặc định cho đơn không có label")
	}
	n, err := s.repo.ShippingChannel.CountOrders(id)
	if err != nil {
		return apperr.Internal("could not count orders").Wrap(err)
	}
	if n > 0 {
		return apperr.Conflict(fmt.Sprintf("Đơn vị %s đang gắn với %d đơn — không xoá được, hãy bỏ tick \"Đang dùng\" để ngừng dùng", c.Name, n))
	}
	if err := s.repo.ShippingChannel.SoftDelete(id); err != nil {
		return apperr.Internal("could not delete shipping channel").Wrap(err)
	}
	s.audit.Log(actor, "SHIPPING_CHANNEL_DELETE", "shipping_channel", &c.ID, "Xoá đơn vị gửi "+c.Name, nil)
	return nil
}

// ---------- one order's channel (scan screen, order page) ----------

// canSetShippingChannel: whoever runs the label station (ship queue "Thao tác")
// or edits orders may state an order's channel.
func canSetShippingChannel(a Actor) bool {
	return a.Can(models.Manage(models.FeatShipQueue)) || a.Can(models.Manage(models.FeatOrders))
}

// SetShippingChannelInput: the channel to state (required, active).
type SetShippingChannelInput struct {
	ShippingChannelID *uint `json:"shipping_channel_id"`
}

// OrderChannelResult is an order's channel after a change.
type OrderChannelResult struct {
	OrderID uint `json:"order_id"`
	ChannelView
}

// SetShippingChannel states an order's channel — the pick on the "Quét in
// label" screen and on the order page.
func (s *OrderService) SetShippingChannel(actor Actor, orderID uint, in SetShippingChannelInput) (*OrderChannelResult, error) {
	if !canSetShippingChannel(actor) {
		return nil, apperr.Forbidden("Bạn không có quyền chọn đơn vị gửi")
	}
	if in.ShippingChannelID == nil {
		return nil, apperr.BadRequest("Thiếu shipping_channel_id")
	}
	rules, err := loadChannelRules(s.repo)
	if err != nil {
		return nil, err
	}
	return s.stateShippingChannel(actor, orderID, in.ShippingChannelID, rules)
}

// stateShippingChannel writes the channel an order is stated to go with (must be
// active, and consistent with the order's label link — linkProblem). The caller
// checks permission (the scan box / order page, or the label import).
func (s *OrderService) stateShippingChannel(actor Actor, orderID uint, channelID *uint, rules channelRules) (*OrderChannelResult, error) {
	order, err := s.repo.Order.OrderChannelState(orderID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperr.NotFound("Order not found")
		}
		return nil, apperr.Internal("lookup failed").Wrap(err)
	}
	if problem := rules.linkProblem(channelID, order.ExternalLabelURL, true); problem != "" {
		return nil, apperr.Unprocessable(problem)
	}
	return s.writeShippingChannel(actor, order, channelID, rules)
}

// writeShippingChannel writes a stated channel (must be active) WITHOUT the link
// check: for a caller that already judged the order's final state — the label
// import sets a channel and a new link in one line.
func (s *OrderService) writeShippingChannel(actor Actor, order *repositories.OrderChannelState, channelID *uint, rules channelRules) (*OrderChannelResult, error) {
	if channelID == nil || rules.activeByID(*channelID) == nil {
		return nil, apperr.Unprocessable("Đơn vị gửi không có hoặc đang ngừng dùng")
	}
	names := rules.names()
	id, explicit := rules.resolve(channelID)
	same := explicit == order.ShippingChannelExplicit &&
		((id == nil && order.ShippingChannelID == nil) || (id != nil && order.ShippingChannelID != nil && *id == *order.ShippingChannelID))
	if !same {
		if err := s.repo.Order.SetShippingChannel(order.ID, id, explicit); err != nil {
			return nil, apperr.Internal("could not save shipping channel").Wrap(err)
		}
		summary := "Chọn đơn vị gửi " + channelLabel(names, id) + " cho " + order.InternalCode
		s.audit.Log(actor, "ORDER_SHIPPING_CHANNEL_SET", "order", &order.ID, summary, models.JSONMap{
			"shipping_channel": []string{channelLabel(names, order.ShippingChannelID), channelLabel(names, id)},
			"explicit":         []bool{order.ShippingChannelExplicit, explicit},
		})
	}
	return &OrderChannelResult{OrderID: order.ID, ChannelView: channelViewOf(names, id, explicit)}, nil
}
