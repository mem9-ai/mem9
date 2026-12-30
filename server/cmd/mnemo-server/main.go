package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/qiffang/mnemos/server/internal/background"
	"github.com/qiffang/mnemos/server/internal/config"
	"github.com/qiffang/mnemos/server/internal/credentials"
	"github.com/qiffang/mnemos/server/internal/embed"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/handler"
	"github.com/qiffang/mnemos/server/internal/llm"
	"github.com/qiffang/mnemos/server/internal/metering"
	"github.com/qiffang/mnemos/server/internal/middleware"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/reqid"
	"github.com/qiffang/mnemos/server/internal/runtimeusage"
	"github.com/qiffang/mnemos/server/internal/secretmigrate"
	"github.com/qiffang/mnemos/server/internal/secrets"
	"github.com/qiffang/mnemos/server/internal/service"
	"github.com/qiffang/mnemos/server/internal/tenant"
	"github.com/qiffang/mnemos/server/internal/webhook"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate-secrets" {
		os.Exit(runMigrateSecrets(os.Args[2:]))
	}

	logger := slog.New(reqid.NewHandler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level:     slog.LevelInfo,
		AddSource: true,
	})))
	slog.SetDefault(logger)

	cfg, err := config.Load()
	if err != nil {
		logger.Error("failed to load config", "err", err)
		os.Exit(1)
	}
	if err := cfg.CheckSecretStorage(); err != nil {
		logger.Error("insecure secret storage configuration", "err", err)
		os.Exit(1)
	}
	if cfg.WritesPlaintextSecrets() {
		logger.Warn("MNEMO_ALLOW_PLAINTEXT_SECRETS is set; new control-plane secrets, including tenant database passwords, are stored in plaintext")
	}
	for _, warning := range cfg.SecurityWarnings() {
		logger.Warn("security setting", "warning", warning)
	}

	db, err := repository.NewDB(cfg.DBBackend, cfg.DSN)
	if err != nil {
		logger.Error("failed to connect database", "err", err)
		os.Exit(1)
	}
	defer db.Close()
	logger.Info("database connected", "backend", cfg.DBBackend)

	credentialStore, err := credentials.New(db, cfg.DBBackend, os.Getenv("MNEMO_SPACE_CREDENTIAL_KEYRING_FILE"), cfg.SpaceCredentialWrites)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = credentialStore.CheckSchema(ctx)
		cancel()
	}
	if err != nil {
		logger.Error("credential storage preflight failed", "err", err)
		os.Exit(1)
	}

	logger.Info("Space credential writes configured", "mode", cfg.SpaceCredentialWrites)

	// Warn if encryption type is non-default — changing this later breaks existing tenants.
	if cfg.EncryptType != "" && cfg.EncryptType != "plain" {
		logger.Warn("MNEMO_ENCRYPT_TYPE is non-plain; ensure this matches your deployment's initial configuration. Changing encryption type on existing tenants will cause failures.",
			"encrypt_type", cfg.EncryptType)
	}

	// Embedder (nil if not configured → keyword-only search).
	embedder := embed.New(embed.Config{
		APIKey:  cfg.EmbedAPIKey,
		BaseURL: cfg.EmbedBaseURL,
		Model:   cfg.EmbedModel,
		Dims:    cfg.EmbedDims,
	})
	if cfg.EmbedAutoModel != "" {
		if cfg.DBBackend == "tidb" || cfg.DBBackend == "db9" {
			logger.Info("auto-embedding enabled (EMBED_TEXT)", "model", cfg.EmbedAutoModel, "dims", cfg.EmbedAutoDims)
		} else {
			logger.Warn("auto-embedding (EMBED_TEXT) is only supported with TiDB or db9; clearing and falling back to client-side embedding", "model", cfg.EmbedAutoModel, "backend", cfg.DBBackend)
			cfg.EmbedAutoModel = ""
			cfg.EmbedAutoDims = 0
		}
	} else if embedder != nil {
		logger.Info("client-side embedding configured", "model", cfg.EmbedModel, "dims", cfg.EmbedDims)
	} else {
		logger.Info("no embedding configured, keyword-only search active")
	}
	// LLM client (nil if not configured → raw ingest mode).
	llmClient := llm.New(llm.Config{
		APIKey:      cfg.LLMAPIKey,
		BaseURL:     cfg.LLMBaseURL,
		Model:       cfg.LLMModel,
		Temperature: cfg.LLMTemperature,
		DebugLLM:    cfg.DebugLLM,
	})
	if llmClient != nil {
		logger.Info("LLM configured for smart ingest", "model", cfg.LLMModel)
	} else {
		logger.Info("no LLM configured, ingest will use raw mode")
	}

	// Encryption for sensitive data.
	encryptor, err := encrypt.New(encrypt.Config{
		Type: encrypt.Type(cfg.EncryptType),
		Key:  cfg.EncryptKey,
	})
	if err != nil {
		logger.Error("failed to create encryptor", "err", err)
		os.Exit(1)
	}
	secretProtector, err := secrets.New(credentialStore.Keyring(), encryptor, cfg.EncryptWriteFormat)
	if err != nil {
		logger.Error("failed to create secret protector", "err", err)
		os.Exit(1)
	}
	tenantPasswordEncryptor := secretProtector.For(secrets.FieldTenantDBPassword)
	tenantClaimURLEncryptor := secretProtector.For(secrets.FieldTenantClaimURL)
	webhookSecretEncryptor := secretProtector.For(secrets.FieldWebhookSecret)
	outboxSubjectEncryptor := secretProtector.For(secrets.FieldOutboxAPIKeySubject)
	logger.Info("encryption configured", "type", cfg.EncryptType, "write_format", cfg.EncryptWriteFormat)

	webhookStore := webhook.NewSQLStore(db, cfg.DBBackend)
	if err := webhookStore.EnsureSchema(context.Background()); err != nil {
		logger.Error("failed to initialize webhook tables", "err", err)
		os.Exit(1)
	}
	allowLocalWebhookHTTP := cfg.IsDevelopment()
	webhookSvc := webhook.NewService(webhookStore, webhookSecretEncryptor, allowLocalWebhookHTTP)
	// work holds everything that must end before the resources it uses are closed.
	work := background.NewGroup()

	webhookWorkerCtx, webhookWorkerCancel := context.WithCancel(context.Background())
	defer webhookWorkerCancel()
	work.Go("webhook dispatcher", func(context.Context) {
		err := webhook.NewDispatcher(webhookStore, webhookSvc, webhook.DispatcherConfig{}, logger).Run(webhookWorkerCtx)
		if err != nil && err != context.Canceled {
			logger.Error("webhook dispatcher stopped", "err", err)
		}
	})
	go func() {
		if err := webhookStore.EnsureDeliveryIndex(webhookWorkerCtx); err != nil {
			logger.Warn("webhook delivery index not created; webhook reads stay slow until a later start creates it", "err", err)
			return
		}
		logger.Info("webhook delivery index ready")
	}()
	logger.Info("webhook dispatcher initialized", "allow_local_http", allowLocalWebhookHTTP)

	// Every chain-key request reads the binding role, so a failed schema change
	// must stop the start instead of breaking those requests later.
	if err := repository.EnsureSpaceChainSchema(context.Background(), cfg.DBBackend, db); err != nil {
		logger.Error("failed to initialize space chain schema", "err", err)
		os.Exit(1)
	}

	// Repositories.
	tenantRepo := repository.NewTenantRepo(cfg.DBBackend, db)
	spaceChainRepo := repository.NewSpaceChainRepo(cfg.DBBackend, db)
	var utmRepo repository.UTMRepo
	if cfg.UTMEnabled {
		if err := db.QueryRowContext(context.Background(), "SELECT 1 FROM tenant_utm LIMIT 0").Err(); err != nil {
			logger.Warn("MNEMO_UTM_ENABLED=true but tenant_utm table not found; disabling UTM tracking", "err", err)
		} else {
			utmRepo = repository.NewUTMRepo(cfg.DBBackend, db)
			logger.Info("UTM tracking enabled")
		}
	}
	uploadTaskRepo := repository.NewUploadTaskRepo(cfg.DBBackend, db)
	tenantPool := tenant.NewPool(tenant.PoolConfig{
		MaxIdle:        cfg.TenantPoolMaxIdle,
		MaxOpen:        cfg.TenantPoolMaxOpen,
		ConnectTimeout: cfg.TenantPoolConnectTimeout,
		IdleTimeout:    cfg.TenantPoolIdleTimeout,
		TotalLimit:     cfg.TenantPoolTotalLimit,
		Backend:        cfg.DBBackend,
		EmbedAutoModel: cfg.EmbedAutoModel,
	})
	defer tenantPool.Close()

	meteringWriter, err := metering.New(context.Background(), metering.Config{
		Enabled:       cfg.MeteringEnabled,
		URL:           cfg.MeteringURL,
		FlushInterval: cfg.MeteringFlushInterval,
	}, logger)
	if err != nil {
		logger.Error("failed to initialize metering writer", "err", err)
		os.Exit(1)
	}
	meteringWriters := []metering.Writer{meteringWriter}
	defer func() { closeMetering(logger, meteringWriters) }()
	if cfg.MeteringEnabled && cfg.MeteringURL == "" {
		logger.Warn("MNEMO_METERING_ENABLED=true but MNEMO_METERING_URL empty; metering disabled")
	}
	logger.Info("metering writer initialized", "enabled", cfg.MeteringEnabled, "destination", redactMeteringURLForLog(cfg.MeteringURL))

	var runtimeUsageMetering metering.Writer
	var runtimeUsageStore *runtimeusage.SQLStore
	if cfg.RuntimeUsageEnabled {
		if cfg.RuntimeUsageOutboxEnabled {
			runtimeUsageStore = runtimeusage.NewSQLStore(db, cfg.DBBackend, outboxSubjectEncryptor).WithCredentials(credentialStore)
			if err := runtimeUsageStore.EnsureSchema(context.Background()); err != nil {
				logger.Error("failed to initialize runtime usage outbox", "err", err)
				os.Exit(1)
			}
		}
		runtimeUsageMetering, err = metering.NewConsoleRuntime(metering.ConsoleRuntimeConfig{
			BaseURL:        cfg.RuntimeUsageBaseURL,
			InternalSecret: cfg.RuntimeUsageInternalSecret,
			Timeout:        cfg.RuntimeUsageMeteringTimeout,
			Store:          runtimeUsageStore,
		}, logger)
		if err != nil {
			logger.Error("failed to initialize runtime usage metering writer", "err", err)
			os.Exit(1)
		}
		meteringWriters = append(meteringWriters, runtimeUsageMetering)
		logger.Info("runtime usage metering writer initialized", "enabled", true)
	}
	runtimeUsageClient := runtimeusage.NewHTTPClient(cfg.RuntimeUsageBaseURL, cfg.RuntimeUsageInternalSecret, cfg.RuntimeUsageTimeout)
	runtimeUsageManager := runtimeusage.NewManager(newRuntimeUsageConfig(cfg, runtimeUsageStore), runtimeUsageClient, runtimeUsageMetering, logger)
	var runtimeUsageWorkerCancel context.CancelFunc
	if cfg.RuntimeUsageEnabled && runtimeUsageStore != nil {
		var runtimeUsageWorkerCtx context.Context
		runtimeUsageWorkerCtx, runtimeUsageWorkerCancel = context.WithCancel(context.Background())
		defer runtimeUsageWorkerCancel()
		work.Go("usage outbox worker", func(context.Context) {
			err := runtimeusage.NewWorker(runtimeUsageStore, runtimeUsageClient, runtimeUsageMetering, logger).Run(runtimeUsageWorkerCtx)
			if err != nil && err != context.Canceled {
				logger.Error("runtime usage outbox worker stopped", "err", err)
			}
		})
	}
	logger.Info("runtime usage initialized", "enabled", cfg.RuntimeUsageEnabled)

	// Services.
	// Select provisioner based on configuration
	var provisioner tenant.Provisioner
	if cfg.TiDBZeroEnabled && cfg.DBBackend == "tidb" {
		// Zero mode (explicit toggle takes precedence)
		provisioner = tenant.NewZeroProvisioner(cfg.TiDBZeroAPIURL, cfg.DBBackend, cfg.EmbedAutoModel, cfg.EmbedAutoDims, cfg.EmbedDims, cfg.FTSEnabled)
		logger.Info("using TiDB Zero provisioner")
	} else if cfg.TiDBZeroEnabled {
		logger.Warn("TiDB Zero provisioning is only supported with tidb backend; disabling auto-provisioning", "backend", cfg.DBBackend)
	}

	// Check for TiDB Cloud credentials (only if Zero is not enabled)
	if provisioner == nil && cfg.DBBackend == "tidb" {
		if os.Getenv("MNEMO_TIDBCLOUD_API_KEY") != "" && os.Getenv("MNEMO_TIDBCLOUD_API_SECRET") != "" {
			provisioner = tenant.NewTiDBCloudProvisionerWithPrivateLink(
				cfg.TiDBCloudAPIURL,
				cfg.TiDBCloudPoolID,
				cfg.EmbedAutoModel,
				cfg.EmbedAutoDims,
				cfg.EmbedDims,
				cfg.FTSEnabled,
				tenant.TiDBCloudPrivateLinkConfig{
					Prefer:       cfg.TiDBCloudPreferPrivateLink,
					ServiceNames: cfg.TiDBCloudPrivateLinkServiceNames,
				},
			)
			logger.Info("using TiDB Cloud Pool provisioner",
				"prefer_privatelink", cfg.TiDBCloudPreferPrivateLink,
				"privatelink_service_names", len(cfg.TiDBCloudPrivateLinkServiceNames),
			)
		}
	}

	// Note: nil provisioner is valid for deployments with pre-existing tenants
	if provisioner == nil {
		logger.Info("no provisioner configured (pre-existing tenants mode)")
	}

	var spendLimitAdjuster tenant.SpendLimitAdjuster
	var spendLimitCooldown *middleware.SpendLimitCooldown
	var autoSpendLimitCfg middleware.AutoSpendLimitConfig
	if cfg.AutoSpendLimitEnabled {
		if os.Getenv("MNEMO_TIDBCLOUD_API_KEY") != "" && os.Getenv("MNEMO_TIDBCLOUD_API_SECRET") != "" {
			spendLimitAdjuster = tenant.NewTiDBCloudProvisioner(cfg.TiDBCloudAPIURL, cfg.TiDBCloudPoolID, cfg.EmbedAutoModel, cfg.EmbedAutoDims, cfg.EmbedDims, cfg.FTSEnabled)
			spendLimitCooldown = middleware.NewSpendLimitCooldown(cfg.AutoSpendLimitCooldown)
			autoSpendLimitCfg = middleware.AutoSpendLimitConfig{Enabled: true, Increment: cfg.AutoSpendLimitIncrement, Max: cfg.AutoSpendLimitMax}
			logger.Info("auto spend limit enabled", "increment", cfg.AutoSpendLimitIncrement, "max", cfg.AutoSpendLimitMax, "cooldown", cfg.AutoSpendLimitCooldown.String())
		} else {
			logger.Warn("auto spend limit enabled but TiDB Cloud credentials missing; disabled")
		}
	}

	tenantSvc := service.NewTenantService(tenantRepo, provisioner, tenantPool, logger, cfg.EmbedAutoModel, cfg.EmbedAutoDims, cfg.EmbedDims, cfg.FTSEnabled, tenantPasswordEncryptor).WithCredentials(credentialStore).WithClaimURLEncryptor(tenantClaimURLEncryptor)
	if utmRepo != nil {
		tenantSvc.WithUTMRepo(utmRepo)
	}
	spaceChainSvc := service.NewSpaceChainService(spaceChainRepo).WithCredentials(credentialStore)
	logger.Info("space chain create gate", "required", cfg.SpaceChainCreateSecretRequired, "secret_configured", cfg.SpaceChainCreateSecret != "")

	// Middleware.
	var tenantMW func(http.Handler) http.Handler
	var apiKeyMW func(http.Handler) http.Handler
	if spendLimitAdjuster != nil {
		tenantMW = middleware.ResolveTenant(tenantRepo, tenantPool, tenantPasswordEncryptor, cfg.ClusterBlacklist, middleware.WithCredentials(credentialStore), middleware.WithSpendLimitAdjuster(spendLimitAdjuster, spendLimitCooldown, autoSpendLimitCfg))
		apiKeyMW = middleware.ResolveApiKey(tenantRepo, tenantPool, tenantPasswordEncryptor, cfg.ClusterBlacklist, middleware.WithCredentials(credentialStore), middleware.WithSpendLimitAdjuster(spendLimitAdjuster, spendLimitCooldown, autoSpendLimitCfg), middleware.WithSpaceChainRepo(spaceChainRepo))
	} else {
		tenantMW = middleware.ResolveTenant(tenantRepo, tenantPool, tenantPasswordEncryptor, cfg.ClusterBlacklist, middleware.WithCredentials(credentialStore))
		apiKeyMW = middleware.ResolveApiKey(tenantRepo, tenantPool, tenantPasswordEncryptor, cfg.ClusterBlacklist, middleware.WithCredentials(credentialStore), middleware.WithSpaceChainRepo(spaceChainRepo))
	}
	rl := middleware.NewRateLimiter(cfg.RateLimit, cfg.RateBurst, cfg.RuntimeUsageInternalSecret)
	defer rl.Stop()
	provisionRL := middleware.NewRateLimiter(cfg.ProvisionRatePerMinute/60, cfg.ProvisionRateBurst, cfg.RuntimeUsageInternalSecret)
	defer provisionRL.Stop()
	rateMW := rl.Middleware()
	tenantAuthMW := tenantMW
	tenantMW = func(next http.Handler) http.Handler {
		return rl.TenantMiddleware()(tenantAuthMW(next))
	}

	activityTracker := service.NewActivityTracker(tenantRepo, logger)

	// Handler.
	srv := handler.NewServer(tenantSvc, uploadTaskRepo, cfg.UploadDir, embedder, llmClient, cfg.EmbedAutoModel, cfg.FTSEnabled, service.IngestMode(cfg.IngestMode), cfg.DBBackend, logger).
		WithProvisionRateLimit(provisionRL.ProvisionMiddleware()).
		WithSpaceChainService(spaceChainSvc, cfg.ChainRecallStopScore).
		WithSpaceRevokeSecret(cfg.SpaceRevokeSecret).
		WithSpaceChainCreateGate(cfg.SpaceChainCreateSecretRequired, cfg.SpaceChainCreateSecret).
		WithImportLimits(service.UploadDailyLimits{Space: cfg.ImportSpaceDailyLimit, Sessions: cfg.ImportSessionDailyLimit}).
		WithMetering(meteringWriter).
		WithRuntimeUsage(runtimeUsageManager).
		WithWebhookService(webhookSvc).
		WithBackground(work).
		WithActivityTracker(activityTracker).
		WithDisableSessionSave(cfg.DisableSessionSave).
		WithAssistantFactExtraction(cfg.FactExtractionIncludeAssistant).
		WithRecallRequestBudget(cfg.RecallRequestTimeout, cfg.RecallResponseReserve)
	tenantPool.OnClose(srv.ForgetTenantDB)
	router := srv.Router(tenantMW, rateMW, apiKeyMW, middleware.CORS(cfg.CORSAllowedOrigins))

	httpSrv := &http.Server{
		Addr:           ":" + cfg.Port,
		Handler:        trackRequests(work, router),
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   15 * time.Minute, // keep transport timeout above sync ingest so callers can receive structured 504s
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}

	// Upload worker (async file ingest).
	uploadWorker := service.NewUploadWorker(
		uploadTaskRepo,
		tenantRepo,
		tenantPool,
		embedder,
		llmClient,
		cfg.EmbedAutoModel,
		cfg.EmbedAutoDims,
		cfg.EmbedDims,
		cfg.FTSEnabled,
		service.IngestMode(cfg.IngestMode),
		logger,
		cfg.WorkerConcurrency,
		tenantPasswordEncryptor,
		activityTracker,
		service.WithAssistantFactExtraction(cfg.FactExtractionIncludeAssistant),
	)
	work.Go("import worker", func(ctx context.Context) {
		if err := uploadWorker.Run(ctx); err != nil {
			logger.Error("upload worker error", "err", err)
		}
	})

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	serveErr := make(chan error, 1)
	go func() {
		logger.Info("starting mnemo server", "port", cfg.Port)
		serveErr <- httpSrv.ListenAndServe()
	}()

	var sig os.Signal
	select {
	case err := <-serveErr:
		logger.Error("server error", "err", err)
		os.Exit(1)
	case sig = <-signals:
	}
	// A second Ctrl-C stops the process at once.
	signal.Reset(syscall.SIGINT)
	logger.Info("received signal, shutting down", "signal", sig, "timeout", cfg.ShutdownTimeout.String())

	// These leave their unfinished work in the database for another instance.
	if runtimeUsageWorkerCancel != nil {
		runtimeUsageWorkerCancel()
	}
	webhookWorkerCancel()
	uploadWorker.Stop()

	delay := cfg.ShutdownDelay
	if sig == syscall.SIGINT {
		delay = 0 // No load balancer behind a terminal.
	}
	drain(logger, httpSrv, work, delay, cfg.ShutdownTimeout)
	// The deferred closes run now, in reverse order: metering, tenant databases,
	// then the control-plane database.
	logger.Info("server stopped")
}

func runMigrateSecrets(args []string) int {
	opts, err := secretmigrate.Parse(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	logger := slog.New(reqid.NewHandler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("failed to load config", "err", err)
		return 1
	}
	db, err := repository.NewDB(cfg.DBBackend, cfg.DSN)
	if err != nil {
		logger.Error("failed to connect database", "err", err)
		return 1
	}
	defer db.Close()

	credentialStore, err := credentials.New(db, cfg.DBBackend, os.Getenv("MNEMO_SPACE_CREDENTIAL_KEYRING_FILE"), cfg.SpaceCredentialWrites)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = credentialStore.CheckSchema(ctx)
		cancel()
	}
	if err != nil {
		logger.Error("credential storage preflight failed", "err", err)
		return 1
	}
	legacyEncryptor, err := encrypt.New(encrypt.Config{
		Type: encrypt.Type(cfg.EncryptType),
		Key:  cfg.EncryptKey,
	})
	if err != nil {
		logger.Error("failed to create legacy encryptor", "err", err)
		return 1
	}
	writeFormat := secrets.WriteFormatLegacy
	protector := (*secrets.Protector)(nil)
	if opts.Mode == secretmigrate.ModeBackfill || opts.Mode == secretmigrate.ModeVerify || opts.Mode == secretmigrate.ModeInspectOutbox {
		// inspect-outbox only reads, so it works before the field kids are configured.
		if opts.Mode != secretmigrate.ModeInspectOutbox {
			writeFormat = secrets.WriteFormatEncV1
		}
		protector, err = secrets.New(credentialStore.Keyring(), legacyEncryptor, writeFormat)
		if err != nil {
			logger.Error("failed to create secret protector", "err", err)
			return 1
		}
	}
	err = secretmigrate.Run(context.Background(), secretmigrate.Deps{
		DB:          db,
		Backend:     cfg.DBBackend,
		Protector:   protector,
		Credentials: credentialStore,
		WriteFormat: cfg.EncryptWriteFormat,
	}, opts, logger)
	if err != nil {
		logger.Error("secret migration failed", "err", err)
		return 1
	}
	return 0
}

func newRuntimeUsageConfig(cfg *config.Config, outbox runtimeusage.OutboxStore) runtimeusage.Config {
	return runtimeusage.Config{
		Enabled:                   cfg.RuntimeUsageEnabled,
		ProviderID:                cfg.RuntimeUsageProviderID,
		BaseURL:                   cfg.RuntimeUsageBaseURL,
		InternalSecret:            cfg.RuntimeUsageInternalSecret,
		Timeout:                   cfg.RuntimeUsageTimeout,
		MeteringTimeout:           cfg.RuntimeUsageMeteringTimeout,
		ReservationTTL:            cfg.RuntimeUsageReservationTTL,
		OperationTTL:              cfg.RuntimeUsageOperationTTL,
		ReservationRetryBaseDelay: cfg.RuntimeUsageRetryBaseDelay,
		ReservationRetryMaxDelay:  cfg.RuntimeUsageRetryMaxDelay,
		FailOpen:                  cfg.RuntimeUsageFailOpen,
		OutboxEnabled:             cfg.RuntimeUsageOutboxEnabled,
		NoticeTimeout:             cfg.RuntimeUsageNoticeTimeout,
		NoticeCacheEnabled:        cfg.RuntimeUsageNoticeCacheEnabled,
		NoticeCacheTTL:            cfg.RuntimeUsageNoticeCacheTTL,
		NoticeStaleTTL:            cfg.RuntimeUsageNoticeStaleTTL,
		Outbox:                    outbox,
	}
}

func redactMeteringURLForLog(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid>"
	}
	return u.Scheme + "://" + u.Host
}
