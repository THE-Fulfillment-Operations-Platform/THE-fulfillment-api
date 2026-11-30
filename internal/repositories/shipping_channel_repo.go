package repositories

import (
	"strconv"
	"strings"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/models"
)

// ShippingChannelRepository holds the "Đơn vị gửi" list (shipping_channels).
type ShippingChannelRepository struct{ db *gorm.DB }

// List returns every live channel (active or not), in screen order.
func (r *ShippingChannelRepository) List() ([]models.ShippingChannel, error) {
	var rows []models.ShippingChannel
	if err := r.db.Order("sort_order ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// Active returns the channels the resolution rule may pick, in screen order.
func (r *ShippingChannelRepository) Active() ([]models.ShippingChannel, error) {
	var rows []models.ShippingChannel
	if err := r.db.Where("is_active = ?", true).Order("sort_order ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// FindByID returns one live channel.
func (r *ShippingChannelRepository) FindByID(id uint) (*models.ShippingChannel, error) {
	var c models.ShippingChannel
	if err := r.db.First(&c, id).Error; err != nil {
		return nil, err
	}
	return &c, nil
}

// Names maps every channel id — deleted ones included, so an old export still
// names what it pointed at — to its name and colour.
func (r *ShippingChannelRepository) Names() (map[uint]models.ShippingChannel, error) {
	var rows []models.ShippingChannel
	if err := r.db.Unscoped().Select("id", "name", "color", "is_active", "deleted_at").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint]models.ShippingChannel, len(rows))
	for _, c := range rows {
		out[c.ID] = c
	}
	return out, nil
}

// Create inserts a channel. IsActive is forced through Select: a zero-valued
// bool with a column default would otherwise be dropped by GORM and land true.
func (r *ShippingChannelRepository) Create(c *models.ShippingChannel) error {
	return r.db.Select("name", "color", "domains", "is_default_no_label", "is_active", "sort_order", "created_at", "updated_at").
		Create(c).Error
}

// UpdateFields writes the given columns of one channel.
func (r *ShippingChannelRepository) UpdateFields(id uint, fields map[string]interface{}) error {
	return r.db.Model(&models.ShippingChannel{}).Where("id = ?", id).Updates(fields).Error
}

// ClearDefaultExcept takes the no-label default flag off every channel but id.
// Run before setting it on id, in the same transaction, so the partial unique
// index never sees two defaults.
func (r *ShippingChannelRepository) ClearDefaultExcept(id uint) error {
	return r.db.Model(&models.ShippingChannel{}).
		Where("id <> ? AND is_default_no_label = ?", id, true).
		Update("is_default_no_label", false).Error
}

// SoftDelete removes a channel from every list.
func (r *ShippingChannelRepository) SoftDelete(id uint) error {
	return r.db.Delete(&models.ShippingChannel{}, id).Error
}

// OrderCounts counts live orders per channel, one GROUP BY for the whole list.
func (r *ShippingChannelRepository) OrderCounts() (map[uint]int64, error) {
	var rows []struct {
		ID uint
		N  int64
	}
	if err := r.db.Model(&models.Order{}).
		Select("shipping_channel_id AS id, COUNT(*) AS n").
		Where("shipping_channel_id IS NOT NULL").
		Group("shipping_channel_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint]int64, len(rows))
	for _, row := range rows {
		out[row.ID] = row.N
	}
	return out, nil
}

// CountOrders counts live orders using one channel.
func (r *ShippingChannelRepository) CountOrders(id uint) (int64, error) {
	var n int64
	err := r.db.Model(&models.Order{}).Where("shipping_channel_id = ?", id).Count(&n).Error
	return n, err
}

// ---------- order-side writes ----------

// OrderChannelState is the slice of an order the channel paths read.
type OrderChannelState struct {
	ID                      uint
	InternalCode            string
	ExternalLabelURL        string
	ShippingChannelID       *uint
	ShippingChannelExplicit bool
}

// OrderChannelState loads just what deciding an order's channel needs.
func (r *OrderRepository) OrderChannelState(id uint) (*OrderChannelState, error) {
	var s OrderChannelState
	err := r.db.Model(&models.Order{}).
		Select("id, internal_code, external_label_url, shipping_channel_id, shipping_channel_explicit").
		Where("id = ?", id).Take(&s).Error
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// SetShippingChannel writes the two channel columns of one order.
func (r *OrderRepository) SetShippingChannel(id uint, channelID *uint, explicit bool) error {
	return r.db.Model(&models.Order{}).Where("id = ?", id).
		Updates(map[string]interface{}{"shipping_channel_id": channelID, "shipping_channel_explicit": explicit}).Error
}

// ---------- backfill ----------

// ShippingChannelBackfill reports what BackfillShippingChannels did.
type ShippingChannelBackfill struct {
	NoLabel int64 // no outside label → default channel (rule b)
	ByHost  int64 // label host matched a channel's domain (rule c)
	Unknown int64 // label host matched nothing — stays NULL ("Chưa rõ")
}

// backfillChunk bounds one "UPDATE … WHERE id IN (…)" of the host pass.
const backfillChunk = 500

// BackfillShippingChannels gives every order that has NO channel and was never
// given one explicitly the channel models.ResolveShippingChannel derives:
//
//   - rule (b), no outside label → the default no-label channel: ONE UPDATE;
//   - rule (c), labelled orders: the few rows are read (id + link), the SAME Go
//     rule every write path uses decides each one — host parsing stays in one
//     place instead of a dialect-specific SQL copy — and each channel's orders
//     are written with one "UPDATE … WHERE id IN (…)" per 500 ids.
//
// Idempotent and cheap once done: both passes only look at
// shipping_channel_id IS NULL AND NOT explicit, so a second run touches nothing
// but re-reads the labelled orders still unknown (a OneDrive link stays unknown
// until someone picks its channel). Explicit values and orders that already
// have a channel are never touched. UpdateColumn: updated_at is left alone —
// backfilling is not an edit of the order. Soft-deleted orders are skipped.
// Plain SQL (COALESCE/TRIM, IN) so the sqlite tests run the very same code.
func BackfillShippingChannels(db *gorm.DB) (ShippingChannelBackfill, error) {
	var res ShippingChannelBackfill
	var channels []models.ShippingChannel
	if err := db.Where("is_active = ?", true).Order("sort_order ASC, id ASC").Find(&channels).Error; err != nil {
		return res, err
	}
	if len(channels) == 0 {
		return res, nil
	}
	pending := func() *gorm.DB {
		return db.Model(&models.Order{}).
			Where("shipping_channel_id IS NULL").
			Where("shipping_channel_explicit = ?", false)
	}

	if def := models.DefaultNoLabelChannel(channels); def != nil {
		upd := pending().Where("COALESCE(TRIM(external_label_url), '') = ''").
			UpdateColumn("shipping_channel_id", def.ID)
		if upd.Error != nil {
			return res, upd.Error
		}
		res.NoLabel = upd.RowsAffected
	}

	var labelled []struct {
		ID               uint
		ExternalLabelURL string
	}
	if err := pending().Where("COALESCE(TRIM(external_label_url), '') <> ''").
		Select("id, external_label_url").Scan(&labelled).Error; err != nil {
		return res, err
	}
	byChannel := map[uint][]uint{}
	for _, o := range labelled {
		id, _ := models.ResolveShippingChannel(channels, nil, o.ExternalLabelURL)
		if id == nil {
			res.Unknown++
			continue
		}
		byChannel[*id] = append(byChannel[*id], o.ID)
	}
	for channelID, ids := range byChannel {
		for start := 0; start < len(ids); start += backfillChunk {
			end := start + backfillChunk
			if end > len(ids) {
				end = len(ids)
			}
			upd := pending().Where("id IN ?", ids[start:end]).UpdateColumn("shipping_channel_id", channelID)
			if upd.Error != nil {
				return res, upd.Error
			}
			res.ByHost += upd.RowsAffected
		}
	}
	return res, nil
}

// ---------- list filter ----------

// ChannelFilter narrows a list by "Đơn vị gửi": one channel, or the orders
// whose channel is not known (NULL — "Chưa rõ"). The zero value filters nothing.
type ChannelFilter struct {
	ID      *uint
	Unknown bool
}

// ParseChannelFilter reads ?channel=<id>|unknown. Anything else = no filter.
func ParseChannelFilter(v string) ChannelFilter {
	v = strings.TrimSpace(strings.ToLower(v))
	if v == "unknown" {
		return ChannelFilter{Unknown: true}
	}
	if n, err := strconv.ParseUint(v, 10, 64); err == nil && n > 0 {
		id := uint(n)
		return ChannelFilter{ID: &id}
	}
	return ChannelFilter{}
}

// apply adds the condition on orders.shipping_channel_id (the query must have
// the orders table in scope).
func (f ChannelFilter) apply(q *gorm.DB) *gorm.DB {
	switch {
	case f.Unknown:
		return q.Where("orders.shipping_channel_id IS NULL")
	case f.ID != nil:
		return q.Where("orders.shipping_channel_id = ?", *f.ID)
	}
	return q
}
