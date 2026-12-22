package services

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// FinishingService: trạm "Chuyển sang hoàn thiện" (anh Kiên 21/12/2026) — "khâu
// quét khi lấy hàng từ khu vực cắt sang khu vực hoàn thiện". Người bê hàng quét tem
// sản phẩm (cùng QR mã item mà QC quét); hệ thống ghi ai chuyển, lúc nào. Không đổi
// trạng thái sản xuất (CUT vẫn là CUT, QC vẫn quét như cũ): đây là mốc bàn giao để
// biết món nào còn kẹt ở khu cắt và truy được ai đã chuyển.
type FinishingService struct {
	repo  *repositories.Repositories
	audit *AuditService
}

// Mã lỗi riêng để web phân biệt (không dùng FORBIDDEN / NOT_FOUND chung).
const (
	FinishingNotCutCode  = "FINISHING_NOT_CUT"
	FinishingAlreadyCode = "FINISHING_ALREADY"
	FinishingCancelled   = "FINISHING_CANCELLED"
	FinishingPastQCCode  = "FINISHING_PAST_QC"
	finishingListLimit   = 500
)

// Tem nhiều cái in "103062_1/4-1/5"; QR chỉ chứa mã item, nhưng người gõ tay có
// thể gõ cả hậu tố "-1/5" — bỏ nó đi.
var pieceSuffixRe = regexp.MustCompile(`-\d+/\d+$`)

// FinishingScanResult là câu trả lời sau một lần quét thành công.
type FinishingScanResult struct {
	ItemID         uint      `json:"item_id"`
	ItemCode       string    `json:"item_code"`
	OrderID        uint      `json:"order_id"`
	OrderCode      string    `json:"order_code"`
	StoreOrderID   string    `json:"store_order_id"`
	SKUCode        string    `json:"sku_code"`
	Quantity       int       `json:"quantity"`
	ProductionSite string    `json:"production_site"`
	TransferredAt  time.Time `json:"transferred_at"`
	TransferredBy  string    `json:"transferred_by"`
}

// Scan ghi "đã chuyển sang hoàn thiện" cho sản phẩm có tem code.
func (s *FinishingService) Scan(actor Actor, code string) (*FinishingScanResult, error) {
	code = pieceSuffixRe.ReplaceAllString(strings.TrimSpace(code), "")
	if code == "" {
		return nil, apperr.BadRequest("Hãy quét hoặc nhập mã trên tem sản phẩm")
	}
	item, err := s.repo.OrderItem.FindByCode(code)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperr.NotFound("Không tìm thấy sản phẩm nào khớp mã " + code + " (hãy quét tem sản phẩm, không phải mã đơn / mã batch)")
		}
		return nil, apperr.Internal("Không tra cứu được dữ liệu").Wrap(err)
	}
	now := time.Now()
	t, err := s.transfer(s.repo, actor, item, now)
	if err != nil {
		return nil, err
	}
	by := t.TransferredByID
	s.audit.Log(actor, "FINISHING_TRANSFER", "order_item", &item.ID,
		"Chuyển "+item.InternalCode+" từ khu cắt sang khu hoàn thiện", map[string]any{"attempt": t.Attempt, "site": t.ProductionSite})
	res := &FinishingScanResult{
		ItemID: item.ID, ItemCode: item.InternalCode, OrderID: item.OrderID, SKUCode: item.SKUCode,
		Quantity: item.Quantity, ProductionSite: t.ProductionSite, TransferredAt: now,
	}
	if item.Order != nil {
		res.OrderCode, res.StoreOrderID = item.Order.InternalCode, item.Order.StoreOrderID
	}
	if by != nil {
		res.TransferredBy = s.userName(*by)
	}
	return res, nil
}

// transfer: toàn bộ luật của một lần chuyển (phân quyền xưởng, huỷ, đã chuyển,
// chưa cắt / đã QC) rồi ghi dòng finishing_transfers qua repo (repo của
// transaction khi chuyển hàng loạt). Không ghi nhật ký: người gọi ghi sau.
func (s *FinishingService) transfer(repo *repositories.Repositories, actor Actor, item *models.OrderItem, now time.Time) (*models.FinishingTransfer, error) {
	// Xưởng: tài khoản bị giới hạn nơi chỉ chuyển được hàng của xưởng mình; sản
	// phẩm còn phần ở xưởng khác thì 403 kèm lý do (giống QC PASS).
	if err := SiteCanQCItem(s.repo, actor, item.ID, true); err != nil {
		if e, ok := apperr.As(err); ok && e.Status == http.StatusNotFound {
			return nil, apperr.NotFound("Sản phẩm " + item.InternalCode + " không thuộc xưởng " + actor.Site + " của bạn")
		}
		return nil, err
	}
	if itemCancelled(item.CancellationStatus) || (item.Order != nil && item.Order.ReviewStatus == models.ReviewCancelled) {
		return nil, apperr.New(http.StatusConflict, FinishingCancelled, "Sản phẩm "+item.InternalCode+" đã huỷ, không chuyển sang hoàn thiện")
	}
	attempt, err := repo.Finishing.LiveAttempt(item.ID)
	if err != nil {
		return nil, apperr.Internal("Không tra cứu được phần sản xuất").Wrap(err)
	}
	// Đã chuyển ở lần sản xuất này → báo lúc nào, ai chuyển (không ghi thêm).
	if prev, err := repo.Finishing.FindForAttempt(item.ID, attempt); err != nil {
		return nil, apperr.Internal("Không tra cứu được lần chuyển").Wrap(err)
	} else if prev != nil {
		return nil, apperr.New(http.StatusConflict, FinishingAlreadyCode, fmt.Sprintf("Sản phẩm %s đã chuyển sang hoàn thiện lúc %s%s",
			item.InternalCode, prev.TransferredAt.In(AppLocation()).Format("15:04 02/01"), s.byText(prev.TransferredByID)))
	}
	switch {
	case item.InternalStatus == models.StatusQCPassed:
		return nil, apperr.New(http.StatusConflict, FinishingPastQCCode, "Sản phẩm "+item.InternalCode+" đã QC đạt rồi, không cần chuyển nữa")
	case item.InternalStatus != models.StatusCut || attempt == 0:
		return nil, apperr.New(http.StatusConflict, FinishingNotCutCode, "Sản phẩm "+item.InternalCode+" chưa cắt xong"+s.partsText(item)+", chưa chuyển được")
	}
	sites, err := repo.Finishing.LiveSites(item.ID)
	if err != nil {
		return nil, apperr.Internal("Không tra cứu được nơi sản xuất").Wrap(err)
	}
	var by *uint
	if actor.ID != 0 {
		id := actor.ID
		by = &id
	}
	t := &models.FinishingTransfer{
		OrderItemID: item.ID, OrderID: item.OrderID, Attempt: attempt,
		ProductionSite: strings.Join(sites, ","), TransferredByID: by, TransferredAt: now,
	}
	if err := repo.Finishing.Create(t); err != nil {
		// Hai máy quét cùng lúc: chỉ thắng một dòng (unique item + lần), máy kia báo đã chuyển.
		if prev, e2 := repo.Finishing.FindForAttempt(item.ID, attempt); e2 == nil && prev != nil {
			return nil, apperr.New(http.StatusConflict, FinishingAlreadyCode, fmt.Sprintf("Sản phẩm %s đã chuyển sang hoàn thiện lúc %s%s",
				item.InternalCode, prev.TransferredAt.In(AppLocation()).Format("15:04 02/01"), s.byText(prev.TransferredByID)))
		}
		return nil, apperr.Internal("Không ghi được lần chuyển").Wrap(err)
	}
	return t, nil
}

// partsText: " (phần GO5: Đã in)" — phần chưa tới CUT, để người quét biết thiếu gì.
func (s *FinishingService) partsText(item *models.OrderItem) string {
	var miss []string
	for _, bi := range item.BatchItems {
		if bi.Scrapped() || bi.Status.Rank() >= models.StatusCut.Rank() {
			continue
		}
		name := "batch"
		if bi.Batch != nil {
			name = bi.Batch.Code
		}
		miss = append(miss, name+": "+statusVN(bi.Status))
	}
	if len(item.BatchItems) == 0 {
		return " (chưa vào batch nào)"
	}
	if len(miss) == 0 {
		return ""
	}
	return " (" + strings.Join(miss, "; ") + ")"
}

func statusVN(s models.InternalStatus) string {
	switch s {
	case models.StatusPending:
		return "chờ in"
	case models.StatusPrinted:
		return "đã in, chưa cắt"
	case models.StatusCut:
		return "đã cắt"
	case models.StatusQCPassed:
		return "đã QC"
	}
	return string(s)
}

func (s *FinishingService) userName(id uint) string {
	users, err := s.repo.User.FindByIDs([]uint{id})
	if err != nil || len(users) == 0 {
		return ""
	}
	return users[0].FullName
}

func (s *FinishingService) byText(id *uint) string {
	if id == nil {
		return ""
	}
	if n := s.userName(*id); n != "" {
		return ", người chuyển: " + n
	}
	return ""
}

// FinishingBoard: hai danh sách của trạm.
type FinishingBoard struct {
	// WaitingAtCut: đã cắt xong, chưa chuyển (cũ nhất trước, theo giờ cắt).
	WaitingAtCut []FinishingRowOut `json:"waiting_at_cut"`
	// TransferredToday: đã chuyển từ 0 giờ hôm nay, mới nhất trước.
	TransferredToday []FinishingRowOut `json:"transferred_today"`
	// Truncated: danh sách chờ dài hơn giới hạn hiển thị.
	Truncated bool `json:"truncated"`
}

// FinishingRowOut là repositories.FinishingRow đã điền giờ cắt / tên người.
type FinishingRowOut struct {
	ItemID         uint       `json:"item_id"`
	ItemCode       string     `json:"item_code"`
	OrderID        uint       `json:"order_id"`
	OrderCode      string     `json:"order_code"`
	StoreOrderID   string     `json:"store_order_id"`
	SKUCode        string     `json:"sku_code"`
	Quantity       int        `json:"quantity"`
	ProductionSite string     `json:"production_site"`
	CutAt          *time.Time `json:"cut_at,omitempty"`
	TransferredAt  *time.Time `json:"transferred_at,omitempty"`
	TransferredBy  string     `json:"transferred_by,omitempty"`
}

// Board trả danh sách "còn ở khu cắt" + "vừa chuyển hôm nay", theo xưởng của tài
// khoản (tài khoản không giới hạn: site lọc tuỳ chọn, rỗng = mọi xưởng).
func (s *FinishingService) Board(actor Actor, site string) (*FinishingBoard, error) {
	if actor.Site != "" {
		site = actor.Site
	}
	site = strings.ToUpper(strings.TrimSpace(site))
	waiting, err := s.repo.Finishing.WaitingAtCut(site, finishingListLimit+1)
	if err != nil {
		return nil, apperr.Internal("Không tải được danh sách chờ chuyển").Wrap(err)
	}
	out := &FinishingBoard{WaitingAtCut: []FinishingRowOut{}, TransferredToday: []FinishingRowOut{}}
	if len(waiting) > finishingListLimit {
		waiting, out.Truncated = waiting[:finishingListLimit], true
	}
	ids := make([]uint, 0, len(waiting))
	for _, w := range waiting {
		ids = append(ids, w.ItemID)
	}
	sites, err := s.repo.Finishing.ItemSiteLabels(ids)
	if err != nil {
		return nil, apperr.Internal("Không tra cứu được nơi sản xuất").Wrap(err)
	}
	// Giờ cắt: lần gần nhất sản phẩm tới CUT (sau làm lại thì là lần cắt mới).
	cutAt := map[uint]time.Time{}
	if hist, err := s.repo.Status.ListByEntities(models.EntityOrderItem, ids); err == nil {
		for _, h := range hist {
			if h.ToStatus == string(models.StatusCut) && h.CreatedAt.After(cutAt[h.EntityID]) {
				cutAt[h.EntityID] = h.CreatedAt
			}
		}
	}
	for _, w := range waiting {
		r := rowOut(w)
		r.ProductionSite = sites[w.ItemID]
		if t, ok := cutAt[w.ItemID]; ok {
			t := t
			r.CutAt = &t
		}
		out.WaitingAtCut = append(out.WaitingAtCut, r)
	}
	// Cũ nhất trước: món nằm lâu nhất ở khu cắt lên đầu; không rõ giờ cắt thì cuối.
	sortRows(out.WaitingAtCut)

	now := time.Now().In(AppLocation())
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, AppLocation())
	done, err := s.repo.Finishing.TransferredSince(midnight.UTC(), site, finishingListLimit)
	if err != nil {
		return nil, apperr.Internal("Không tải được danh sách đã chuyển").Wrap(err)
	}
	var userIDs []uint
	for _, d := range done {
		if d.TransferredByID != nil {
			userIDs = append(userIDs, *d.TransferredByID)
		}
	}
	names := map[uint]string{}
	if users, err := s.repo.User.FindByIDs(userIDs); err == nil {
		for _, u := range users {
			names[u.ID] = u.FullName
		}
	}
	for _, d := range done {
		r := rowOut(d)
		r.ProductionSite = strings.ReplaceAll(d.ProductionSite, ",", ", ")
		if d.TransferredByID != nil {
			r.TransferredBy = names[*d.TransferredByID]
		}
		out.TransferredToday = append(out.TransferredToday, r)
	}
	return out, nil
}

func rowOut(w repositories.FinishingRow) FinishingRowOut {
	return FinishingRowOut{
		ItemID: w.ItemID, ItemCode: w.ItemCode, OrderID: w.OrderID, OrderCode: w.OrderCode,
		StoreOrderID: w.StoreOrderID, SKUCode: w.SKUCode, Quantity: w.Quantity, TransferredAt: w.TransferredAt,
	}
}

func sortRows(rows []FinishingRowOut) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case a.CutAt == nil && b.CutAt == nil:
			return a.ItemID < b.ItemID
		case a.CutAt == nil:
			return false
		case b.CutAt == nil:
			return true
		}
		return a.CutAt.Before(*b.CutAt)
	})
}

// FinishingStaleAfter: món nằm ở khu cắt lâu hơn mức này thì tô đỏ (trang /finishing
// và khối ở Tổng quan dùng cùng mốc).
const FinishingStaleAfter = 4 * time.Hour

// Summary: số cho khối "Chuyển hoàn thiện" ở Tổng quan (anh Kiên 22/12). Cùng phạm
// vi xưởng như Board: tài khoản bị giới hạn nơi chỉ thấy xưởng mình.
func (s *FinishingService) Summary(actor Actor, site string) (*repositories.FinishingCounts, error) {
	if actor.Site != "" {
		site = actor.Site
	}
	site = strings.ToUpper(strings.TrimSpace(site))
	now := time.Now()
	local := now.In(AppLocation())
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, AppLocation())
	c, err := s.repo.Finishing.Counts(site, now.Add(-FinishingStaleAfter).UTC(), midnight.UTC())
	if err != nil {
		return nil, apperr.Internal("Không đếm được hàng chờ chuyển hoàn thiện").Wrap(err)
	}
	return c, nil
}

// FinishingBulkLimit: số tem tối đa một lần chuyển hàng loạt (bằng giới hạn danh sách).
const FinishingBulkLimit = finishingListLimit

// FinishingBulkFail: một tem không chuyển được, kèm mã lỗi + lý do (cùng câu như quét).
type FinishingBulkFail struct {
	ItemID   uint   `json:"item_id"`
	ItemCode string `json:"item_code,omitempty"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// FinishingBulkResult: kết quả chuyển hàng loạt.
type FinishingBulkResult struct {
	Requested   int                   `json:"requested"`
	Transferred int                   `json:"transferred"`
	Items       []FinishingScanResult `json:"items"`
	Failed      []FinishingBulkFail   `json:"failed"`
}

// BulkTransfer: chuyển nhiều tem đã chọn trên danh sách "Còn ở khu cắt" (anh Kiên
// 22/12). Mỗi tem đi đúng luật của Scan (s.transfer); tem lỗi bị bỏ qua kèm lý do,
// tem đúng ghi trong một transaction (mỗi tem một savepoint để tem lỗi không kéo
// đổ cả lô). Nhật ký ghi sau khi commit.
func (s *FinishingService) BulkTransfer(actor Actor, itemIDs []uint) (*FinishingBulkResult, error) {
	seen := map[uint]bool{}
	ids := make([]uint, 0, len(itemIDs))
	for _, id := range itemIDs {
		if id != 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, apperr.BadRequest("Chưa chọn tem nào")
	}
	if len(ids) > FinishingBulkLimit {
		return nil, apperr.BadRequest(fmt.Sprintf("Mỗi lần chuyển tối đa %d tem (đang chọn %d)", FinishingBulkLimit, len(ids)))
	}
	out := &FinishingBulkResult{Requested: len(ids), Items: []FinishingScanResult{}, Failed: []FinishingBulkFail{}}
	type done struct {
		item *models.OrderItem
		t    *models.FinishingTransfer
	}
	var ok []done
	now := time.Now()
	err := s.repo.DB.Transaction(func(tx *gorm.DB) error {
		for _, id := range ids {
			item, err := repositories.New(tx).OrderItem.FindByID(id)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					out.Failed = append(out.Failed, FinishingBulkFail{ItemID: id, Code: "NOT_FOUND", Message: fmt.Sprintf("Không tìm thấy sản phẩm #%d", id)})
					continue
				}
				return err
			}
			var t *models.FinishingTransfer
			terr := tx.Transaction(func(sp *gorm.DB) error {
				var e error
				// Mọi truy vấn của tem này (kể cả câu báo lỗi) đi qua transaction.
				in := &FinishingService{repo: repositories.New(sp), audit: s.audit}
				t, e = in.transfer(in.repo, actor, item, now)
				return e
			})
			if terr != nil {
				f := FinishingBulkFail{ItemID: id, ItemCode: item.InternalCode, Code: "ERROR", Message: terr.Error()}
				if ae, isApp := apperr.As(terr); isApp {
					if ae.Status >= 500 {
						return terr
					}
					f.Code, f.Message = ae.Code, ae.Message
				}
				out.Failed = append(out.Failed, f)
				continue
			}
			ok = append(ok, done{item, t})
		}
		return nil
	})
	if err != nil {
		if _, isApp := apperr.As(err); isApp {
			return nil, err
		}
		return nil, apperr.Internal("Không chuyển được hàng loạt").Wrap(err)
	}
	byName := ""
	if actor.ID != 0 {
		byName = s.userName(actor.ID)
	}
	for _, d := range ok {
		s.audit.Log(actor, "FINISHING_TRANSFER", "order_item", &d.item.ID,
			"Chuyển "+d.item.InternalCode+" từ khu cắt sang khu hoàn thiện (hàng loạt)",
			map[string]any{"attempt": d.t.Attempt, "site": d.t.ProductionSite, "bulk": true})
		r := FinishingScanResult{
			ItemID: d.item.ID, ItemCode: d.item.InternalCode, OrderID: d.item.OrderID, SKUCode: d.item.SKUCode,
			Quantity: d.item.Quantity, ProductionSite: d.t.ProductionSite, TransferredAt: now, TransferredBy: byName,
		}
		if d.item.Order != nil {
			r.OrderCode, r.StoreOrderID = d.item.Order.InternalCode, d.item.Order.StoreOrderID
		}
		out.Items = append(out.Items, r)
	}
	out.Transferred = len(out.Items)
	return out, nil
}
