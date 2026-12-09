package services

import (
	"net/http"
	"strings"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/repositories"
)

// ---------- Nơi sản xuất (anh Kiên 08/12/2026) ----------
//
// Tài khoản bị giới hạn nơi sản xuất (Actor.Site khác rỗng) chỉ thấy đơn / sản
// phẩm có phần nằm trong batch của nơi mình (repositories/site_scope.go). Thứ
// không thấy được thì trả 404 như không có — không lộ là có tồn tại.
//
// Xuất kho / đóng gói / gửi hãng / bàn giao chặt hơn: đơn còn phần sống ở xưởng
// khác ("đơn tách 2 nơi") thì tài khoản bị giới hạn bị 403 kèm lý do — gửi đi một
// nửa đơn là mất hàng, việc đó admin xử lý (gom hàng về một nơi rồi mới gửi).
//
// Tài khoản không giới hạn (Site rỗng) không chạy câu nào ở đây: luồng cũ y nguyên.

func siteLookupFailed(err error) error {
	return apperr.Internal("Không kiểm được nơi sản xuất").Wrap(err)
}

// SiteCanSeeOrder: nil khi a thấy được đơn; 404 khi không.
func SiteCanSeeOrder(repo *repositories.Repositories, a Actor, orderID uint) error {
	if a.Site == "" {
		return nil
	}
	ok, err := repo.Site.OrderOnSite(orderID, a.Site)
	if err != nil {
		return siteLookupFailed(err)
	}
	if !ok {
		return apperr.NotFound("Không tìm thấy đơn hàng")
	}
	return nil
}

// SiteCanShipOrder: như SiteCanSeeOrder, thêm 403 khi đơn còn phần sống ở xưởng
// khác — tài khoản bị giới hạn không được xuất kho / đóng gói / gửi hãng / bàn
// giao đơn đó.
func SiteCanShipOrder(repo *repositories.Repositories, a Actor, orderID uint) error {
	if a.Site == "" {
		return nil
	}
	if err := SiteCanSeeOrder(repo, a, orderID); err != nil {
		return err
	}
	others, err := repo.Site.OrderOtherSites(orderID, a.Site)
	if err != nil {
		return siteLookupFailed(err)
	}
	if len(others) > 0 {
		return SplitOrderError(others)
	}
	return nil
}

// SiteCanShipOrderOr: như SiteCanShipOrder, nhưng đơn nơi khác trả lỗi miss do
// luồng gọi đưa vào (đúng chữ "không thấy" của chính luồng đó), để câu trả lời
// với đơn nơi khác y hệt mã không có. 403 đơn tách 2 nơi giữ nguyên.
func SiteCanShipOrderOr(repo *repositories.Repositories, a Actor, orderID uint, miss *apperr.Error) error {
	err := SiteCanShipOrder(repo, a, orderID)
	if e, ok := apperr.As(err); ok && e.Status == http.StatusNotFound {
		return miss
	}
	return err
}

// SplitSiteCode: mã lỗi riêng cho đơn / sản phẩm còn phần ở xưởng khác. Không
// dùng FORBIDDEN vì web thay mọi câu của mã FORBIDDEN bằng câu chung "Bạn không
// có quyền thực hiện thao tác này." — xưởng mất luôn lý do và cách xử lý.
const SplitSiteCode = "SPLIT_SITE_ORDER"

// SplitOrderError: 403 "Đơn còn phần ở xưởng BG, admin xử lý".
func SplitOrderError(otherSites []string) *apperr.Error {
	return apperr.New(http.StatusForbidden, SplitSiteCode, "Đơn còn phần ở xưởng "+strings.Join(otherSites, ", ")+
		", admin xử lý (gom về một nơi rồi mới xuất kho / gửi hãng)")
}

// InvalidSiteCode: ô lọc ?production_site= nhận giá trị lạ (vd "HP", "SPLIT,HN").
// 400 thay vì âm thầm bỏ lọc — danh sách và file xuất ra đủ mọi đơn trong khi người
// dùng tưởng đã lọc. Một mã cho mọi nơi nhận tham số này: /api/items, /api/orders
// (và các file xuất, màn thiết kế dùng chung bộ lọc), /api/batches. details:
// production_site (giá trị đã gửi) + allowed (giá trị hợp lệ), web không cắt câu.
const InvalidSiteCode = "INVALID_PRODUCTION_SITE"

// InvalidSiteError: 400 "Nơi SX không hợp lệ: HP (hợp lệ: BG, HN, SPLIT)". Giá trị
// lạ quá dài thì cắt bớt khi nhắc lại.
func InvalidSiteError(value string, allowed []string) *apperr.Error {
	if r := []rune(value); len(r) > 32 {
		value = string(r[:32]) + "…"
	}
	return apperr.New(http.StatusBadRequest, InvalidSiteCode,
		"Nơi SX không hợp lệ: "+value+" (hợp lệ: "+strings.Join(allowed, ", ")+")").
		WithDetails(map[string]any{"production_site": value, "allowed": allowed})
}

// SiteCanSeeItem: nil khi a thấy được dòng đơn (sản phẩm); 404 khi không.
func SiteCanSeeItem(repo *repositories.Repositories, a Actor, itemID uint) error {
	if a.Site == "" {
		return nil
	}
	ok, err := repo.Site.ItemOnSite(itemID, a.Site)
	if err != nil {
		return siteLookupFailed(err)
	}
	if !ok {
		return apperr.NotFound("Không tìm thấy sản phẩm")
	}
	return nil
}

// SiteCanSeeBatch: nil khi a thấy được batch; 404 khi không.
func SiteCanSeeBatch(repo *repositories.Repositories, a Actor, batchID uint) error {
	if a.Site == "" {
		return nil
	}
	ok, err := repo.Site.BatchOnSite(batchID, a.Site)
	if err != nil {
		return siteLookupFailed(err)
	}
	if !ok {
		return apperr.NotFound("Không tìm thấy batch")
	}
	return nil
}

// SiteCanSeeBatchItem: nil khi phần batch nằm trong batch của nơi a; 404 khi không.
func SiteCanSeeBatchItem(repo *repositories.Repositories, a Actor, batchItemID uint) error {
	if a.Site == "" {
		return nil
	}
	ok, err := repo.Site.BatchItemOnSite(batchItemID, a.Site)
	if err != nil {
		return siteLookupFailed(err)
	}
	if !ok {
		return apperr.NotFound("Không tìm thấy sản phẩm")
	}
	return nil
}

// SetBatchSiteInput: PATCH /api/batches/production-site.
type SetBatchSiteInput struct {
	BatchIDs       []uint `json:"batch_ids"`
	ProductionSite string `json:"production_site"`
}

// SetBatchSiteResult: số batch đổi thật + số đơn giờ "tách 2 nơi" (cảnh báo).
type SetBatchSiteResult struct {
	Updated        int    `json:"updated"`
	ProductionSite string `json:"production_site"`
	SplitOrders    int64  `json:"split_orders"`
}

// maxSiteBatchIDs: một lần chuyển tối đa ngần này batch (màn Batch tick theo trang).
const maxSiteBatchIDs = 1000

// SetProductionSite đổi nơi sản xuất cho một hoặc nhiều batch (admin). Batch đã ở
// đúng nơi thì bỏ qua; mỗi batch đổi thật ghi một dòng nhật ký BATCH_SITE_CHANGE
// (nơi cũ → nơi mới). Trả về số đơn giờ có phần ở cả hai nơi để web cảnh báo.
func (s *BatchService) SetProductionSite(actor Actor, in SetBatchSiteInput) (*SetBatchSiteResult, error) {
	if !actor.Role.HasAdminRights() || actor.Site != "" {
		return nil, apperr.Forbidden("Chỉ admin được chuyển nơi sản xuất")
	}
	site := models.NormalizeSite(in.ProductionSite)
	if !models.IsKnownSite(site) {
		return nil, apperr.BadRequest("Nơi sản xuất không hợp lệ: " + in.ProductionSite)
	}
	seen := map[uint]bool{}
	ids := make([]uint, 0, len(in.BatchIDs))
	for _, id := range in.BatchIDs {
		if id > 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, apperr.BadRequest("Chưa chọn batch nào")
	}
	if len(ids) > maxSiteBatchIDs {
		return nil, apperr.BadRequest("Một lần chuyển tối đa 1000 batch")
	}
	changed, err := s.repo.Site.SetBatchesSite(ids, site)
	if err != nil {
		return nil, apperr.Internal("Không đổi được nơi sản xuất").Wrap(err)
	}
	for _, b := range changed {
		id := b.ID
		s.audit.Log(actor, "BATCH_SITE_CHANGE", "batch", &id,
			"Chuyển nơi sản xuất batch "+b.Code+": "+models.SiteName(b.ProductionSite)+" → "+models.SiteName(site),
			map[string]any{"code": b.Code, "from": b.ProductionSite, "to": site})
	}
	split, err := s.repo.Site.SplitOrderCount(ids)
	if err != nil {
		return nil, apperr.Internal("Không đếm được đơn tách 2 nơi").Wrap(err)
	}
	return &SetBatchSiteResult{Updated: len(changed), ProductionSite: site, SplitOrders: split}, nil
}

// SiteService: các phép kiểm nơi sản xuất cho middleware theo ID ở handler. nil
// (harness test chỉ dựng Access) thì tài khoản bị giới hạn bị chặn hết — thà
// chặn nhầm còn hơn lộ dữ liệu xưởng khác.
type SiteService struct{ repo *repositories.Repositories }

func siteServiceMissing() error { return apperr.NotFound("Không tìm thấy") }

// CanSeeOrder: 404 khi a bị giới hạn và đơn không có phần ở batch nơi a.
func (s *SiteService) CanSeeOrder(a Actor, orderID uint) error {
	if a.Site == "" {
		return nil
	}
	if s == nil {
		return siteServiceMissing()
	}
	return SiteCanSeeOrder(s.repo, a, orderID)
}

// CanSeeItem: 404 khi a bị giới hạn và dòng đơn không có phần ở batch nơi a.
func (s *SiteService) CanSeeItem(a Actor, itemID uint) error {
	if a.Site == "" {
		return nil
	}
	if s == nil {
		return siteServiceMissing()
	}
	return SiteCanSeeItem(s.repo, a, itemID)
}

// CanSeeBatch: 404 khi a bị giới hạn và batch thuộc nơi khác.
func (s *SiteService) CanSeeBatch(a Actor, batchID uint) error {
	if a.Site == "" {
		return nil
	}
	if s == nil {
		return siteServiceMissing()
	}
	return SiteCanSeeBatch(s.repo, a, batchID)
}

// CanShipHandoff: phiếu bàn giao — đơn của phiếu phải thuộc nơi a và không tách 2 nơi.
func (s *SiteService) CanShipHandoff(a Actor, handoffID uint) error {
	if a.Site == "" {
		return nil
	}
	if s == nil {
		return siteServiceMissing()
	}
	ho, err := s.repo.Handoff.FindByID(handoffID)
	if err != nil || ho == nil || ho.OrderID == nil {
		return apperr.NotFound("Không tìm thấy phiếu bàn giao")
	}
	return SiteCanShipOrder(s.repo, a, *ho.OrderID)
}

// CanShipBasket: giỏ chờ — đơn của giỏ phải thuộc nơi a và không tách 2 nơi.
func (s *SiteService) CanShipBasket(a Actor, basketID uint) error {
	if a.Site == "" {
		return nil
	}
	if s == nil {
		return siteServiceMissing()
	}
	var b models.Basket
	if err := s.repo.DB.Select("id", "order_id").First(&b, basketID).Error; err != nil {
		return apperr.NotFound("Không tìm thấy giỏ")
	}
	return SiteCanShipOrder(s.repo, a, b.OrderID)
}

// CanShipOrders: mọi đơn trong ids phải thuộc nơi a và không tách 2 nơi (gửi
// hãng hàng loạt, kiểm trước khi gửi THE). Lỗi đầu tiên gặp được trả về, kèm mã.
func (s *SiteService) CanShipOrders(a Actor, ids []uint) error {
	if a.Site == "" {
		return nil
	}
	if s == nil {
		return siteServiceMissing()
	}
	for _, id := range ids {
		if err := SiteCanShipOrder(s.repo, a, id); err != nil {
			return err
		}
	}
	return nil
}

// SellerIDsOnSite: seller có đơn ở batch của nơi a (ô lọc seller của tài khoản
// bị giới hạn). nil, nil khi a không bị giới hạn.
func (s *SiteService) SellerIDsOnSite(a Actor) ([]uint, error) {
	if a.Site == "" {
		return nil, nil
	}
	if s == nil {
		return []uint{}, nil
	}
	ids, err := s.repo.Site.SellerIDsOnSite(a.Site)
	if err != nil {
		return nil, siteLookupFailed(err)
	}
	if ids == nil {
		ids = []uint{}
	}
	return ids, nil
}

// SiteCanQCItem: tài khoản bị giới hạn quét được sản phẩm có phần ở batch nơi
// mình (404 khi không); bấm Đạt / Hỏng thì sản phẩm còn phải không có phần sống
// ở xưởng khác (403 kèm lý do) — QC áp cho mọi phần của sản phẩm.
func SiteCanQCItem(repo *repositories.Repositories, a Actor, itemID uint, decide bool) error {
	if a.Site == "" {
		return nil
	}
	if err := SiteCanSeeItem(repo, a, itemID); err != nil {
		return err
	}
	if !decide {
		return nil
	}
	others, err := repo.Site.ItemOtherSites(itemID, a.Site)
	if err != nil {
		return siteLookupFailed(err)
	}
	if len(others) > 0 {
		return apperr.New(http.StatusForbidden, SplitSiteCode, "Sản phẩm còn phần ở xưởng "+strings.Join(others, ", ")+", admin xử lý")
	}
	return nil
}
