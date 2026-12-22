// Package routes wires every HTTP route, applying global middleware and
// role-based authorization per route group.
package routes

import (
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"the-fulfillment/backend/internal/auth"
	"the-fulfillment/backend/internal/config"
	"the-fulfillment/backend/internal/docs"
	"the-fulfillment/backend/internal/handlers"
	"the-fulfillment/backend/internal/middleware"
	"the-fulfillment/backend/internal/models"
	"the-fulfillment/backend/internal/services"
)

// Most internal routes are guarded by permission ticks (see models/permissions.go):
// perm(view(X)) / perm(manage(X)), where a route shared by several screens names
// each screen that may use it. Roles still gate what is not a tick: user admin,
// the OWNER-only levers, and destructive actions (role AND the screen's manage).
var (
	// "Admin or owner" checks. TECHNICIAN sits here too: it tests the whole
	// system, deleting its own test orders included (see Role.HasAdminRights).
	roleAdminOwner = []models.Role{models.RoleOwner, models.RoleAdmin, models.RoleTechnician}
	// Every internal (non-seller) account — for reference data every screen
	// reads, and the sidebar badges.
	roleOrderRead = []models.Role{
		models.RoleOwner, models.RoleAdmin, models.RoleOps, models.RoleDesigner,
		models.RoleProduction, models.RoleQC, models.RolePacking, models.RoleShipping,
		models.RoleCS, models.RoleTechnician,
	}
	perm   = middleware.RequirePerm
	view   = models.View
	manage = models.Manage
)

// chatUploadRoute: mẫu route (c.FullPath) của tải file chat — được giới hạn thân
// request riêng (CHAT_FILE_MAX_MB) thay cho MAX_BODY_MB. Phải khớp route đăng ký
// trong nhóm /api/chat bên dưới (test TestChatHTTP_BigUpload giữ hai chỗ khớp nhau).
const chatUploadRoute = "/api/chat/conversations/:id/files"

// New builds the configured Gin engine.
func New(cfg *config.Config, h *handlers.Handlers, jwt *auth.Manager) *gin.Engine {
	if cfg.IsProduction() {
		gin.SetMode(gin.ReleaseMode)
	}

	r := gin.New()
	// Control which proxies are trusted for client-IP derivation. By default gin
	// trusts ALL proxies, so a spoofed X-Forwarded-For would set ClientIP() and
	// let an attacker bypass per-IP rate limiting. Trust only configured proxies
	// (empty ⇒ none ⇒ ClientIP() = real TCP peer).
	if err := r.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		log.Printf("routes: SetTrustedProxies failed: %v", err)
	}
	r.Use(middleware.Recovery())
	r.Use(middleware.RequestID())
	r.Use(middleware.RequestLogger())
	r.Use(middleware.CORS(cfg.CORSAllowedOrigins))
	// MAX_BODY_MB (32) cho mọi request; riêng tải file chat theo CHAT_FILE_MAX_MB
	// (mặc định 100 MB) — handler đó ghi thẳng ra file tạm, không nạp vào RAM.
	r.Use(middleware.BodyLimit(cfg.MaxBodyBytes, map[string]int64{
		chatUploadRoute: h.ChatUploadBodyLimit(),
	}))

	// Health + docs (public). HEAD is registered too: uptime monitors and load
	// balancers commonly probe with HEAD, which would otherwise 404.
	health := func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"status": "ok", "service": cfg.AppName}})
	}
	r.GET("/health", health)
	r.HEAD("/health", health)
	r.GET("/openapi.yaml", docs.Spec)
	r.GET("/docs", docs.UI)

	api := r.Group("/api")

	// Public auth. Rate-limited per IP to blunt brute-force / credential stuffing
	// (10 attempts/minute); successful logins are well under that.
	api.POST("/auth/login", middleware.RateLimit(10, time.Minute), h.Login)

	// Cached mockup thumbnails for the QC station. Public by necessity — an <img>
	// tag cannot send the bearer token — so the URL carries its own HMAC
	// signature, item scope and expiry, minted by the QC scan response. See
	// handlers.ThumbnailAsset.
	api.GET("/assets/thumb/:name", h.ThumbnailAsset)

	// Open API: the endpoints a seller's own system calls. A program has no login,
	// so these sit outside the JWT group and authenticate with the seller's API
	// key (Master Data → Seller → "API"); the key decides which seller every
	// request acts for. Its reference lives next to it — and under /api on
	// purpose, because the reverse proxy only forwards /api/* to this service.
	api.GET("/open/docs", docs.OpenUI)
	api.GET("/open/v1/openapi.yaml", docs.OpenSpec)
	open := api.Group("/open/v1")
	// Per IP before the key is even looked at (blunts key guessing and keeps a
	// misconfigured client from hammering the database), then per key.
	open.Use(middleware.RateLimit(300, time.Minute))
	open.Use(middleware.APIKeyAuth(h.APIKeyResolver()))
	open.Use(middleware.RateLimitAPIKey(120, time.Minute))
	{
		open.GET("/ping", h.OpenPing)
		open.GET("/skus", h.OpenListSKUs)
		open.POST("/orders", h.OpenCreateOrder)
		open.GET("/orders", h.OpenListOrders)
		open.GET("/orders/:ref", h.OpenGetOrder)
	}

	// Authenticated routes. LoadAccess re-reads the caller's role and permission
	// ticks from the database (cached ~30s), so every guard below judges the
	// account as it is now, not as it was when the token was issued.
	authd := api.Group("")
	authd.Use(middleware.Auth(jwt))
	authd.Use(middleware.LoadAccess(h.AccessLoader(), services.ErrAccessRevoked))

	authd.GET("/me", h.Me)

	// Chat nội bộ: 1-1 và nhóm, chữ + ảnh/file. Không phải một màn có tick quyền —
	// ai dùng được (CHAT_ROLES, CHAT_ALLOW_SELLER) và ai nhắn được cho ai do
	// services.ChatService quyết, người không được mở nhận 403. WebSocket nằm ngoài
	// nhóm JWT (trình duyệt không gắn header được), mở bằng vé dùng một lần lấy từ
	// /chat/ws-ticket. File chat cũng ngoài JWT (là src của <img>), URL ký có hạn.
	if h.ChatEnabled() {
		api.GET("/chat/ws", h.ChatSocket(cfg.CORSAllowedOrigins))
		api.GET("/chat/files/:id", h.ChatFile)
		chat := authd.Group("/chat")
		{
			chat.GET("/config", h.ChatConfig)
			chat.POST("/ws-ticket", h.ChatTicket)
			chat.GET("/users", h.ChatDirectory)
			chat.GET("/presence", h.ChatPresence)
			chat.GET("/search", h.ChatSearch)
			chat.GET("/conversations", h.ChatListConversations)
			chat.POST("/conversations", h.ChatOpenDirect)
			chat.POST("/groups", h.ChatCreateGroup)
			chat.GET("/conversations/:id", h.ChatGetConversation)
			chat.PATCH("/conversations/:id", h.ChatRenameGroup)
			chat.POST("/conversations/:id/members", h.ChatAddMembers)
			chat.DELETE("/conversations/:id/members/:userId", h.ChatRemoveMember)
			chat.POST("/conversations/:id/pin", h.ChatPin)
			chat.POST("/conversations/:id/read", h.ChatMarkRead)
			chat.GET("/conversations/:id/messages", h.ChatListMessages)
			chat.POST("/conversations/:id/messages", h.ChatSendMessage)
			chat.POST("/conversations/:id/files", h.ChatUpload) // = chatUploadRoute
			chat.PATCH("/messages/:id", h.ChatEditMessage)
			chat.DELETE("/messages/:id", h.ChatRecallMessage)
			chat.POST("/messages/:id/reactions", h.ChatReact)
		}
	}

	// Users (admin/owner). Deliberately role-gated, not a tick: whoever manages
	// users could otherwise tick the rest for themselves.
	users := authd.Group("/users", middleware.RequireRoles(roleAdminOwner...))
	{
		users.POST("", h.CreateUser)
		users.GET("", h.ListUsers)
		users.GET("/:id", h.GetUser)
		users.PUT("/:id", h.UpdateUser)
		users.DELETE("/:id", h.DeleteUser)
	}
	// The tickable screens + each role's default ticks, for the user form.
	authd.GET("/permission-catalog", middleware.RequireRoles(roleAdminOwner...), h.PermissionCatalog)
	// Each role's ticks, editable ("Quyền theo vai trò"). Same gate as users; the
	// service adds the finer lines (own role, TECHNICIAN, ticks the actor lacks).
	authd.GET("/role-permissions", middleware.RequireRoles(roleAdminOwner...), h.ListRolePermissions)
	authd.PUT("/role-permissions/:role", middleware.RequireRoles(roleAdminOwner...), h.UpdateRolePermissions)

	// Audit logs.
	authd.GET("/audit-logs", perm(view(models.FeatAudit)), h.ListAuditLogs)

	// Admin / danger zone (OWNER + TECHNICIAN). POST /api/admin/reset wipes
	// order/production data so the catalog can be re-imported from scratch;
	// master data and users are preserved. The OWNER role is the whole gate:
	// anyone holding it may run the reset, in any environment.
	admin := authd.Group("/admin", middleware.RequireRoles(models.RoleOwner, models.RoleTechnician))
	{
		admin.POST("/reset", h.ResetData)
	}

	// Reference data (sellers, stores, materials, SKUs) is READ by nearly every
	// screen — filters, pickers, labels — so reading it only needs an internal
	// account. Writing it is Master Data's "manage"; deleting it additionally
	// stays with ADMIN/OWNER.
	masterManage := perm(manage(models.FeatMasterData))
	adminOwner := middleware.RequireRoles(roleAdminOwner...)
	internalRead := middleware.RequireRoles(roleOrderRead...)

	sellers := authd.Group("/sellers")
	{
		sellers.GET("", internalRead, h.ListSellers)
		// Chi tiết seller: không dành cho tài khoản bị giới hạn nơi sản xuất.
		sellers.GET("/:id", internalRead, handlers.DenySiteRestricted(), h.GetSeller)
		sellers.POST("", masterManage, h.CreateSeller)
		sellers.PUT("/:id", masterManage, h.UpdateSeller)
		sellers.DELETE("/:id", adminOwner, masterManage, h.DeleteSeller)
		// Open-API keys. Seeing which keys exist is Master Data's; issuing or
		// revoking one decides who may send orders in a seller's name, so it takes
		// ADMIN/OWNER on top — the same bar as deleting master data.
		sellers.GET("/:id/api-keys", masterManage, h.ListSellerAPIKeys)
		sellers.POST("/:id/api-keys", adminOwner, masterManage, h.CreateSellerAPIKey)
		sellers.DELETE("/:id/api-keys/:key_id", adminOwner, masterManage, h.RevokeSellerAPIKey)
	}

	stores := authd.Group("/stores")
	// Danh mục cửa hàng của seller: không dành cho tài khoản bị giới hạn nơi sản xuất.
	stores.Use(handlers.DenySiteRestricted())
	{
		stores.GET("", internalRead, h.ListStores)
		stores.GET("/:id", internalRead, h.GetStore)
		stores.POST("", masterManage, h.CreateStore)
		stores.PUT("/:id", masterManage, h.UpdateStore)
		stores.DELETE("/:id", adminOwner, masterManage, h.DeleteStore)
	}

	// The material import used to be OWNER-only because it set the production
	// quota, an OWNER-only lever. The quota is derived from sizes now (khách chốt
	// 2026-09-18) and the import only carries sheet sizes — master data like the
	// SKU import — so it takes Master Data's "manage" like every other write here.
	materials := authd.Group("/materials")
	{
		materials.GET("", internalRead, h.ListMaterials)
		materials.GET("/import/template.xlsx", masterManage, h.DownloadMaterialTemplate)
		materials.POST("/import/preview", masterManage, h.MaterialImportPreview)
		materials.POST("/import/commit", masterManage, h.MaterialImportCommit)
		materials.GET("/:id", internalRead, h.GetMaterial)
		materials.POST("", masterManage, h.CreateMaterial)
		materials.PUT("/:id", masterManage, h.UpdateMaterial)
		materials.DELETE("/:id", adminOwner, masterManage, h.DeleteMaterial)
		materials.POST("/bulk-delete", adminOwner, masterManage, h.BulkDeleteMaterials)
	}

	skus := authd.Group("/skus")
	{
		skus.GET("", internalRead, h.ListSKUs)
		skus.GET("/:id", internalRead, h.GetSKU)
		skus.POST("", masterManage, h.CreateSKU)
		skus.PUT("/:id", masterManage, h.UpdateSKU)
		skus.DELETE("/:id", adminOwner, masterManage, h.DeleteSKU)
		skus.POST("/bulk-delete", adminOwner, masterManage, h.BulkDeleteSKUs)
		skus.POST("/bulk-active", masterManage, h.BulkSetSKUsActive)
		// Shipping declaration (weight, box size, value, HS code) in bulk: export
		// every SKU, fill, preview, commit the same file.
		skus.GET("/shipping/export.xlsx", masterManage, h.DownloadSKUShippingExport)
		skus.POST("/shipping/import/preview", masterManage, h.PreviewSKUShippingImport)
		skus.POST("/shipping/import/commit", masterManage, h.CommitSKUShippingImport)
	}

	// "Đơn vị gửi" (THE, GKE…): read by every internal screen that filters or
	// shows an order's forwarder; edited in Cài đặt with Master Data's "manage".
	// Deleting only ever removes a channel no order uses (the service checks), so
	// it needs no role on top.
	channels := authd.Group("/shipping-channels")
	{
		channels.GET("", internalRead, h.ListShippingChannels)
		channels.POST("", masterManage, h.CreateShippingChannel)
		channels.PUT("/:id", masterManage, h.UpdateShippingChannel)
		channels.DELETE("/:id", masterManage, h.DeleteShippingChannel)
	}

	// Orders. The order list/detail feed several screens (orders, CS lookup,
	// journeys, the ship queue, the dashboard) — any of them may read.
	orderRead := perm(view(models.FeatOrders), view(models.FeatCS), view(models.FeatJourneys),
		view(models.FeatDashboard), view(models.FeatShipQueue))
	ordersManage := perm(manage(models.FeatOrders))
	importManage := perm(manage(models.FeatImport))
	shipManage := perm(manage(models.FeatShipQueue))
	// Tracking is edited from the journeys board and from CS lookup.
	trackingManage := perm(manage(models.FeatJourneys), manage(models.FeatCS))
	orders := authd.Group("/orders")
	// Nơi sản xuất: mọi route /orders/:id/... của tài khoản bị giới hạn chỉ qua khi
	// đơn có phần ở batch nơi mình (404 nếu không). Route không có :id (danh sách,
	// import, quét, gửi hàng loạt) lọc / kiểm trong handler / service.
	orders.Use(h.SiteGuardOrder("id"))
	{
		orders.GET("", orderRead, h.ListOrders)
		orders.GET("/:id", orderRead, h.GetOrder)
		orders.GET("/:id/timeline", orderRead, h.OrderTimeline)
		orders.POST("", perm(manage(models.FeatImport), manage(models.FeatOrders)), h.CreateOrderDirect)
		orders.GET("/import/template.xlsx", importManage, h.DownloadOrderImportTemplate)
		// Items in the import-template layout (re-importable). Technician only —
		// re-checked in the service.
		orders.GET("/export/import-template.xlsx", orderRead, h.ExportItemsAsImportTemplate)
		orders.POST("/import", importManage, h.ImportOrders)
		orders.POST("/import/commit", importManage, h.CommitImport)
		// Edit / cancel / delete — authorization is also re-checked in the service.
		orders.PUT("/:id", ordersManage, h.UpdateOrder)
		orders.POST("/:id/cancel", ordersManage, h.CancelOrder)
		// Nút "Bảo hành": a NEW order linked to the old one (see services/warranty_service.go).
		// Who may press it is WarrantyPolicy.AllowedRoles, checked in the service
		// (PRODUCTION / QC hold no orders "manage" tick, so the route gate is read-only).
		orders.GET("/:id/warranty-info", orderRead, h.WarrantyInfo)
		orders.GET("/:id/warranties", orderRead, h.ListWarranties)
		orders.POST("/:id/warranty", orderRead, handlers.DenySiteRestricted(), h.CreateWarranty)
		orders.DELETE("/:id", adminOwner, ordersManage, h.DeleteOrder)
		orders.POST("/bulk-delete", adminOwner, ordersManage, h.BulkDeleteOrders)
		// Send QC-finished orders to THE. This is the step that ends the factory
		// flow and starts the shipping one; the packing-scan route below still
		// exists for stations that use it. ship-scan is the station flow (scan one
		// parcel, it ships); ship-to-carrier is the bulk fallback by order ids.
		orders.POST("/ship-to-carrier", shipManage, h.ShipOrdersToCarrier)
		orders.POST("/ship-scan", shipManage, h.ShipScannedOrder)
		// "Quét in label": scan an order / product tem, get the order + label state.
		// Read-only (prints through GET /:id/label/external), so reading is enough.
		orders.POST("/label-scan", orderRead, h.LabelScanOrder)
		// Pick an order's "Đơn vị gửi" — from the scan box (an unknown one must be
		// picked before printing) or the order page. Whoever runs the ship queue or
		// edits orders; re-checked in the service.
		orders.PUT("/:id/shipping-channel", perm(manage(models.FeatShipQueue), manage(models.FeatOrders)), h.SiteGuardShipOrder("id"), h.SetOrderShippingChannel)
		orders.PATCH("/:id/tracking", trackingManage, h.UpdateOrderTracking)
		// Bulk tracking assignment from the CS Excel: template → preview (dry run,
		// nothing written) → commit (only the confirmed assignments). Same guard as
		// the single-order edit — this is the same act, many rows at once.
		orders.GET("/tracking/import/template.xlsx", trackingManage, h.DownloadTrackingImportTemplate)
		orders.POST("/tracking/import", trackingManage, h.PreviewTrackingImport)
		orders.POST("/tracking/import/commit", trackingManage, h.CommitTrackingImport)
		// "Xuất Excel" of the journey board: every order matching its filter, in a
		// layout the import above accepts back once "Mã vận đơn" is filled. Reading
		// the board is enough — the file holds what the screen already shows.
		orders.GET("/tracking/export.xlsx", perm(view(models.FeatJourneys)), h.DownloadJourneyExport)
		// The shipment journey is read-only operational information — whoever
		// can open the order may see where its parcel is.
		orders.GET("/:id/tracking/events", orderRead, h.GetOrderTracking)
		// Pulling from the provider costs quota and rate limit, so it stays with
		// whoever owns tracking.
		orders.POST("/:id/tracking/sync", trackingManage, h.SyncOrderTracking)
		// THE integration around one order: what a send would do (preflight, no
		// money), the shipments it got, its label, and cancelling one (owner /
		// admin — it refunds or voids a paid label).
		orders.POST("/the/preflight", shipManage, h.PreflightTHE)
		orders.GET("/:id/the/shipments", orderRead, h.OrderTHEShipments)
		orders.GET("/:id/the/label", orderRead, h.SiteGuardShipOrder("id"), h.OrderTHELabel)
		// Label bought outside (link from the Excel import): downloaded server-side.
		orders.GET("/:id/label/external", orderRead, h.SiteGuardShipOrder("id"), h.OrderExternalLabel)
		// Needs the link gone (to switch to a THE label): same guard as editing the order.
		orders.DELETE("/:id/label/external", ordersManage, h.ClearOrderExternalLabel)
		// Ask THE now: drops a label THE has cancelled (read-only otherwise).
		// Có thể gỡ label THE đã huỷ, nên tài khoản bị giới hạn nơi sản xuất không
		// chạy được trên đơn còn phần ở xưởng khác.
		orders.POST("/:id/the/check", orderRead, h.SiteGuardShipOrder("id"), h.CheckOrderOnTHE)
		orders.POST("/:id/the/cancel", adminOwner, h.CancelOrderTHEShipment)
	}

	// Connection to THE's customer API (token, service, fallback phone). The
	// token is the factory's wallet and the setup is a developer's job: only
	// TECHNICIAN may read or change it (403 for everyone else, OWNER included).
	// Shipping a label reads the same config inside the server, so it is
	// unaffected by this guard.
	carrier := authd.Group("/carrier/the", middleware.RequireRoles(models.RoleTechnician))
	{
		carrier.GET("/config", h.GetCarrierConfig)
		carrier.PUT("/config", h.UpdateCarrierConfig)
		carrier.POST("/check", h.CheckCarrierConnection)
		carrier.POST("/service-rules/preview", h.PreviewCarrierServiceRules)
	}

	// Run one provider pass by hand instead of waiting for the scheduler.
	authd.POST("/tracking/sync", trackingManage, h.RunTrackingSync)
	// Pull the last-mile numbers (USPS…) THE has assigned since the label.
	authd.POST("/tracking/last-mile/sync", trackingManage, h.RunLastMileSync)
	authd.GET("/import-jobs", perm(view(models.FeatImport)), h.ListImportJobs)
	authd.GET("/import-jobs/:id", perm(view(models.FeatImport)), h.GetImportJob)

	// Master-data setup: import the factory's legacy operational spreadsheet to
	// seed Materials, SKUs and the SKU↔Material mapping (preview → commit).
	masterData := authd.Group("/master-data", masterManage)
	{
		masterData.GET("/template.xlsx", h.DownloadMasterTemplate)
		// The catalog as an import file: fill "Định mức" (declared quota per SKU ×
		// NVL) and import it straight back.
		masterData.GET("/export.xlsx", h.DownloadMasterExport)
		masterData.POST("/import/preview", h.MasterImportPreview)
		masterData.POST("/import/commit", h.MasterImportCommit)
		masterData.GET("/import-jobs", h.ListMasterImportJobs)
		masterData.GET("/import-jobs/:id", h.GetMasterImportJob)
		// Step 1 of the parent → child SKU setup: the parents themselves. Step 2
		// is the import above, whose "SKU cha" column files children under them.
		masterData.GET("/parents/template.xlsx", h.DownloadParentSKUTemplate)
		masterData.POST("/parents/import/preview", h.ParentSKUImportPreview)
		masterData.POST("/parents/import/commit", h.ParentSKUImportCommit)
	}

	// Order review / intake (Pending Review): orders are approved here before
	// they enter the design/production flow.
	reviewView := perm(view(models.FeatReview))
	reviewManage := perm(manage(models.FeatReview))
	review := authd.Group("/review/orders")
	{
		review.GET("", reviewView, h.ListReviewOrders)
		review.POST("/bulk-approve", reviewManage, h.BulkApproveReviewOrders)
		review.GET("/:id", reviewView, h.GetReviewOrder)
		review.POST("/:id/approve", reviewManage, h.ApproveReviewOrder)
		review.POST("/:id/reject", reviewManage, h.RejectReviewOrder)
		review.POST("/:id/request-correction", reviewManage, h.RequestReviewCorrection)
	}

	// Cancellation requests (resolve seller-submitted requests).
	cancelView := perm(view(models.FeatCancellations))
	cancelManage := perm(manage(models.FeatCancellations))
	cancellations := authd.Group("/cancellation-requests")
	{
		cancellations.GET("", cancelView, h.ListCancellationRequests)
		cancellations.GET("/resolved", cancelView, h.ListResolvedCancellations)
		cancellations.POST("/:id/approve", cancelManage, h.ApproveCancellation)
		cancellations.POST("/:id/reject", cancelManage, h.RejectCancellation)
		cancellations.GET("/items", cancelView, h.ListItemCancellationRequests)
		cancellations.POST("/items/:id/approve", cancelManage, h.ApproveItemCancellation)
		cancellations.POST("/items/:id/reject", cancelManage, h.RejectItemCancellation)
	}

	// Items (the orders screen is item-level) + design edits, which the design
	// queue and the review detail both make.
	itemRead := perm(view(models.FeatOrders), view(models.FeatDashboard))
	items := authd.Group("/items")
	// Nơi sản xuất: /items/:id chỉ qua khi sản phẩm có phần ở batch nơi mình.
	items.Use(h.SiteGuardItem("id"))
	{
		items.GET("", itemRead, h.ListItems)
		items.GET("/export.xlsx", itemRead, h.ExportItemsXLSX)
		items.GET("/:id", itemRead, h.GetItem)
		items.PATCH("/:id/design", perm(manage(models.FeatDesign), manage(models.FeatReview)), h.UpdateItemDesign)
	}
	// Sidebar badges — one request for all counters the caller's sidebar shows.
	// Open to every internal account: the counts are scoped by role inside, and
	// refusing here made a sidebar poll 403 every 30 seconds for the whole
	// session (silently — the badge treats any failure as "keep the old number").
	authd.GET("/action-counts", internalRead, h.ActionCounts)
	// Cảnh báo quá hạn (anh Kiên 19/12): thời gian SX theo nơi + số đếm cho banner.
	// Đọc: mọi tài khoản nội bộ (đếm theo nơi của tài khoản). Sửa: admin.
	authd.GET("/production-deadlines", internalRead, h.ProductionDeadlines)
	authd.PUT("/production-deadlines", adminOwner, h.SetProductionDeadline)
	authd.GET("/overdue-summary", internalRead, h.OverdueSummary)

	// Design queue. The material buckets also feed "tạo batch" on the batch
	// screen.
	designView := perm(view(models.FeatDesign))
	design := authd.Group("/design-queue")
	{
		design.GET("", designView, h.DesignQueue)
		design.POST("/set-ready", perm(manage(models.FeatDesign)), h.BulkSetDesignReady)
		design.GET("/materials", designView, h.DesignQueueMaterials)
		design.GET("/skus", designView, h.DesignQueueSKUs)
		design.GET("/downloadable", designView, h.DesignDownloadableItems)
		design.GET("/assets.zip", designView, h.DownloadDesignAssetsZip)
		design.GET("/material-buckets", perm(view(models.FeatDesign), manage(models.FeatBatches)), h.MaterialBuckets)
		design.GET("/material/:materialId/items", perm(view(models.FeatDesign), manage(models.FeatBatches)), h.DesignReadyItemsForMaterial)
	}

	// Batches: the batch screen creates them (and their print/cut links); the
	// production board drives their status; scrapping a ruined sheet is its own
	// tick, held by the floor and QC rather than whoever groups batches.
	batchRead := perm(view(models.FeatBatches), view(models.FeatProduction))
	batchManage := perm(manage(models.FeatBatches))
	batches := authd.Group("/batches")
	// Nơi sản xuất: /batches/:id/... chỉ qua khi batch thuộc nơi mình (404 nếu
	// không) — chi tiết, nhật ký, file in / cắt, chuyển chặng, huỷ tấm hỏng.
	batches.Use(h.SiteGuardBatch("id"))
	{
		batches.GET("", perm(view(models.FeatBatches), view(models.FeatProduction), view(models.FeatDashboard)), h.ListBatches)
		// Bảng sản xuất: số batch mỗi chặng (ô Trạng thái + dòng tách ở đầu cột) và
		// danh sách chọn của ô lọc lấy từ chính các batch. Cùng quyền với danh sách.
		batches.GET("/stage-counts", perm(view(models.FeatBatches), view(models.FeatProduction), view(models.FeatDashboard)), h.BatchStageCounts)
		batches.GET("/filter-options", perm(view(models.FeatBatches), view(models.FeatProduction), view(models.FeatDashboard)), h.BatchFilterOptions)
		batches.GET("/:id", batchRead, h.GetBatch)
		batches.GET("/:id/timeline", batchRead, h.BatchTimeline)
		batches.GET("/:id/production-template.xlsx", batchRead, h.ExportProductionTemplate)
		batches.GET("/:id/assets.zip", batchRead, h.DownloadBatchAssetsZip)
		batches.POST("", batchManage, h.CreateBatch)
		// Tự gom cả pool design-ready thành batch theo NVL + định mức: hệ thống
		// tự chọn sản phẩm và tự sinh mã, người vận hành chỉ bấm một nút.
		batches.POST("/auto", batchManage, h.AutoCreateBatches)
		// Bàn làm việc Excel của designer: xuất mỗi dòng một batch (Batch ID bất
		// biến + mã + link hiện tại), điền link in/cắt rồi upload lại theo cặp
		// preview → commit. Cùng quyền với sửa link thủ công.
		batches.GET("/links/export.xlsx", batchManage, h.ExportBatchLinksXLSX)
		batches.POST("/links/import/preview", batchManage, h.PreviewBatchLinkImport)
		batches.POST("/links/import/commit", batchManage, h.CommitBatchLinkImport)
		// Thao tác theo lô (anh Kiên 18/12): file mẫu 2 cột gắn link, xuất Excel
		// nhiều batch (cùng quyền với xuất một batch), xoá nhiều batch (cùng quyền
		// với xoá một batch). Batch nơi khác: service coi như không có.
		batches.GET("/links/sample.xlsx", batchManage, h.BatchLinkSampleXLSX)
		batches.GET("/export-detail.xlsx", batchRead, h.ExportBatchesDetailXLSX)
		batches.POST("/bulk-delete/preview", batchManage, h.PreviewBulkDeleteBatches)
		batches.POST("/bulk-delete", batchManage, h.BulkDeleteBatches)
		batches.PATCH("/:id/links", batchManage, h.SetBatchLink)
		// PUT thay cả CẶP link in+cắt nguyên tử (một transaction, fan-out cả hai).
		batches.PUT("/:id/links", batchManage, h.SetBatchLinkPair)
		// Delete mirrors create: the team that groups batches un-groups a
		// mistaken one. The service only ever deletes a batch production has not
		// touched, so this is "undo create", not data destruction.
		batches.DELETE("/:id", batchManage, h.DeleteBatch)
		// Bỏ khỏi batch: xoá batch thu nhỏ cho một vài mã chưa sản xuất (anh Kiên
		// 01/12) — cùng đội, cùng quyền với xoá.
		batches.POST("/:id/remove-items", batchManage, h.RemoveBatchItems)
		batches.PATCH("/:id/status", perm(manage(models.FeatProduction)), h.UpdateBatchStatus)
		// Huỷ batch: ngược lại với xoá. Xoá là undo của lệnh gom (chưa ai đụng
		// vào, xoá sạch dấu vết); huỷ là ghi nhận một tấm đã in/cắt hỏng thật.
		batches.POST("/:id/scrap", perm(manage(models.FeatBatchScrap)), h.ScrapBatch)
		// Nơi sản xuất (anh Kiên 08/12): admin chuyển một / nhiều batch sang xưởng
		// khác. Tài khoản bị giới hạn nơi không bao giờ là admin (models.RoleCanHaveSite).
		batches.PATCH("/production-site", adminOwner, h.SetBatchProductionSite)
	}

	// QC. "Xem" is scanning to look an item up; "Thao tác" is the verdict.
	qc := authd.Group("/qc")
	{
		qc.POST("/scan", perm(view(models.FeatQC)), h.QCScan)
		qc.POST("/scan-order", perm(view(models.FeatQC)), h.QCScanOrder)
		qc.POST("/pass", perm(manage(models.FeatQC)), h.QCPass)
		qc.POST("/fail", perm(manage(models.FeatQC)), h.QCFail)
		// Hạ QC (bấm nhầm) chặt hơn: cần thêm vai trò OWNER/ADMIN. Nó mở lại một
		// cửa đã đóng, và ranh giới giữa "bấm nhầm" với "hàng hỏng nhưng ngại làm
		// thủ tục huỷ" là thứ phải có người chịu trách nhiệm.
		qc.POST("/undo", adminOwner, perm(manage(models.FeatQC)), h.QCUndoPass)
		// Làm lại tại chỗ (hàng QC fail đã in LẺ xong, không gom batch mới): cùng
		// bar với hạ QC — nó cũng mở lại một cửa đã đóng, và "tấm này đã in lẻ
		// thật" phải có người chịu trách nhiệm xác nhận. Service kiểm lại lần nữa.
		qc.POST("/rework-inplace", adminOwner, perm(manage(models.FeatQC)), h.QCReworkInPlace)
		// Kết quả QC: đọc-only; màn Chờ gửi hàng cũng dựa vào nó để biết đơn nào
		// đã QC đủ để lấy hàng.
		qc.GET("/results", perm(view(models.FeatQCResults), view(models.FeatShipQueue)), h.QCResults)
	}

	// Chuyển sang hoàn thiện (anh Kiên 21/12/2026): người bê hàng từ khu cắt sang khu
	// hoàn thiện quét tem sản phẩm. Tổ sản xuất (khu cắt) và tổ QC (khu hoàn thiện)
	// đều dùng: xem bằng "Xem" của Bảng sản xuất hoặc Quét QC, quét bằng "Thao tác"
	// của một trong hai — không thêm tick mới nên không ai phải cấp lại quyền.
	finishing := authd.Group("/finishing")
	{
		finishing.GET("", perm(view(models.FeatProduction), view(models.FeatQC)), h.FinishingBoard)
		finishing.GET("/summary", perm(view(models.FeatProduction), view(models.FeatQC)), h.FinishingSummary)
		finishing.POST("/scan", perm(manage(models.FeatProduction), manage(models.FeatQC)), h.FinishingScan)
		finishing.POST("/bulk", perm(manage(models.FeatProduction), manage(models.FeatQC)), h.FinishingBulk)
	}

	// Giỏ chờ: đơn nhiều sản phẩm gom ở giỏ tới khi đủ. Người QC tạo giỏ ở trạm QC,
	// người nhặt hàng (tổ gửi hàng) bó đủ rồi quét xác nhận xoá giỏ — nên cả hai
	// màn Quét QC và Chờ gửi hàng đều dùng được.
	basketView := perm(view(models.FeatQC), view(models.FeatShipQueue))
	basketManage := perm(manage(models.FeatQC), manage(models.FeatShipQueue))
	baskets := authd.Group("/baskets")
	{
		baskets.GET("", basketView, h.ListBaskets)
		baskets.GET("/order/:id", basketView, h.SiteGuardOrder("id"), h.BasketForOrder)
		baskets.POST("/lookup", basketView, h.LookupBasket)
		baskets.POST("", basketManage, h.CreateBasket)
		baskets.POST("/:id/release", basketManage, h.SiteGuardBasket("id"), h.ReleaseBasket)
	}

	// Packing (the older station flow, still reachable off-menu) belongs to
	// the ship queue.
	packing := authd.Group("/packing")
	{
		packing.POST("/scan", shipManage, h.PackingScan)
		packing.GET("/order/:id", perm(view(models.FeatShipQueue)), h.SiteGuardOrder("id"), h.GetOrderPackage)
	}

	// Handoffs — creating one is the ship queue's / journeys board's job;
	// listing is read-only (the dashboard shows a handoff KPI).
	handoffs := authd.Group("/handoffs")
	{
		handoffManage := perm(manage(models.FeatShipQueue), manage(models.FeatJourneys))
		handoffs.POST("", handoffManage, h.CreateHandoff)
		handoffs.GET("", perm(view(models.FeatShipQueue), view(models.FeatJourneys), view(models.FeatDashboard)), h.ListHandoffs)
		handoffs.POST("/:id/ship", handoffManage, h.SiteGuardHandoff("id"), h.MarkHandoffShipped)
	}

	// Notes / required attention.
	notesManage := perm(manage(models.FeatNotes))
	notes := authd.Group("/notes")
	{
		notes.POST("", notesManage, h.CreateNote)
		notes.GET("", perm(view(models.FeatNotes), view(models.FeatDashboard)), h.ListNotes)
		notes.GET("/:id", perm(view(models.FeatNotes)), h.GetNote)
		notes.PUT("/:id", notesManage, h.UpdateNote)
		notes.DELETE("/:id", notesManage, h.DeleteNote)
		notes.POST("/bulk-delete", notesManage, h.BulkDeleteNotes)
	}

	// Seller view (seller only — high-level status, no internal detail).
	seller := authd.Group("/seller", middleware.RequireRoles(models.RoleSeller))
	{
		seller.GET("/orders", h.SellerOrders)
		seller.GET("/orders/:id", h.SellerOrderDetail)
		// Where is my parcel — the same journey ops sees, scoped to the seller's
		// own orders (ownership is enforced in the service).
		seller.GET("/orders/:id/tracking/events", h.GetSellerOrderTracking)
		// What happened to my order before it became a parcel — the order-level
		// status trail (review decision, production, hand-off, cancellation).
		seller.GET("/orders/:id/history", h.SellerOrderHistory)
		// Seller may edit their own order while it is still in review.
		seller.PUT("/orders/:id", h.SellerUpdateOrder)
		// Seller self-upload: seller_id is forced to the authenticated seller.
		seller.GET("/orders/import/template.xlsx", h.DownloadOrderImportTemplate)
		seller.POST("/orders/import", h.SellerImportOrders)
		seller.POST("/orders/import/commit", h.SellerCommitImport)
		seller.POST("/orders/:id/cancel", h.SellerCancelOrder)
		seller.POST("/orders/:id/cancellation-request", h.SellerRequestCancellation)
		seller.POST("/orders/:id/items/:item_id/cancel", h.SellerCancelOrderItem)
		seller.POST("/orders/:id/items/:item_id/cancellation-request", h.SellerRequestItemCancellation)
	}

	return r
}
