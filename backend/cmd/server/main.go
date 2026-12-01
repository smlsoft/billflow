package main

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"billflow/internal/config"
	"billflow/internal/database"
	"billflow/internal/handlers"
	"billflow/internal/jobs"
	"billflow/internal/middleware"
	"billflow/internal/models"
	"billflow/internal/repository"
	"billflow/internal/services/ai"
	"billflow/internal/services/anomaly"
	"billflow/internal/services/artifact"
	"billflow/internal/services/catalog"
	emailservice "billflow/internal/services/email"
	"billflow/internal/services/emailalert"
	"billflow/internal/services/events"
	"billflow/internal/services/googledrive"
	"billflow/internal/services/insight"
	lineservice "billflow/internal/services/line"
	"billflow/internal/services/mapper"
	"billflow/internal/services/media"
	"billflow/internal/services/mistral"
	"billflow/internal/services/shippingcheck"
	"billflow/internal/services/sml"
	telegramservice "billflow/internal/services/telegram"
	"billflow/internal/worker"
)

func main() {
	cfg := config.Load()

	// Logger
	var logger *zap.Logger
	var err error
	if cfg.Env == "production" {
		logger, err = zap.NewProduction()
	} else {
		logger, err = zap.NewDevelopment()
	}
	if err != nil {
		log.Fatal("init logger:", err)
	}
	defer logger.Sync()

	// Database
	db, err := database.Connect(cfg.DatabaseURL)
	if err != nil {
		logger.Fatal("database connect", zap.Error(err))
	}
	defer db.Close()

	seedAdminUser(db, logger)

	// On boot, fail any outgoing chat_messages stuck in 'pending' for >5 min.
	// These rows happen when the server crashes mid-send; without cleanup they
	// stay "กำลังส่ง…" in the UI forever. 5min covers slow LINE Push without
	// false positives for normal traffic (Reply/Push complete in ms).
	if res, err := db.Exec(
		`UPDATE chat_messages
		   SET delivery_status = 'failed',
		       delivery_error  = COALESCE(NULLIF(delivery_error, ''), 'server restart or send timeout')
		 WHERE direction = 'outgoing'
		   AND delivery_status = 'pending'
		   AND created_at < NOW() - INTERVAL '5 minutes'`,
	); err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			logger.Info("startup_pending_cleanup", zap.Int64("rows", n))
		}
	} else {
		logger.Warn("startup pending cleanup", zap.Error(err))
	}

	// Repositories
	userRepo := repository.NewUserRepo(db)
	billRepo := repository.NewBillRepo(db)
	mappingRepo := repository.NewMappingRepo(db)
	insightRepo := repository.NewInsightRepo(db)
	platformRepo := repository.NewPlatformMappingRepo(db)
	auditLogRepo := repository.NewAuditLogRepo(db)
	catalogRepo := repository.NewSMLCatalogRepo(db)
	aliasRepo := repository.NewMarketplaceAliasRepo(db)
	artifactRepo := repository.NewBillArtifactRepo(db)
	channelDefaultRepo := repository.NewChannelDefaultRepo(db)
	docCounterRepo := repository.NewDocCounterRepo(db)
	creditCardReportRepo := repository.NewCreditCardReportRepo(db)
	creditCardReportRepo.SetArtifactRoot(cfg.ArtifactsDir)
	chatConvRepo := repository.NewChatConversationRepo(db)
	chatMessageRepo := repository.NewChatMessageRepo(db)
	chatMediaRepo := repository.NewChatMediaRepo(db, cfg.ArtifactsDir, cfg.ArtifactsMaxBytes)
	chatQuickReplyRepo := repository.NewChatQuickReplyRepo(db)
	chatNoteRepo := repository.NewChatNoteRepo(db)
	chatTagRepo := repository.NewChatTagRepo(db)
	lineOARepo := repository.NewLineOAAccountRepo(db)
	appSettingsRepo := repository.NewAppSettingsRepo(db)
	aiUsageRepo := repository.NewAIUsageRepo(db)
	emailFailureRepo := repository.NewEmailIngestionFailureRepo(db)
	marketplaceEmailGroupRepo := repository.NewMarketplaceEmailGroupRepo(db)
	googleDriveExportRepo := repository.NewGoogleDriveEmailExportRepo(db)
	if err := appSettingsRepo.ApplyToConfig(cfg); err != nil {
		logger.Warn("apply DB instance settings", zap.Error(err))
	}
	if n, err := billRepo.BackfillShopeePurchaseDiscounts(); err != nil {
		logger.Warn("startup shopee purchase discount backfill failed", zap.Error(err))
	} else if n > 0 {
		logger.Info("startup shopee purchase discount backfilled", zap.Int("bills", n))
	}
	if n, err := billRepo.BackfillShopeePurchasePaymentSummaries(); err != nil {
		logger.Warn("startup shopee purchase payment summary backfill failed", zap.Error(err))
	} else if n > 0 {
		logger.Info("startup shopee purchase payment summary backfilled", zap.Int("bills", n))
	}
	smlReadiness := sml.NewReadinessChecker(sml.PartyConfig{
		BaseURL:    cfg.ShopeeSMLURL,
		GUID:       cfg.ShopeeSMLGUID,
		Provider:   cfg.ShopeeSMLProvider,
		ConfigFile: cfg.ShopeeSMLConfigFile,
		Database:   cfg.ShopeeSMLDatabase,
	}, logger)
	setupH := handlers.NewSetupHandler(db, cfg, appSettingsRepo, auditLogRepo, smlReadiness, logger)

	// Services
	aiClient := ai.NewClient(cfg.OpenRouterAPIKey, cfg.OpenRouterModel, cfg.OpenRouterFallback, cfg.OpenRouterAudioModel).
		WithAppAttribution(cfg.OpenRouterAppTitle, cfg.OpenRouterAppReferer).
		WithUsageLogger(aiUsageRepo)
	mapperSvc := mapper.New(mappingRepo)
	anomalySvc := anomaly.New(billRepo).WithCustomerLookup(billRepo)
	insightSvc := insight.New(aiClient)
	artifactSvc := artifact.New(cfg.ArtifactsDir, cfg.ArtifactsMaxBytes, artifactRepo, logger)
	if stats, err := artifactSvc.BackfillLazadaEmailSellerNames(billRepo, auditLogRepo); err != nil {
		logger.Warn("startup lazada email seller backfill failed", zap.Error(err))
	} else if stats.Updated > 0 || stats.ReadErrors > 0 {
		logger.Info("startup lazada email seller backfill checked",
			zap.Int("scanned", stats.Scanned),
			zap.Int("updated", stats.Updated),
			zap.Int("missing_artifact", stats.MissingArtifact),
			zap.Int("missing_seller", stats.MissingSeller),
			zap.Int("read_errors", stats.ReadErrors),
		)
	}
	pool := worker.New()

	// Shopee SML 248 REST clients — saleorder (default sale path), saleinvoice
	// (kept for admins who pin endpoint='saleinvoice' on a channel) + purchaseorder.
	// CustCode is filled at request time from channel_defaults — see handlers/bills.go.
	invoiceClient := sml.NewInvoiceClient(sml.InvoiceConfig{
		BaseURL:    cfg.ShopeeSMLURL,
		GUID:       cfg.ShopeeSMLGUID,
		Provider:   cfg.ShopeeSMLProvider,
		ConfigFile: cfg.ShopeeSMLConfigFile,
		Database:   cfg.ShopeeSMLDatabase,
		DocFormat:  cfg.ShopeeSMLDocFormat,
		SaleCode:   cfg.ShopeeSMLSaleCode,
		BranchCode: cfg.ShopeeSMLBranchCode,
		WHCode:     cfg.ShopeeSMLWHCode,
		ShelfCode:  cfg.ShopeeSMLShelfCode,
		UnitCode:   cfg.ShopeeSMLUnitCode,
		VATType:    cfg.ShopeeSMLVATType,
		VATRate:    cfg.ShopeeSMLVATRate,
		DocTime:    cfg.ShopeeSMLDocTime,
	}, logger)
	saleOrderClient := sml.NewSaleOrderClient(sml.SaleOrderConfig{
		BaseURL:    cfg.ShopeeSMLURL,
		GUID:       cfg.ShopeeSMLGUID,
		Provider:   cfg.ShopeeSMLProvider,
		ConfigFile: cfg.ShopeeSMLConfigFile,
		Database:   cfg.ShopeeSMLDatabase,
		DocFormat:  cfg.ShopeeSMLDocFormat,
		SaleCode:   cfg.ShopeeSMLSaleCode,
		BranchCode: cfg.ShopeeSMLBranchCode,
		WHCode:     cfg.ShopeeSMLWHCode,
		ShelfCode:  cfg.ShopeeSMLShelfCode,
		UnitCode:   cfg.ShopeeSMLUnitCode,
		VATType:    cfg.ShopeeSMLVATType,
		VATRate:    cfg.ShopeeSMLVATRate,
		DocTime:    cfg.ShopeeSMLDocTime,
	}, logger)
	productClient := sml.NewProductClient(
		cfg.ShopeeSMLURL,
		cfg.ShopeeSMLGUID,
		cfg.ShopeeSMLProvider,
		cfg.ShopeeSMLConfigFile,
		cfg.ShopeeSMLDatabase,
		logger,
	)
	poClient := sml.NewPurchaseOrderClient(sml.PurchaseOrderConfig{
		BaseURL:    cfg.ShopeeSMLURL,
		GUID:       cfg.ShopeeSMLGUID,
		Provider:   cfg.ShopeeSMLProvider,
		ConfigFile: cfg.ShopeeSMLConfigFile,
		Database:   cfg.ShopeeSMLDatabase,
		DocFormat:  cfg.ShippedSMLDocFormat,
		SaleCode:   cfg.ShopeeSMLSaleCode,
		BranchCode: cfg.ShopeeSMLBranchCode,
		WHCode:     cfg.ShopeeSMLWHCode,
		ShelfCode:  cfg.ShopeeSMLShelfCode,
		UnitCode:   cfg.ShopeeSMLUnitCode,
		VATType:    cfg.ShopeeSMLVATType,
		VATRate:    cfg.ShopeeSMLVATRate,
		DocTime:    cfg.ShopeeSMLDocTime,
	}, logger)

	// SML party cache — fetches all customer + supplier records from SML 248
	// at boot, refreshes every 6 h. Powers the /settings/channels picker.
	partyClient := sml.NewPartyClient(sml.PartyConfig{
		BaseURL:    cfg.ShopeeSMLURL,
		GUID:       cfg.ShopeeSMLGUID,
		Provider:   cfg.ShopeeSMLProvider,
		ConfigFile: cfg.ShopeeSMLConfigFile,
		Database:   cfg.ShopeeSMLDatabase,
	}, logger)
	partyCache := sml.NewPartyCache(partyClient, logger)
	partyCache.Start(context.Background())
	docNoClient := sml.NewDocNoClient(sml.PartyConfig{
		BaseURL:  cfg.ShopeeSMLURL,
		GUID:     cfg.ShopeeSMLGUID,
		Database: cfg.ShopeeSMLDatabase,
	}, logger)

	// SML warehouse cache — powers the Bill Detail send dialog warehouse/shelf
	// pickers. If the SML v4 warehouse service is not deployed yet, startup
	// continues and the UI can still fall back to manual code entry.
	warehouseClient := sml.NewWarehouseClient(sml.PartyConfig{
		BaseURL:    cfg.ShopeeSMLURL,
		GUID:       cfg.ShopeeSMLGUID,
		Provider:   cfg.ShopeeSMLProvider,
		ConfigFile: cfg.ShopeeSMLConfigFile,
		Database:   cfg.ShopeeSMLDatabase,
	}, logger)
	warehouseCache := sml.NewWarehouseCache(warehouseClient, logger)
	warehouseCache.Start(context.Background())

	// SML catalog services for Shopee email smart matching
	smlHeaders := map[string]string{
		"guid":           cfg.ShopeeSMLGUID,
		"provider":       cfg.ShopeeSMLProvider,
		"configFileName": cfg.ShopeeSMLConfigFile,
		"databaseName":   cfg.ShopeeSMLDatabase,
	}
	catalogSvc := catalog.NewSMLCatalogService(catalogRepo, cfg.ShopeeSMLURL, smlHeaders, logger)
	embSvc := catalog.NewEmbeddingService(cfg.OpenRouterAPIKey).
		WithAppAttribution(cfg.OpenRouterAppTitle, cfg.OpenRouterAppReferer).
		WithUsageLogger(aiUsageRepo)
	catalogIdx := catalog.NewCatalogIndex()
	// Load existing embeddings into memory in the background. This can be
	// expensive after a full catalog sync, so it must not block HTTP startup.
	go func() {
		if err := catalogIdx.Reload(catalogRepo); err != nil {
			logger.Warn("catalog: reload index at startup", zap.Error(err))
			return
		}
		logger.Info("catalog: index loaded", zap.Int("size", catalogIdx.Size()))
	}()

	// Telegram service — admin alert notifications (disk, IMAP, SML failures, tunnel drift).
	telegramSvc := telegramservice.New(cfg.TelegramBotToken, cfg.TelegramChatID)
	if cfg.TelegramBotToken != "" && cfg.TelegramChatID != "" {
		logger.Info("Telegram alert service initialized", zap.String("chat_id", cfg.TelegramChatID))
	} else {
		logger.Warn("Telegram alert service disabled — TELEGRAM_BOT_TOKEN or TELEGRAM_CHAT_ID not set")
	}

	// Multi-OA registry. Seeds a default OA from LINE_* env vars on first boot
	// (when line_oa_accounts is empty) so existing single-OA installs keep
	// working without admin intervention.
	lineRegistry := lineservice.NewRegistry(lineOARepo, logger)
	if empty, _ := lineOARepo.IsEmpty(); empty {
		if cfg.LineChannelSecret != "" && cfg.LineChannelAccessToken != "" {
			seed := &models.LineOAAccount{
				Name:               "Default (from .env)",
				ChannelSecret:      cfg.LineChannelSecret,
				ChannelAccessToken: cfg.LineChannelAccessToken,
				AdminUserID:        cfg.LineAdminUserID,
				Greeting:           cfg.LineGreeting,
				Enabled:            true,
			}
			if err := lineOARepo.Create(seed); err != nil {
				logger.Warn("seed default LINE OA failed", zap.Error(err))
			} else {
				logger.Info("seeded default LINE OA from env",
					zap.String("oa_id", seed.ID),
					zap.String("name", seed.Name))
			}
		}
	}
	if err := lineRegistry.Reload(); err != nil {
		logger.Warn("LINE OA registry initial reload failed", zap.Error(err))
	}

	// Email service — multi-account coordinator. Reads imap_accounts table
	// at boot, spawns one poller goroutine per enabled row. Admin edits
	// flow back through ReloadAccount/RemoveAccount via the settings API.
	imapAccountRepo := repository.NewImapAccountRepo(db)
	imapPollJobRepo := repository.NewIMAPPollJobRepo(db)
	if n, err := imapPollJobRepo.RecoverInterrupted(); err != nil {
		logger.Warn("recover interrupted imap poll jobs failed", zap.Error(err))
	} else if n > 0 {
		logger.Warn("recovered interrupted imap poll jobs", zap.Int64("jobs", n))
	}
	imapProcessors := &emailservice.Processors{
		Attachment:    nil, // wired below once emailH is built
		ShopeeOrder:   nil,
		ShopeeShipped: nil,
	}
	imapCoordinator := emailservice.NewCoordinator(imapAccountRepo, imapPollJobRepo, imapProcessors, telegramSvc, logger)

	// Mistral OCR service (optional — used for PDF extraction)
	ocrClient := mistral.New(cfg.MistralAPIKey)

	// JWT
	middleware.SetJWTSecret(cfg.JWTSecret)

	// Gin
	if cfg.Env == "production" {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(middleware.Logger(logger))

	// CORS
	r.Use(func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Authorization,Content-Type")
		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	})

	// Health
	r.GET("/health", func(c *gin.Context) {
		dbStatus := "ok"
		if err := db.PingContext(c.Request.Context()); err != nil {
			dbStatus = "error: " + err.Error()
		}
		status := "ok"
		if dbStatus != "ok" {
			status = "degraded"
		}
		c.JSON(http.StatusOK, gin.H{
			"status":   status,
			"env":      cfg.Env,
			"database": dbStatus,
		})
	})

	// Handlers
	authH := handlers.NewAuthHandler(userRepo, cfg.JWTExpireHours, logger)
	smlBulkJobRepo := repository.NewSMLBulkJobRepo(db)
	googleDriveExportSvc := googledrive.NewEmailExportService(
		cfg, appSettingsRepo, billRepo, artifactRepo, artifactSvc, googleDriveExportRepo, auditLogRepo, logger,
	)
	googleDriveExportSvc.RecoverInterrupted()
	billH := handlers.NewBillHandler(billRepo, userRepo, mapperSvc, invoiceClient, saleOrderClient, poClient, docNoClient, cfg, telegramSvc, auditLogRepo, catalogRepo, channelDefaultRepo, docCounterRepo, smlBulkJobRepo, artifactSvc, warehouseCache, smlReadiness, appSettingsRepo, logger)
	billH.SetMarketplaceAliasRepo(aliasRepo)
	billH.SetMarketplaceEmailGroupRepo(marketplaceEmailGroupRepo)
	billH.SetGoogleDriveExportService(googleDriveExportSvc)
	billH.RecoverInterruptedBulkSendJobs()
	creditCardReportH := handlers.NewCreditCardReportHandler(creditCardReportRepo, billRepo, auditLogRepo, logger)
	mappingH := handlers.NewMappingHandler(mappingRepo, mapperSvc, catalogRepo, auditLogRepo, logger)
	dashH := handlers.NewDashboardHandler(billRepo, insightRepo, chatConvRepo, imapAccountRepo, lineOARepo, insightSvc, logger)
	dashH.SetSMLReadiness(smlReadiness)
	imapConfigured := false
	if accs, err := imapAccountRepo.ListEnabled(); err == nil && len(accs) > 0 {
		imapConfigured = true
	}
	dashH.SetConfigStatus(
		cfg.LineChannelSecret != "" && cfg.LineChannelAccessToken != "",
		imapConfigured,
		cfg.ShopeeSMLURL != "",
		cfg.OpenRouterAPIKey != "",
		cfg.AutoConfirmThreshold,
	)
	// Media signer for /public/media/:id?t=<token>. Falls back to JWT_SECRET
	// when MEDIA_SIGNING_KEY is empty so single-secret deployments work.
	mediaKey := cfg.MediaSigningKey
	if mediaKey == "" {
		mediaKey = cfg.JWTSecret
	}
	mediaSigner := media.NewSigner(mediaKey)

	// In-process pub/sub for SSE — webhook handlers + admin actions Publish,
	// /api/admin/events subscribers stream events to admin browsers.
	eventBroker := events.NewBroker()

	lineH := handlers.NewLineHandler(lineRegistry, chatConvRepo, chatMessageRepo, chatMediaRepo, auditLogRepo, pool, cfg, eventBroker, logger)
	chatInboxH := handlers.NewChatInboxHandler(chatConvRepo, chatMessageRepo, chatMediaRepo, billRepo, auditLogRepo, lineRegistry, aiClient, ocrClient, mediaSigner, eventBroker, cfg.PublicBaseURL, logger)
	publicMediaH := handlers.NewPublicMediaHandler(chatMediaRepo, mediaSigner, logger)
	sseH := handlers.NewSSEHandler(eventBroker, mediaSigner)
	alertStore := emailalert.NewStore(db, cfg.JWTSecret)
	alertService := emailalert.NewService(alertStore, emailalert.SMTP{}, logger)
	emailAlertH := handlers.NewEmailAlertHandler(alertStore, logger)
	shippingStore := shippingcheck.NewStore(db)
	shippingCheckH := handlers.NewShippingCheckHandler(shippingStore, artifactRepo, artifactSvc, logger)
	emailH := handlers.NewEmailHandler(aiClient, ocrClient, mapperSvc, anomalySvc, billRepo, auditLogRepo, telegramSvc, cfg.AutoConfirmThreshold, logger)
	emailH.SetCatalogServices(catalogSvc, embSvc, catalogIdx, catalogRepo)
	emailH.SetMarketplaceAliasRepo(aliasRepo)
	emailH.SetChannelDefaults(channelDefaultRepo)
	emailH.SetArtifactService(artifactSvc)
	emailH.SetShippingCheckStore(shippingStore)
	emailH.SetEmailIngestionFailureRepo(emailFailureRepo)
	emailH.SetMarketplaceEmailGroupRepo(marketplaceEmailGroupRepo)
	catalogH := handlers.NewCatalogHandler(catalogSvc, embSvc, catalogIdx, catalogRepo, productClient, auditLogRepo, appSettingsRepo, cfg, cfg.AutoConfirmThreshold, logger)
	catalogH.SetWarehouseCache(warehouseCache)
	go func() {
		time.Sleep(3 * time.Second)
		started, err := catalogH.StartEmbedAll("startup_auto_resume")
		if err != nil {
			logger.Warn("catalog auto-resume skipped", zap.Error(err))
			return
		}
		if started {
			logger.Info("catalog auto-resume started")
		}
	}()
	importH := handlers.NewImportHandler(platformRepo, mapperSvc, anomalySvc, saleOrderClient, billRepo, channelDefaultRepo, docCounterRepo, cfg, cfg.AutoConfirmThreshold, logger)
	shopeeH := handlers.NewShopeeImportHandler(db, billRepo, mappingRepo, auditLogRepo, cfg, channelDefaultRepo, catalogSvc, embSvc, catalogIdx, catalogRepo, logger)
	shopeeH.SetArtifactService(artifactSvc)
	lazadaH := handlers.NewLazadaImportHandler(billRepo, mappingRepo, auditLogRepo, cfg, channelDefaultRepo, catalogSvc, embSvc, catalogIdx, catalogRepo, logger)
	lazadaH.SetArtifactService(artifactSvc)
	tiktokH := handlers.NewTikTokImportHandler(billRepo, mappingRepo, auditLogRepo, cfg, channelDefaultRepo, catalogSvc, embSvc, catalogIdx, catalogRepo, logger)
	tiktokH.SetArtifactService(artifactSvc)
	aliasH := handlers.NewMarketplaceAliasHandler(aliasRepo, catalogRepo, auditLogRepo, logger)
	settingsH := handlers.NewSettingsHandler(platformRepo, logger)
	instanceSettingsH := handlers.NewInstanceSettingsHandler(appSettingsRepo, cfg, logger)
	googleDriveExportH := handlers.NewGoogleDriveExportHandler(googleDriveExportSvc)
	imapSettingsH := handlers.NewIMAPSettingsHandler(imapAccountRepo, imapPollJobRepo, imapCoordinator, emailFailureRepo, auditLogRepo, logger)
	channelDefaultsH := handlers.NewChannelDefaultsHandler(channelDefaultRepo, auditLogRepo, logger)
	smlPartyH := handlers.NewSMLPartyHandler(partyCache, partyClient, auditLogRepo, logger)
	smlPartyH.SetSMLConfig(cfg.ShopeeSMLURL, cfg.ShopeeSMLGUID, cfg.ShopeeSMLDatabase)
	smlWarehouseH := handlers.NewSMLWarehouseHandler(warehouseCache, logger)
	logH := handlers.NewLogHandler(auditLogRepo, logger)
	aiUsageH := handlers.NewAIUsageHandler(aiUsageRepo, logger)
	userSettingsH := handlers.NewUserSettingsHandler(userRepo, auditLogRepo, logger)

	// Webhooks (no auth)
	// Webhook routes:
	//   /webhook/line/:oaId  → multi-OA URL (admin pastes from /settings/line-oa)
	//   /webhook/line        → legacy single-OA fallback (resolves via Destination → Any())
	r.POST("/webhook/line/:oaId", lineH.Webhook)
	r.POST("/webhook/line", lineH.Webhook)

	// Public media endpoint — NO JWT, the HMAC token IS the auth.
	// LINE servers fetch this URL to deliver image messages to customers.
	r.GET("/public/media/:mediaID", publicMediaH.Serve)

	// Shopee Open API OAuth callback — NO JWT. Auth is the short-lived
	// state generated by POST /api/shopee-api/auth-url.
	r.GET("/api/shopee-api/callback", shopeeH.APICallback)

	// SSE stream — NO JWT, the ?t=<token> query param IS the auth (since
	// EventSource doesn't support custom headers). Admin first calls
	// POST /api/admin/events/token (JWT-authenticated, see below) to get a
	// short-lived signed token, then opens EventSource with ?u=<userID>&t=<token>.
	r.GET("/api/admin/events", sseH.Stream)

	// Auth (rate-limited: 10 req/min per IP)
	r.POST("/api/auth/login", middleware.AuthRateLimit(10, time.Minute), authH.Login)

	// Protected routes
	api := r.Group("/api", middleware.Auth())
	{
		api.GET("/auth/me", authH.Me)

		// SSE token issuer — admin POSTs to get a short-lived HMAC token that
		// EventSource uses as ?t=<token> on /api/admin/events. JWT-protected.
		api.POST("/admin/events/token", sseH.IssueToken)

		// Old Data (archive / purge) — admin only
		oldDataH := handlers.NewOldDataHandler(db, logger)
		api.GET("/bills/old-data/summary", middleware.RequireRole("admin"), oldDataH.Summary)
		api.POST("/bills/old-data/archive", middleware.RequireRole("admin"), oldDataH.Archive)
		api.POST("/bills/old-data/purge", middleware.RequireRole("admin"), oldDataH.Purge)

		alertRoutes := api.Group("/settings/email-alerts", middleware.RequireRole("admin"))
		alertRoutes.GET("", emailAlertH.Settings)
		alertRoutes.PUT("", emailAlertH.Save)
		alertRoutes.POST("/test", emailAlertH.Test)
		alertRoutes.GET("/history", emailAlertH.History)
		alertRoutes.POST("/history/:id/retry", emailAlertH.Retry)
		api.GET("/settings/shipping-checks", middleware.RequireRole("admin"), shippingCheckH.Settings)
		api.PUT("/settings/shipping-checks", middleware.RequireRole("admin"), shippingCheckH.Save)
		api.POST("/settings/shipping-checks/preview", middleware.RequireRole("admin"), shippingCheckH.Preview)
		api.GET("/bills/:id/shipping-checks", shippingCheckH.History)
		api.GET("/bills/:id/shipping-details", shippingCheckH.SourceDetails)
		api.POST("/bills/:id/shipping-checks", middleware.RequireRole("admin", "staff"), shippingCheckH.ManualCheck)
		// Bills
		api.GET("/bills", billH.List)
		api.GET("/bills/counts", billH.Counts)
		api.GET("/bills/attention-counts", billH.AttentionCounts)
		api.GET("/bills/payment-method-options", middleware.RequireRole("admin", "staff", "viewer"), channelDefaultsH.ListPaymentMethodOptions)
		api.GET("/bills/email-groups/attention", billH.ListMarketplaceEmailGroupAttention)
		api.GET("/bills/email-inboxes", middleware.RequireRole("admin", "staff", "viewer"), imapSettingsH.ListFilterOptions)
		api.GET("/bills/email-print-candidates", billH.EmailPrintCandidates)
		api.POST("/bills/email-print-events/bulk", middleware.RequireRole("admin", "staff"), billH.RecordEmailPrintEventsBulk)
		api.POST("/bills/bulk-send-jobs", middleware.RequireRole("admin"), billH.CreateBulkSendJob)
		api.GET("/bills/bulk-send-jobs", middleware.RequireRole("admin", "staff"), billH.ListBulkSendJobs)
		api.GET("/bills/bulk-send-jobs/active", middleware.RequireRole("admin", "staff"), billH.GetActiveBulkSendJob)
		api.GET("/bills/bulk-send-jobs/:job_id", middleware.RequireRole("admin", "staff"), billH.GetBulkSendJob)
		api.POST("/bills/bulk-send-jobs/:job_id/retry-failed", middleware.RequireRole("admin"), billH.RetryFailedBulkSendJob)
		api.POST("/bills/:id/email-group/reconcile", middleware.RequireRole("admin", "staff"), billH.ReconcileMarketplaceEmailGroup)
		api.GET("/bills/:id", billH.Get)
		api.GET("/bills/:id/timeline", billH.Timeline)
		api.POST("/bills/:id/retry", middleware.RequireRole("admin", "staff"), billH.Retry)
		api.PATCH("/bills/:id/purchase-creditor", middleware.RequireRole("admin"), billH.UpdatePurchaseCreditor)
		api.PATCH("/bills/:id/print-payment-method", middleware.RequireRole("admin", "staff"), billH.UpdatePrintPaymentMethod)
		api.PATCH("/bills/:id/sml-doc-ref", middleware.RequireRole("admin"), billH.PatchBillSMLDocRef)
		api.POST("/bills/:id/ensure-shopee-shipping-line", middleware.RequireRole("admin", "staff"), billH.EnsureShopeeShippingLine)
		api.GET("/bills/:id/latest-doc-no", middleware.RequireRole("admin", "staff"), billH.LatestDocNo)
		api.POST("/bills/:id/regenerate-doc-no", middleware.RequireRole("admin", "staff"), billH.RegenerateDocNo)
		api.POST("/bills/:id/archive", middleware.RequireRole("admin"), billH.Archive)
		api.POST("/bills/:id/restore", middleware.RequireRole("admin"), billH.Restore)
		api.DELETE("/bills/:id", middleware.RequireRole("admin"), billH.Delete)
		api.GET("/bills/:id/shopee-email-repair/preview", middleware.RequireRole("admin"), billH.PreviewShopeeEmailRepair)
		api.POST("/bills/:id/shopee-email-repair/jobs", middleware.RequireRole("admin"), billH.CreateShopeeEmailRepairJob)
		api.GET("/bills/:id/shopee-email-repair/jobs/:job_id", middleware.RequireRole("admin"), billH.GetShopeeEmailRepairJob)
		api.PUT("/bills/:id/items/:item_id", middleware.RequireRole("admin", "staff"), billH.UpdateItem)
		api.POST("/bills/:id/items", middleware.RequireRole("admin", "staff"), billH.AddItem)
		api.DELETE("/bills/:id/items/:item_id", middleware.RequireRole("admin"), billH.DeleteItemRow)
		api.GET("/bills/:id/artifacts", billH.ListArtifacts)
		api.GET("/bills/:id/artifacts/:artifact_id/download", billH.DownloadArtifact)
		api.GET("/bills/:id/artifacts/:artifact_id/preview", billH.PreviewArtifact)
		api.POST("/bills/:id/artifacts/:artifact_id/print-events", billH.RecordArtifactPrint)

		// Credit card report snapshots
		api.GET("/credit-card-reports/preview", middleware.RequireRole("admin", "staff"), creditCardReportH.Preview)
		api.GET("/credit-card-reports/runs", middleware.RequireRole("admin", "staff"), creditCardReportH.ListRuns)
		api.POST("/credit-card-reports/runs", middleware.RequireRole("admin", "staff"), creditCardReportH.CreateRun)
		api.GET("/credit-card-reports/runs/:id/export.xlsx", middleware.RequireRole("admin", "staff"), creditCardReportH.ExportXLSX)
		api.POST("/credit-card-reports/runs/:id/print-events", middleware.RequireRole("admin", "staff"), creditCardReportH.RecordPrintEvents)
		api.GET("/credit-card-reports/runs/:id", middleware.RequireRole("admin", "staff"), creditCardReportH.GetRun)

		// Mappings
		api.GET("/mappings", mappingH.List)
		api.POST("/mappings", middleware.RequireRole("admin", "staff"), mappingH.Create)
		api.PUT("/mappings/:id", middleware.RequireRole("admin", "staff"), mappingH.Update)
		api.DELETE("/mappings/:id", middleware.RequireRole("admin"), mappingH.Delete)
		api.GET("/mappings/stats", mappingH.Stats)
		api.POST("/mappings/feedback", middleware.RequireRole("admin", "staff"), mappingH.Feedback)

		// Dashboard
		api.GET("/dashboard/stats", dashH.Stats)
		api.GET("/dashboard/insights", dashH.Insights)
		api.POST("/dashboard/insights/generate", middleware.RequireRole("admin"), dashH.GenerateInsight)

		// Settings
		api.GET("/settings/status", dashH.SettingsStatus)
		api.GET("/setup/status", middleware.RequireRole("admin"), setupH.Status)
		api.POST("/setup/reset-test-data", middleware.RequireRole("admin"), setupH.ResetTestData)
		api.GET("/settings/instance", middleware.RequireRole("admin"), instanceSettingsH.Get)
		api.GET("/settings/product-warehouse-defaults", middleware.RequireRole("admin"), catalogH.GetProductWarehouseDefaults)
		api.PUT("/settings/product-warehouse-defaults", middleware.RequireRole("admin"), catalogH.SaveProductWarehouseDefaults)
		api.PUT("/settings/instance", middleware.RequireRole("admin"), instanceSettingsH.Update)
		api.POST("/settings/instance/restart", middleware.RequireRole("admin"), instanceSettingsH.Restart)
		api.POST("/settings/instance/test-connection", middleware.RequireRole("admin"), instanceSettingsH.TestConnection)
		api.GET("/settings/google-drive", middleware.RequireRole("admin"), googleDriveExportH.GetSettings)
		api.PUT("/settings/google-drive", middleware.RequireRole("admin"), googleDriveExportH.UpdateSettings)
		api.POST("/settings/google-drive/test", middleware.RequireRole("admin"), googleDriveExportH.TestConnection)
		api.GET("/settings/google-drive/jobs", middleware.RequireRole("admin"), googleDriveExportH.ListJobs)
		api.POST("/settings/google-drive/backfill/preview", middleware.RequireRole("admin"), googleDriveExportH.PreviewBackfill)
		api.POST("/settings/google-drive/backfill", middleware.RequireRole("admin"), googleDriveExportH.EnqueueBackfill)
		api.POST("/settings/google-drive/jobs/:id/retry", middleware.RequireRole("admin"), googleDriveExportH.RetryJob)
		api.POST("/settings/google-drive/jobs/:id/pdf", middleware.RequireRole("admin"), googleDriveExportH.RequeueAsPDF)

		// Logs (Activity Log)
		api.GET("/logs", middleware.RequireRole("admin", "staff"), logH.List)
		api.GET("/ai-usage/summary", middleware.RequireRole("admin"), aiUsageH.Summary)
		api.GET("/ai-usage/logs", middleware.RequireRole("admin"), aiUsageH.Logs)

		// Import (Lazada)
		api.POST("/import/upload", middleware.RequireRole("admin", "staff"), importH.Upload)
		api.POST("/import/confirm", middleware.RequireRole("admin", "staff"), importH.Confirm)

		// Shopee import — saleinvoice REST API (SML 224)
		api.GET("/settings/shopee-config", shopeeH.GetConfig)
		api.GET("/settings/shopee-api/status", middleware.RequireRole("admin", "staff"), shopeeH.GetAPIStatus)
		api.GET("/settings/shopee-settlement-defaults", middleware.RequireRole("admin", "staff"), shopeeH.GetSettlementDefaults)
		api.PUT("/settings/shopee-settlement-defaults", middleware.RequireRole("admin"), shopeeH.UpdateSettlementDefaults)
		api.GET("/shopee-api/connections", middleware.RequireRole("admin", "staff"), shopeeH.ListAPIConnections)
		api.PATCH("/shopee-api/connections/:id", middleware.RequireRole("admin"), shopeeH.UpdateAPIConnection)
		api.POST("/shopee-api/auth-url", middleware.RequireRole("admin"), shopeeH.CreateAPIAuthURL)
		api.GET("/shopee-settlements", middleware.RequireRole("admin", "staff"), shopeeH.ListSettlementRuns)
		api.GET("/shopee-settlements/counts", middleware.RequireRole("admin", "staff"), shopeeH.SettlementRunCounts)
		api.POST("/shopee-settlements/preview", middleware.RequireRole("admin", "staff"), shopeeH.CreateSettlementPreview)
		api.GET("/shopee-settlements/:id", middleware.RequireRole("admin", "staff"), shopeeH.GetSettlementRun)
		api.POST("/shopee-settlements/:id/reconcile", middleware.RequireRole("admin", "staff"), shopeeH.ReconcileSettlementRun)
		api.POST("/shopee-settlements/:id/send", middleware.RequireRole("admin", "staff"), shopeeH.SendSettlementRun)
		api.POST("/shopee-settlements/:id/hide", middleware.RequireRole("admin", "staff"), shopeeH.HideSettlementRun)
		api.POST("/shopee-settlements/:id/restore", middleware.RequireRole("admin", "staff"), shopeeH.RestoreSettlementRun)
		api.GET("/import/shopee/runs", middleware.RequireRole("admin", "staff"), shopeeH.ListRuns)
		api.POST("/import/shopee/preview", middleware.RequireRole("admin", "staff"), shopeeH.Preview)
		api.POST("/import/shopee/api/preview", middleware.RequireRole("admin", "staff"), shopeeH.PreviewFromAPI)
		api.POST("/import/shopee/confirm", middleware.RequireRole("admin", "staff"), shopeeH.Confirm)

		// Lazada import — same manual-review flow as Shopee Excel
		api.GET("/settings/lazada-config", lazadaH.GetConfig)
		api.GET("/import/lazada/runs", middleware.RequireRole("admin", "staff"), lazadaH.ListRuns)
		api.POST("/import/lazada/preview", middleware.RequireRole("admin", "staff"), lazadaH.Preview)
		api.POST("/import/lazada/confirm", middleware.RequireRole("admin", "staff"), lazadaH.Confirm)

		// TikTok import — same manual-review flow as Shopee/Lazada Excel
		api.GET("/settings/tiktok-config", tiktokH.GetConfig)
		api.GET("/import/tiktok/runs", middleware.RequireRole("admin", "staff"), tiktokH.ListRuns)
		api.POST("/import/tiktok/preview", middleware.RequireRole("admin", "staff"), tiktokH.Preview)
		api.POST("/import/tiktok/confirm", middleware.RequireRole("admin", "staff"), tiktokH.Confirm)

		// Marketplace aliases (review queue)
		api.GET("/marketplace-aliases/review-groups", middleware.RequireRole("admin", "staff"), aliasH.ReviewGroups)
		api.POST("/marketplace-aliases/confirm", middleware.RequireRole("admin", "staff"), aliasH.Confirm)

		// Platform column mappings
		api.GET("/settings/column-mappings/:platform", settingsH.GetColumnMappings)
		api.PUT("/settings/column-mappings/:platform", middleware.RequireRole("admin"), settingsH.UpdateColumnMappings)

		// Channel defaults (admin only) — per-(channel, bill_type) party config
		api.GET("/settings/channel-defaults", middleware.RequireRole("admin"), channelDefaultsH.List)
		api.PUT("/settings/channel-defaults", middleware.RequireRole("admin"), channelDefaultsH.Upsert)

		// SML party master proxy — search customers/suppliers from cache
		api.GET("/sml/customers", middleware.RequireRole("admin", "staff"), smlPartyH.SearchCustomers)
		api.POST("/sml/customers", middleware.RequireRole("admin", "staff"), smlPartyH.CreateCustomer)
		api.GET("/sml/suppliers", middleware.RequireRole("admin", "staff"), smlPartyH.SearchSuppliers)
		api.POST("/sml/suppliers", middleware.RequireRole("admin", "staff"), smlPartyH.CreateSupplier)
		api.POST("/sml/refresh-parties", middleware.RequireRole("admin"), smlPartyH.Refresh)
		api.GET("/sml/parties/last-sync", middleware.RequireRole("admin", "staff"), smlPartyH.LastSync)
		api.GET("/sml/doc-formats", middleware.RequireRole("admin", "staff"), smlPartyH.DocFormats)
		api.GET("/sml/branches", middleware.RequireRole("admin", "staff"), smlPartyH.Branches)
		api.GET("/sml/sales", middleware.RequireRole("admin", "staff"), smlPartyH.Sales)
		api.GET("/sml/expenses", middleware.RequireRole("admin", "staff"), smlPartyH.Expenses)
		api.GET("/sml/incomes", middleware.RequireRole("admin", "staff"), smlPartyH.Incomes)
		api.GET("/sml/passbooks", middleware.RequireRole("admin", "staff"), smlPartyH.Passbooks)
		api.GET("/sml/sml-user-list", middleware.RequireRole("admin"), smlPartyH.SMLUserList)
		api.GET("/sml/units", middleware.RequireRole("admin", "staff"), catalogH.GetUnits)
		api.GET("/sml/warehouses", middleware.RequireRole("admin", "staff"), smlWarehouseH.SearchWarehouses)
		api.GET("/sml/warehouses/:code/shelves", middleware.RequireRole("admin", "staff"), smlWarehouseH.SearchShelves)
		api.POST("/sml/refresh-warehouses", middleware.RequireRole("admin"), smlWarehouseH.Refresh)
		api.GET("/sml/warehouses/last-sync", middleware.RequireRole("admin", "staff"), smlWarehouseH.LastSync)

		// IMAP accounts (admin only) — multi-mailbox config
		api.GET("/settings/imap-accounts", middleware.RequireRole("admin"), imapSettingsH.List)
		api.POST("/settings/imap-accounts", middleware.RequireRole("admin"), imapSettingsH.Create)
		api.POST("/settings/imap-accounts/test", middleware.RequireRole("admin"), imapSettingsH.TestConnection)
		api.POST("/settings/imap-accounts/list-folders", middleware.RequireRole("admin"), imapSettingsH.ListFolders)
		api.GET("/settings/imap-accounts/:id", middleware.RequireRole("admin"), imapSettingsH.Get)
		api.PUT("/settings/imap-accounts/:id", middleware.RequireRole("admin"), imapSettingsH.Update)
		api.DELETE("/settings/imap-accounts/:id", middleware.RequireRole("admin"), imapSettingsH.Delete)
		api.POST("/settings/imap-accounts/:id/poll", middleware.RequireRole("admin"), imapSettingsH.PollNow)
		api.POST("/settings/imap-accounts/:id/replay-message", middleware.RequireRole("admin"), imapSettingsH.ReplayMarketplaceMessage)
		api.POST("/settings/imap-accounts/:id/poll-jobs", middleware.RequireRole("admin"), imapSettingsH.CreatePollJob)
		api.POST("/settings/imap-accounts/:id/reset-progress", middleware.RequireRole("admin"), imapSettingsH.ResetProgress)
		api.GET("/settings/imap-poll-jobs/active", middleware.RequireRole("admin"), imapSettingsH.ListActivePollJobs)
		api.GET("/settings/imap-poll-jobs/:job_id", middleware.RequireRole("admin"), imapSettingsH.GetPollJob)

		api.GET("/settings/users", middleware.RequireRole("admin"), userSettingsH.List)
		api.POST("/settings/users", middleware.RequireRole("admin"), userSettingsH.Create)
		api.PUT("/settings/users/:id", middleware.RequireRole("admin"), userSettingsH.Update)
		api.DELETE("/settings/users/:id", middleware.RequireRole("admin"), userSettingsH.Delete)

		// Catalog (SML product catalog + smart matching)
		api.GET("/catalog", catalogH.List)
		api.GET("/catalog/stats", catalogH.Stats)
		api.GET("/catalog/search", catalogH.Search)
		api.GET("/catalog/hidden-codes", middleware.RequireRole("admin"), catalogH.HiddenCodes)
		api.GET("/catalog/:code/image", catalogH.GetImage)
		api.GET("/catalog/:code/images", catalogH.GetImages)
		api.GET("/catalog/:code/images/:roworder", catalogH.GetImageByRoworder)
		api.GET("/catalog/:code/units", middleware.RequireRole("admin", "staff"), catalogH.GetProductUnits)
		api.GET("/catalog/:code", catalogH.GetOne)
		api.POST("/catalog/products", middleware.RequireRole("admin", "staff"), catalogH.CreateProduct)
		api.POST("/catalog/sync", middleware.RequireRole("admin"), catalogH.SyncFromAPI)
		api.POST("/catalog/refresh-batch", middleware.RequireRole("admin"), catalogH.RefreshBatch)
		api.POST("/catalog/import-csv", middleware.RequireRole("admin"), catalogH.ImportCSV)
		api.POST("/catalog/embed-all", middleware.RequireRole("admin"), catalogH.EmbedAll)
		api.POST("/catalog/embed", middleware.RequireRole("admin"), catalogH.EmbedOneByCode)
		api.POST("/catalog/reload-index", middleware.RequireRole("admin"), catalogH.ReloadIndex)
		api.POST("/catalog/refresh", middleware.RequireRole("admin"), catalogH.RefreshOneByCode)
		api.POST("/catalog/:code/embed", middleware.RequireRole("admin"), catalogH.EmbedOne)
		api.POST("/catalog/:code/refresh", middleware.RequireRole("admin"), catalogH.RefreshOne)
		api.DELETE("/catalog", middleware.RequireRole("admin"), catalogH.DeleteOneByCode)
		api.DELETE("/catalog/:code", middleware.RequireRole("admin"), catalogH.DeleteOne)

		// Confirm catalog match for a needs_review bill item
		api.POST("/bills/:id/items/:item_id/confirm-match", middleware.RequireRole("admin", "staff"), catalogH.ConfirmMatch)

		// Chat inbox (LINE OA human-to-human conversations)
		chatGroup := api.Group("/admin/conversations")
		chatGroup.Use(middleware.RequireRole("admin", "staff"))
		{
			chatGroup.GET("", chatInboxH.ListConversations)
			chatGroup.GET("/unread-count", chatInboxH.UnreadCount)
			chatGroup.GET("/:lineUserId/messages", chatInboxH.ListMessages)
			chatGroup.POST("/:lineUserId/messages", chatInboxH.SendReply)
			chatGroup.POST("/:lineUserId/messages/media", chatInboxH.SendMedia)
			chatGroup.POST("/:lineUserId/mark-read", chatInboxH.MarkRead)
			chatGroup.PATCH("/:lineUserId/status", chatInboxH.SetStatus)
			chatGroup.PATCH("/:lineUserId/phone", chatInboxH.SetPhone)

			// Phase 4.8 internal notes (admin-only annotations).
			chatNotesH := handlers.NewChatNotesHandler(chatNoteRepo, auditLogRepo)
			chatGroup.GET("/:lineUserId/notes", chatNotesH.List)
			chatGroup.POST("/:lineUserId/notes", chatNotesH.Create)
			chatGroup.PUT("/:lineUserId/notes/:noteId", chatNotesH.Update)
			chatGroup.DELETE("/:lineUserId/notes/:noteId", chatNotesH.Delete)

			// Phase 4.9 tags — m2m attach for a single conversation.
			chatTagsH := handlers.NewChatTagsHandler(chatTagRepo, auditLogRepo, eventBroker)
			chatGroup.GET("/:lineUserId/tags", chatTagsH.TagsForConversation)
			chatGroup.PUT("/:lineUserId/tags", chatTagsH.SetTagsForConversation)
			chatGroup.GET("/:lineUserId/messages/:messageId/media", chatInboxH.DownloadMedia)
			chatGroup.POST("/:lineUserId/messages/:messageId/extract", chatInboxH.ExtractFromMedia)
			chatGroup.POST("/:lineUserId/bills", chatInboxH.CreateBill)
			chatGroup.GET("/:lineUserId/history", chatInboxH.CustomerHistory)
		}

		// LINE OA accounts (admin-only) — /settings/line-oa CRUD + test button
		lineOAH := handlers.NewLineOAHandler(lineOARepo, lineRegistry, auditLogRepo, logger)
		lineOAGroup := api.Group("/settings/line-oa")
		lineOAGroup.Use(middleware.RequireRole("admin"))
		{
			lineOAGroup.GET("", lineOAH.List)
			lineOAGroup.GET("/:id", lineOAH.Get)
			lineOAGroup.POST("", lineOAH.Create)
			lineOAGroup.PUT("/:id", lineOAH.Update)
			lineOAGroup.DELETE("/:id", lineOAH.Delete)
			lineOAGroup.POST("/:id/test", lineOAH.Test)
		}

		// Quick reply templates for the chat composer (Phase 4.4)
		quickReplyH := handlers.NewChatQuickReplyHandler(chatQuickReplyRepo, auditLogRepo)
		qrGroup := api.Group("/admin/quick-replies")
		qrGroup.Use(middleware.RequireRole("admin", "staff"))
		{
			qrGroup.GET("", quickReplyH.List)
			qrGroup.POST("", middleware.RequireRole("admin"), quickReplyH.Create)
			qrGroup.PUT("/:id", middleware.RequireRole("admin"), quickReplyH.Update)
			qrGroup.DELETE("/:id", middleware.RequireRole("admin"), quickReplyH.Delete)
		}

		// Phase 4.9 — global chat tag CRUD. /settings/chat-tags admin page.
		tagsAdminH := handlers.NewChatTagsHandler(chatTagRepo, auditLogRepo, eventBroker)
		tagsGroup := api.Group("/settings/chat-tags")
		tagsGroup.Use(middleware.RequireRole("admin", "staff"))
		{
			tagsGroup.GET("", tagsAdminH.ListAll)
			tagsGroup.POST("", middleware.RequireRole("admin"), tagsAdminH.Create)
			tagsGroup.PUT("/:id", middleware.RequireRole("admin"), tagsAdminH.Update)
			tagsGroup.DELETE("/:id", middleware.RequireRole("admin"), tagsAdminH.Delete)
		}
	}

	// Background jobs
	c := cron.New()
	_, _ = c.AddFunc("@every 1m", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
		defer cancel()
		alertService.Tick(ctx)
	})

	insightCron := jobs.NewInsightCron(insightSvc, billRepo, insightRepo, telegramSvc, false, logger)
	insightCron.Register(c, cfg.InsightCronHour)

	// Backup cron runs pg_dump from inside the backend container against the
	// postgres service on the Docker network. Output goes to /app/backups
	// (mounted to ~/billflow/backups on the host via docker-compose.yml).
	backupCron := jobs.NewBackupCron(
		"postgres", "5432",
		cfg.DBUser, "billflow", cfg.DBPassword,
		"/app/backups", logger,
	)
	backupCron.Register(c, cfg.BackupCronHour)

	diskMon := jobs.NewDiskMonitor(cfg.DiskWarnPercent, telegramSvc, cfg.ProjectName, logger)
	diskMon.Register(c)

	if cfg.DataLifecycleEnabled {
		lifecycle := jobs.NewDataLifecycle(
			db,
			cfg.HotLogDays,
			cfg.AutoArchiveDays,
			cfg.SummaryRetentionDays,
			cfg.PurgeBatchSize,
			logger,
		)
		lifecycle.Register(c, cfg.DataLifecycleCronHour)
	}

	// Hourly: clear replyTokens > 1h old so admin replies don't waste a
	// LINE round-trip on a token we know is dead.
	replyTokenCleanup := jobs.NewReplyTokenCleanup(db, logger)
	replyTokenCleanup.Register(c)

	// Daily 9am Bangkok: ping PUBLIC_BASE_URL/health to detect when the
	// Cloudflare Quick Tunnel URL has rolled (cloudflared restart). Without
	// this admin only finds out via "ลูกค้าได้รับรูปไม่ครบ" days later.
	tunnelMon := jobs.NewTunnelDriftMonitor(cfg.PublicBaseURL, telegramSvc, cfg.ProjectName, logger)
	tunnelMon.Register(c)

	googleDriveExportCron := jobs.NewGoogleDriveEmailExportCron(googleDriveExportSvc, logger)
	googleDriveExportCron.Register(c)

	// Wire processors into the coordinator now that emailH is built, then
	// boot the multi-account poller. Coordinator reads imap_accounts and
	// spawns one goroutine per enabled row. Empty list = no polling, no
	// errors — admin needs to add accounts via /settings/email.
	imapProcessors.Attachment = emailH.ProcessAttachment
	imapProcessors.ShopeeOrder = emailH.ProcessShopeeEmailBody
	imapProcessors.ShopeeShipped = emailH.ProcessShopeeShippedEmailBody
	imapProcessors.LazadaPurchase = emailH.ProcessLazadaEmailBody
	imapProcessors.DuplicateMessage = billRepo.FindByEmailMessageID
	imapProcessors.DuplicateMessages = billRepo.FindExistingEmailMessageIDs

	if err := imapCoordinator.Start(context.Background()); err != nil {
		logger.Error("imap coordinator start failed", zap.Error(err))
	}
	defer imapCoordinator.Stop()

	c.Start()
	defer c.Stop()

	// HTTP server
	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		logger.Info("server starting", zap.String("port", cfg.Port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server error", zap.Error(err))
		}
	}()

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("shutting down...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("server shutdown error", zap.Error(err))
	}
	logger.Info("server stopped")
}

// seedAdminUser creates a default admin if no users exist
func seedAdminUser(db *sql.DB, logger *zap.Logger) {
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM users").Scan(&count); err != nil {
		logger.Error("seed: count users", zap.Error(err))
		return
	}
	if count > 0 {
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte("admin1234"), bcrypt.DefaultCost)
	if err != nil {
		logger.Error("seed: bcrypt", zap.Error(err))
		return
	}

	_, err = db.Exec(
		`INSERT INTO users (email, name, role, password_hash) VALUES ($1, $2, $3, $4)`,
		"admin@billflow.local", "Admin", "admin", string(hash),
	)
	if err != nil {
		logger.Error("seed: insert admin", zap.Error(err))
		return
	}
	logger.Info("seeded default admin: admin@billflow.local / admin1234")
}
