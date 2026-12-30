package config

import (
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/qiffang/mnemos/server/internal/credentials"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/runtimeusage"
	"github.com/qiffang/mnemos/server/internal/secrets"
)

type Config struct {
	Port      string
	DSN       string
	RateLimit float64
	RateBurst int

	// ShutdownTimeout bounds everything between the stop signal and the exit. It
	// must be shorter than the grace period of the process supervisor.
	// ShutdownDelay is how long the server keeps accepting requests after the
	// signal, while load balancers still send some.
	ShutdownTimeout time.Duration
	ShutdownDelay   time.Duration
	// Env is production unless MNEMO_ENV or APP_ENV says otherwise. Use
	// IsDevelopment to decide whether a check may be relaxed.
	Env string

	ProvisionRatePerMinute float64
	ProvisionRateBurst     int

	// DBBackend selects the database driver: "tidb" (default), "postgres", or "db9".
	DBBackend string

	// Auto-embedding: TiDB Serverless generates embeddings via EMBED_TEXT().
	// When set, takes priority over client-side embedding.
	// Example: "tidbcloud_free/cohere/embed-multilingual-v3"
	EmbedAutoModel string
	EmbedAutoDims  int

	// Client-side embedding provider (optional — omit for keyword-only search).
	EmbedAPIKey  string
	EmbedBaseURL string
	EmbedModel   string
	EmbedDims    int

	LLMAPIKey      string
	LLMBaseURL     string
	LLMModel       string
	LLMTemperature float64
	IngestMode     string

	// FactExtractionIncludeAssistant allows smart ingest to extract durable facts
	// from assistant turns in addition to user turns. Disabled by default.
	FactExtractionIncludeAssistant bool

	// DisableSessionSave skips raw session row persistence for message ingest.
	// Smart ingest still extracts and reconciles facts into insight memories.
	DisableSessionSave bool

	TiDBZeroEnabled          bool
	TiDBZeroAPIURL           string
	TenantPoolMaxIdle        int
	TenantPoolMaxOpen        int
	TenantPoolConnectTimeout time.Duration
	TenantPoolIdleTimeout    time.Duration
	TenantPoolTotalLimit     int
	ChainRecallStopScore     float64
	RecallRequestTimeout     time.Duration
	RecallResponseReserve    time.Duration

	// TiDB Cloud Pool configuration
	TiDBCloudAPIURL                  string
	TiDBCloudPoolID                  string
	TiDBCloudPreferPrivateLink       bool
	TiDBCloudPrivateLinkServiceNames map[string]struct{}

	// FTSEnabled controls whether full-text search is attempted.
	// Set MNEMO_FTS_ENABLED=true only when the TiDB cluster supports
	// FULLTEXT INDEX and FTS_MATCH_WORD with constant strings.
	// Defaults to false (safe for all TiDB Serverless / TiDB Zero tiers).
	FTSEnabled bool

	// WorkerConcurrency controls how many upload tasks are processed in parallel.
	// Defaults to 5.
	WorkerConcurrency int

	// ImportSpaceDailyLimit bounds the imports of one Space in 24 hours, and
	// ImportSessionDailyLimit the session imports of all Spaces. Zero is no limit.
	ImportSpaceDailyLimit   int
	ImportSessionDailyLimit int

	// Metering writes compressed usage batches to a destination URL.
	MeteringEnabled       bool
	MeteringURL           string
	MeteringFlushInterval time.Duration

	// RuntimeUsage enables commercial SaaS quota gating plus runtime usage
	// service metering. Runtime usage metering uses RuntimeUsageBaseURL, not MeteringURL.
	RuntimeUsageEnabled            bool
	RuntimeUsageProviderID         string
	RuntimeUsageBaseURL            string
	RuntimeUsageInternalSecret     string `json:"-"`
	RuntimeUsageTimeout            time.Duration
	RuntimeUsageMeteringTimeout    time.Duration
	RuntimeUsageReservationTTL     time.Duration
	RuntimeUsageOperationTTL       time.Duration
	RuntimeUsageRetryBaseDelay     time.Duration
	RuntimeUsageRetryMaxDelay      time.Duration
	RuntimeUsageFailOpen           bool
	RuntimeUsageOutboxEnabled      bool
	RuntimeUsageNoticeTimeout      time.Duration
	RuntimeUsageNoticeCacheEnabled bool
	RuntimeUsageNoticeCacheTTL     time.Duration
	RuntimeUsageNoticeStaleTTL     time.Duration

	// DebugLLM enables logging of raw LLM response content, which may contain
	// user data. Disabled by default. Enable only in dev/test environments via
	// MNEMO_DEBUG_LLM=true.
	DebugLLM bool

	// Upload directory for file storage.
	// Files are stored at {UploadDir}/{tenantID}/{agentID}/{filename}.
	UploadDir string

	// Encryption configuration for sensitive data like database passwords.
	//
	// ⚠️ IMPORTANT: This is a one-time deployment decision. Once set and tenants
	// are created, MNEMO_ENCRYPT_TYPE must NOT be changed. Switching from "plain"
	// to "md5"/"kms" (or vice versa) on an existing deployment will cause all
	// tenant requests to fail with HTTP 500, as existing passwords won't decrypt
	// with the new scheme. To change encryption, re-deploy with a fresh database
	// or migrate all tenant passwords manually.
	//
	// Supported types:
	//   - "plain": No encryption (default). The server only starts with it when
	//     EncryptWriteFormat is "enc_v1" or AllowPlaintextSecrets is set.
	//   - "md5": AES-GCM encryption with MD5-derived key
	//   - "kms": AWS KMS encryption
	EncryptType string
	// EncryptWriteFormat controls the format used for newly written control-plane
	// secrets. Readers always support both legacy and enc_v1 values.
	EncryptWriteFormat string
	// AllowPlaintextSecrets lets the server start although it would store new
	// control-plane secrets unencrypted. See CheckSecretStorage.
	AllowPlaintextSecrets bool
	SpaceCredentialWrites credentials.WriteMode
	// EncryptKey is the encryption key or KMS key ID.
	// For "md5": the key string used to derive the AES key.
	// For "kms": the KMS key ID, ARN, alias name, or alias ARN.
	EncryptKey string `json:"-"` // Never serialize to JSON

	// ClusterBlacklist is the set of TiDB cluster IDs whose spend-limit errors
	// should be returned as 429 instead of 503. Populated from
	// MNEMO_CLUSTER_BLACKLIST (comma-separated). Empty by default.
	ClusterBlacklist map[string]struct{}

	// AutoSpendLimit controls automatic spend-limit increases for eligible clusters.
	AutoSpendLimitEnabled   bool
	AutoSpendLimitIncrement int
	AutoSpendLimitMax       int
	AutoSpendLimitCooldown  time.Duration

	UTMEnabled bool

	CORSAllowedOrigins []string

	SpaceRevokeSecret string `json:"-"`
	// SpaceChainCreateSecretRequired turns on the create gate: POST
	// /v1alpha2/space-chains then needs "Authorization: Bearer <secret>".
	// Off by default; when off, the Authorization header is not looked at.
	SpaceChainCreateSecretRequired bool
	// SpaceChainCreateSecret is the shared secret for the create gate.
	SpaceChainCreateSecret string `json:"-"` // Never serialize to JSON
}

func Load() (*Config, error) {
	dsn := os.Getenv("MNEMO_DSN")
	if dsn == "" {
		return nil, fmt.Errorf("MNEMO_DSN is required")
	}

	meteringEnabled := envBool("MNEMO_METERING_ENABLED", false)
	meteringURL := ""
	if meteringEnabled {
		var err error
		meteringURL, err = parseMeteringURL(os.Getenv("MNEMO_METERING_URL"))
		if err != nil {
			return nil, err
		}
	}
	runtimeUsageEnabled := envBool("MNEMO_RUNTIME_USAGE_ENABLED", false)
	runtimeUsageFailOpen := envBool("MNEMO_RUNTIME_USAGE_FAIL_OPEN", false)
	runtimeUsageOutboxEnabled, runtimeUsageOutboxSet := envBoolWithSet("MNEMO_RUNTIME_USAGE_OUTBOX_ENABLED", runtimeUsageEnabled)
	runtimeUsageProviderID := ""
	runtimeUsageBaseURL := ""
	if runtimeUsageEnabled {
		var err error
		runtimeUsageBaseURL, err = parseRuntimeUsageBaseURL(os.Getenv("MNEMO_RUNTIME_USAGE_BASE_URL"))
		if err != nil {
			return nil, err
		}
		runtimeUsageProviderID = strings.TrimSpace(os.Getenv("MNEMO_RUNTIME_USAGE_PROVIDER_ID"))
		if strings.TrimSpace(os.Getenv("MNEMO_RUNTIME_USAGE_INTERNAL_SECRET")) == "" {
			return nil, fmt.Errorf("MNEMO_RUNTIME_USAGE_INTERNAL_SECRET is required when MNEMO_RUNTIME_USAGE_ENABLED=true")
		}
		if runtimeUsageOutboxSet && !runtimeUsageOutboxEnabled && !runtimeUsageFailOpen {
			return nil, fmt.Errorf("MNEMO_RUNTIME_USAGE_OUTBOX_ENABLED=false requires MNEMO_RUNTIME_USAGE_FAIL_OPEN=true when runtime usage is enabled")
		}
	}
	runtimeUsageRetryBaseDelay := runtimeusage.DefaultReservationRetryBaseDelay
	runtimeUsageRetryMaxDelay := runtimeusage.DefaultReservationRetryMaxDelay
	if runtimeUsageEnabled {
		var err error
		runtimeUsageRetryBaseDelay, err = envDurationStrict("MNEMO_RUNTIME_USAGE_RESERVATION_RETRY_BASE_DELAY", runtimeUsageRetryBaseDelay)
		if err != nil {
			return nil, err
		}
		runtimeUsageRetryMaxDelay, err = envDurationStrict("MNEMO_RUNTIME_USAGE_RESERVATION_RETRY_MAX_DELAY", runtimeUsageRetryMaxDelay)
		if err != nil {
			return nil, err
		}
	}
	recallRequestTimeout, err := envDurationStrict("MNEMO_RECALL_REQUEST_TIMEOUT", time.Minute)
	if err != nil {
		return nil, err
	}
	recallResponseReserve, err := envDurationStrict("MNEMO_RECALL_RESPONSE_RESERVE", 5*time.Second)
	if err != nil {
		return nil, err
	}
	spaceChainCreateSecretRequired, err := envBoolStrict("MNEMO_SPACE_CHAIN_CREATE_SECRET_REQUIRED", false)
	if err != nil {
		return nil, err
	}

	allowPlaintextSecrets, err := envBoolStrict("MNEMO_ALLOW_PLAINTEXT_SECRETS", false)
	if err != nil {
		return nil, err
	}

	shutdownTimeout, err := envDurationStrict("MNEMO_SHUTDOWN_TIMEOUT", 25*time.Second)
	if err != nil {
		return nil, err
	}
	shutdownDelay, err := envDurationStrict("MNEMO_SHUTDOWN_DELAY", 3*time.Second)
	if err != nil {
		return nil, err
	}
	// 8 seconds go to canceled work and to closing; leave some for running work.
	if shutdownDelay < 0 || shutdownTimeout-shutdownDelay < 10*time.Second {
		return nil, fmt.Errorf("MNEMO_SHUTDOWN_DELAY must not be negative, and MNEMO_SHUTDOWN_TIMEOUT must be at least 10s longer")
	}

	env := strings.ToLower(strings.TrimSpace(envOr("MNEMO_ENV", envOr("APP_ENV", "production"))))
	cfg := &Config{
		Port:                             envOr("MNEMO_PORT", "8080"),
		DSN:                              dsn,
		Env:                              env,
		DBBackend:                        envOr("MNEMO_DB_BACKEND", "tidb"),
		RateLimit:                        envFloat("MNEMO_RATE_LIMIT", 100),
		RateBurst:                        envInt("MNEMO_RATE_BURST", 200),
		ProvisionRatePerMinute:           envFloat("MNEMO_PROVISION_RATE_PER_MINUTE", 3),
		ProvisionRateBurst:               envInt("MNEMO_PROVISION_RATE_BURST", 2),
		EmbedAutoModel:                   os.Getenv("MNEMO_EMBED_AUTO_MODEL"),
		EmbedAutoDims:                    envInt("MNEMO_EMBED_AUTO_DIMS", 1024),
		EmbedAPIKey:                      os.Getenv("MNEMO_EMBED_API_KEY"),
		EmbedBaseURL:                     os.Getenv("MNEMO_EMBED_BASE_URL"),
		EmbedModel:                       os.Getenv("MNEMO_EMBED_MODEL"),
		EmbedDims:                        envInt("MNEMO_EMBED_DIMS", 1536),
		LLMAPIKey:                        os.Getenv("MNEMO_LLM_API_KEY"),
		LLMBaseURL:                       os.Getenv("MNEMO_LLM_BASE_URL"),
		LLMModel:                         envOr("MNEMO_LLM_MODEL", "gpt-4o-mini"),
		LLMTemperature:                   envFloat("MNEMO_LLM_TEMPERATURE", 0.1),
		IngestMode:                       envOr("MNEMO_INGEST_MODE", "smart"),
		FactExtractionIncludeAssistant:   envBool("MNEMO_FACT_EXTRACTION_INCLUDE_ASSISTANT", false),
		DisableSessionSave:               envBool("MNEMO_DISABLE_SESSION_SAVE", false),
		TiDBZeroEnabled:                  envBool("MNEMO_TIDB_ZERO_ENABLED", true),
		TiDBZeroAPIURL:                   envOr("MNEMO_TIDB_ZERO_API_URL", "https://zero.tidbapi.com/v1alpha1"),
		TiDBCloudAPIURL:                  envOr("MNEMO_TIDBCLOUD_API_URL", "https://serverless.tidbapi.com"),
		TiDBCloudPoolID:                  envOr("MNEMO_TIDBCLOUD_POOL_ID", "2"),
		TiDBCloudPreferPrivateLink:       envBool("MNEMO_TIDBCLOUD_PREFER_PRIVATELINK", false),
		TiDBCloudPrivateLinkServiceNames: parseCSVSet(os.Getenv("MNEMO_TIDBCLOUD_PRIVATELINK_SERVICE_NAMES")),
		TenantPoolMaxIdle:                envInt("MNEMO_TENANT_POOL_MAX_IDLE", 5),
		TenantPoolMaxOpen:                envInt("MNEMO_TENANT_POOL_MAX_OPEN", 10),
		TenantPoolConnectTimeout:         envDuration("MNEMO_TENANT_POOL_CONNECT_TIMEOUT", 3*time.Second),
		TenantPoolIdleTimeout:            envDuration("MNEMO_TENANT_POOL_IDLE_TIMEOUT", 10*time.Minute),
		TenantPoolTotalLimit:             envInt("MNEMO_TENANT_POOL_TOTAL_LIMIT", 200),
		ChainRecallStopScore:             envFloat("MNEMO_CHAIN_RECALL_STOP_SCORE", 0.8),
		RecallRequestTimeout:             recallRequestTimeout,
		RecallResponseReserve:            recallResponseReserve,
		ShutdownTimeout:                  shutdownTimeout,
		ShutdownDelay:                    shutdownDelay,
		UploadDir:                        envOr("MNEMO_UPLOAD_DIR", "./uploads"),
		FTSEnabled:                       envBool("MNEMO_FTS_ENABLED", false),
		ImportSpaceDailyLimit:            envInt("MNEMO_IMPORT_SPACE_DAILY_LIMIT", 100),
		ImportSessionDailyLimit:          envInt("MNEMO_IMPORT_SESSION_DAILY_LIMIT", 50),
		WorkerConcurrency:                envInt("MNEMO_WORKER_CONCURRENCY", 5),
		MeteringEnabled:                  meteringEnabled,
		MeteringURL:                      meteringURL,
		MeteringFlushInterval:            envDuration("MNEMO_METERING_FLUSH_INTERVAL", 10*time.Second),
		RuntimeUsageEnabled:              runtimeUsageEnabled,
		RuntimeUsageProviderID:           runtimeUsageProviderID,
		RuntimeUsageBaseURL:              runtimeUsageBaseURL,
		RuntimeUsageInternalSecret:       strings.TrimSpace(os.Getenv("MNEMO_RUNTIME_USAGE_INTERNAL_SECRET")),
		RuntimeUsageTimeout:              envDuration("MNEMO_RUNTIME_USAGE_TIMEOUT", 3*time.Second),
		RuntimeUsageMeteringTimeout:      envDuration("MNEMO_RUNTIME_USAGE_METERING_TIMEOUT", 5*time.Second),
		RuntimeUsageReservationTTL:       envDuration("MNEMO_RUNTIME_USAGE_RESERVATION_TTL", 30*time.Minute),
		RuntimeUsageOperationTTL:         envDuration("MNEMO_RUNTIME_USAGE_OPERATION_TTL", 30*time.Minute),
		RuntimeUsageRetryBaseDelay:       runtimeUsageRetryBaseDelay,
		RuntimeUsageRetryMaxDelay:        runtimeUsageRetryMaxDelay,
		RuntimeUsageFailOpen:             runtimeUsageFailOpen,
		RuntimeUsageOutboxEnabled:        runtimeUsageOutboxEnabled,
		RuntimeUsageNoticeTimeout:        envDuration("MNEMO_RUNTIME_USAGE_NOTICE_TIMEOUT", time.Second),
		RuntimeUsageNoticeCacheEnabled:   envBool("MNEMO_RUNTIME_USAGE_NOTICE_CACHE_ENABLED", true),
		RuntimeUsageNoticeCacheTTL:       envDuration("MNEMO_RUNTIME_USAGE_NOTICE_CACHE_TTL", 30*time.Second),
		RuntimeUsageNoticeStaleTTL:       envDuration("MNEMO_RUNTIME_USAGE_NOTICE_STALE_TTL", 2*time.Minute),
		EncryptType:                      envOr("MNEMO_ENCRYPT_TYPE", "plain"),
		SpaceCredentialWrites:            credentials.WriteMode(envOr("MNEMO_SPACE_CREDENTIAL_WRITES", string(credentials.WriteLegacy))),
		EncryptWriteFormat:               envOr("MNEMO_ENCRYPT_WRITE_FORMAT", secrets.WriteFormatLegacy),
		AllowPlaintextSecrets:            allowPlaintextSecrets,
		EncryptKey:                       os.Getenv("MNEMO_ENCRYPT_KEY"),
		DebugLLM:                         envBool("MNEMO_DEBUG_LLM", false),
		ClusterBlacklist:                 parseClusterBlacklist(os.Getenv("MNEMO_CLUSTER_BLACKLIST")),
		AutoSpendLimitEnabled:            envBool("MNEMO_AUTO_SPEND_LIMIT_ENABLED", false),
		AutoSpendLimitIncrement:          envInt("MNEMO_AUTO_SPEND_LIMIT_INCREMENT", 500),
		AutoSpendLimitMax:                envInt("MNEMO_AUTO_SPEND_LIMIT_MAX", 10000),
		AutoSpendLimitCooldown:           envDuration("MNEMO_AUTO_SPEND_LIMIT_COOLDOWN", 1*time.Hour),
		UTMEnabled:                       envBool("MNEMO_UTM_ENABLED", false),
		CORSAllowedOrigins:               parseCSV(envOr("MNEMO_CORS_ALLOWED_ORIGINS", defaultCORSAllowedOrigins(isDevelopment(env)))),
		SpaceRevokeSecret:                strings.TrimSpace(os.Getenv("MNEMO_SPACE_REVOKE_SECRET")),
		SpaceChainCreateSecretRequired:   spaceChainCreateSecretRequired,
		SpaceChainCreateSecret:           strings.TrimSpace(os.Getenv("MNEMO_SPACE_CHAIN_CREATE_SECRET")),
	}
	// Validate ingest mode.
	switch cfg.IngestMode {
	case "smart", "raw", "":
		// ok
	default:
		return nil, fmt.Errorf("unsupported MNEMO_INGEST_MODE %q; valid values are \"smart\" and \"raw\"", cfg.IngestMode)
	}

	switch cfg.SpaceCredentialWrites {
	case credentials.WriteLegacy, credentials.WriteReferences, credentials.WriteIndependent:
	default:
		return nil, fmt.Errorf("MNEMO_SPACE_CREDENTIAL_WRITES must be legacy, references or independent")
	}

	switch cfg.EncryptWriteFormat {
	case secrets.WriteFormatLegacy, secrets.WriteFormatEncV1:
		// ok
	default:
		return nil, fmt.Errorf("unsupported MNEMO_ENCRYPT_WRITE_FORMAT %q; valid values are %q and %q", cfg.EncryptWriteFormat, secrets.WriteFormatLegacy, secrets.WriteFormatEncV1)
	}

	// Validate DB backend.
	switch cfg.DBBackend {
	case "tidb", "postgres", "db9":
		// ok
	default:
		return nil, fmt.Errorf("unsupported MNEMO_DB_BACKEND %q; valid values are \"tidb\", \"postgres\", and \"db9\"", cfg.DBBackend)
	}

	if (cfg.EmbedAutoModel == "tidbcloud_free/cohere/embed-multilingual-v3" ||
		cfg.EmbedAutoModel == "tidbcloud_free/cohere/embed-english-v3") && cfg.EmbedAutoDims != 1024 {
		return nil, fmt.Errorf("Cohere Embed v3 requires MNEMO_EMBED_AUTO_DIMS=1024")
	}

	if !(cfg.ProvisionRatePerMinute > 0) || math.IsInf(cfg.ProvisionRatePerMinute, 0) {
		return nil, fmt.Errorf("MNEMO_PROVISION_RATE_PER_MINUTE must be positive and finite")
	}
	if cfg.ProvisionRateBurst <= 0 {
		return nil, fmt.Errorf("MNEMO_PROVISION_RATE_BURST must be positive")
	}
	if cfg.ImportSpaceDailyLimit < 0 || cfg.ImportSessionDailyLimit < 0 {
		return nil, fmt.Errorf("MNEMO_IMPORT_SPACE_DAILY_LIMIT and MNEMO_IMPORT_SESSION_DAILY_LIMIT must not be negative; 0 is no limit")
	}
	if cfg.AutoSpendLimitIncrement <= 0 {
		return nil, fmt.Errorf("MNEMO_AUTO_SPEND_LIMIT_INCREMENT must be positive")
	}
	if cfg.AutoSpendLimitMax <= cfg.AutoSpendLimitIncrement {
		return nil, fmt.Errorf("MNEMO_AUTO_SPEND_LIMIT_MAX must be greater than increment")
	}
	if cfg.AutoSpendLimitCooldown <= 0 {
		return nil, fmt.Errorf("MNEMO_AUTO_SPEND_LIMIT_COOLDOWN must be positive")
	}
	if cfg.ChainRecallStopScore < 0 || cfg.ChainRecallStopScore > 1 {
		return nil, fmt.Errorf("MNEMO_CHAIN_RECALL_STOP_SCORE must be between 0 and 1")
	}
	if cfg.RecallRequestTimeout <= 0 {
		return nil, fmt.Errorf("MNEMO_RECALL_REQUEST_TIMEOUT must be positive")
	}
	if cfg.RecallResponseReserve < 0 {
		return nil, fmt.Errorf("MNEMO_RECALL_RESPONSE_RESERVE must not be negative")
	}
	if cfg.RecallResponseReserve >= cfg.RecallRequestTimeout {
		return nil, fmt.Errorf("MNEMO_RECALL_RESPONSE_RESERVE must be less than MNEMO_RECALL_REQUEST_TIMEOUT")
	}
	if cfg.RuntimeUsageNoticeTimeout <= 0 {
		return nil, fmt.Errorf("MNEMO_RUNTIME_USAGE_NOTICE_TIMEOUT must be positive")
	}
	if cfg.RuntimeUsageNoticeCacheTTL <= 0 {
		return nil, fmt.Errorf("MNEMO_RUNTIME_USAGE_NOTICE_CACHE_TTL must be positive")
	}
	if cfg.RuntimeUsageNoticeStaleTTL < 0 {
		return nil, fmt.Errorf("MNEMO_RUNTIME_USAGE_NOTICE_STALE_TTL must not be negative")
	}
	if cfg.RuntimeUsageEnabled {
		if cfg.RuntimeUsageRetryBaseDelay < runtimeusage.MinReservationRetryBaseDelay || cfg.RuntimeUsageRetryBaseDelay > runtimeusage.MaxReservationRetryBaseDelay {
			return nil, fmt.Errorf(
				"MNEMO_RUNTIME_USAGE_RESERVATION_RETRY_BASE_DELAY must be between %s and %s",
				runtimeusage.MinReservationRetryBaseDelay,
				runtimeusage.MaxReservationRetryBaseDelay,
			)
		}
		if cfg.RuntimeUsageRetryMaxDelay < runtimeusage.MinReservationRetryMaxDelay || cfg.RuntimeUsageRetryMaxDelay > runtimeusage.MaxReservationRetryMaxDelay {
			return nil, fmt.Errorf(
				"MNEMO_RUNTIME_USAGE_RESERVATION_RETRY_MAX_DELAY must be between %s and %s",
				runtimeusage.MinReservationRetryMaxDelay,
				runtimeusage.MaxReservationRetryMaxDelay,
			)
		}
		if cfg.RuntimeUsageRetryMaxDelay <= cfg.RuntimeUsageRetryBaseDelay {
			return nil, fmt.Errorf("MNEMO_RUNTIME_USAGE_RESERVATION_RETRY_MAX_DELAY must be greater than MNEMO_RUNTIME_USAGE_RESERVATION_RETRY_BASE_DELAY")
		}
	}
	if cfg.SpaceChainCreateSecretRequired && cfg.SpaceChainCreateSecret == "" {
		return nil, fmt.Errorf("MNEMO_SPACE_CHAIN_CREATE_SECRET is required when MNEMO_SPACE_CHAIN_CREATE_SECRET_REQUIRED=true")
	}

	return cfg, nil
}

// WritesPlaintextSecrets reports whether new control-plane secrets, such as
// tenant database passwords, would be stored unencrypted.
func (c *Config) WritesPlaintextSecrets() bool {
	return c.EncryptWriteFormat != secrets.WriteFormatEncV1 && encrypt.Type(c.EncryptType).IsPlain()
}

// CheckSecretStorage refuses plaintext secret writes unless they are explicitly
// allowed. It is separate from Load because migrate-secrets shares that config
// and must still be able to inspect a deployment that has not moved yet.
func (c *Config) CheckSecretStorage() error {
	if !c.WritesPlaintextSecrets() || c.AllowPlaintextSecrets {
		return nil
	}
	return fmt.Errorf("control-plane secrets, including tenant database passwords, would be stored in plaintext: " +
		"set MNEMO_ENCRYPT_WRITE_FORMAT=enc_v1 and add secret_field_kids to the keyring (existing plaintext values stay readable), " +
		"or set MNEMO_ALLOW_PLAINTEXT_SECRETS=true to accept plaintext storage; " +
		"do not change MNEMO_ENCRYPT_TYPE on a deployment that already has tenants")
}

// IsDevelopment reports whether checks may be relaxed for local development.
// Every other environment name, including an unknown one, is treated as production.
func (c *Config) IsDevelopment() bool {
	return isDevelopment(c.Env)
}

func isDevelopment(env string) bool {
	return env == "development" || env == "dev"
}

// SecurityWarnings describes the settings that leave a security control off, for
// the start-up log. It never includes a secret.
func (c *Config) SecurityWarnings() []string {
	var warnings []string
	switch {
	case c.IsDevelopment():
		warnings = append(warnings, "MNEMO_ENV is development: webhooks may target this machine over plain HTTP, and the default CORS origins include localhost; do not use it for a deployment")
	case c.Env != "production" && c.Env != "prod":
		warnings = append(warnings, "MNEMO_ENV or APP_ENV is not a known environment name; the production rules apply")
	}
	if !c.SpaceChainCreateSecretRequired {
		if c.SpaceChainCreateSecret != "" {
			warnings = append(warnings, "MNEMO_SPACE_CHAIN_CREATE_SECRET is set but not enforced: anyone who can reach this server can create a Space Chain; set MNEMO_SPACE_CHAIN_CREATE_SECRET_REQUIRED=true")
		} else {
			warnings = append(warnings, "anyone who can reach this server can create a Space Chain; set MNEMO_SPACE_CHAIN_CREATE_SECRET and MNEMO_SPACE_CHAIN_CREATE_SECRET_REQUIRED=true to require a secret")
		}
	}
	if c.SpaceCredentialWrites != credentials.WriteIndependent {
		warnings = append(warnings, "the API key of a new Space is also its tenant ID, which the database and Space webhooks contain in plain text; see \"Space credentials\" in README.md before setting MNEMO_SPACE_CREDENTIAL_WRITES=independent")
	}
	return warnings
}

func defaultCORSAllowedOrigins(development bool) string {
	if development {
		return "https://mem9.ai,http://localhost:4321,http://127.0.0.1:4321"
	}
	return "https://mem9.ai"
}

func parseCSV(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envFloat(key string, fallback float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func envBoolWithSet(key string, fallback bool) (bool, bool) {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b, true
		}
	}
	return fallback, false
}

// envBoolStrict reads a boolean after trimming whitespace; an empty value means
// fallback. Unlike envBool, a value that is set but is not a boolean is an
// error, so a typo cannot silently leave a switch off. The error names the
// variable and never repeats the value.
func envBoolStrict(key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean such as true or false", key)
	}
	return value, nil
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

func envDurationStrict(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	duration, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid duration: %w", key, &redactedDurationParseError{cause: err})
	}
	return duration, nil
}

type redactedDurationParseError struct {
	cause error
}

func (e *redactedDurationParseError) Error() string {
	return "invalid duration syntax"
}

func (e *redactedDurationParseError) Unwrap() error {
	return e.cause
}

func parseClusterBlacklist(raw string) map[string]struct{} {
	return parseCSVSet(raw)
}

func parseCSVSet(raw string) map[string]struct{} {
	out := make(map[string]struct{})
	for id := range strings.SplitSeq(raw, ",") {
		if id := strings.TrimSpace(id); id != "" {
			out[id] = struct{}{}
		}
	}
	return out
}

func parseMeteringURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid MNEMO_METERING_URL: %w", err)
	}
	switch u.Scheme {
	case "s3", "http", "https":
		// ok
	default:
		return "", fmt.Errorf("invalid MNEMO_METERING_URL: unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid MNEMO_METERING_URL: host is required")
	}

	return raw, nil
}

func parseRuntimeUsageBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("MNEMO_RUNTIME_USAGE_BASE_URL is required when MNEMO_RUNTIME_USAGE_ENABLED=true")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid MNEMO_RUNTIME_USAGE_BASE_URL")
	}
	switch u.Scheme {
	case "http", "https":
		// ok
	default:
		return "", fmt.Errorf("invalid MNEMO_RUNTIME_USAGE_BASE_URL: unsupported scheme")
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid MNEMO_RUNTIME_USAGE_BASE_URL: host is required")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid MNEMO_RUNTIME_USAGE_BASE_URL: query and fragment are not allowed")
	}

	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

// LogValue returns a slog.Value with sensitive fields masked.
// Use this when logging the config to avoid leaking secrets.
func (c *Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("Port", c.Port),
		slog.String("DBBackend", c.DBBackend),
		slog.String("EncryptType", c.EncryptType),
		slog.String("EncryptWriteFormat", c.EncryptWriteFormat),
		slog.String("SpaceCredentialWrites", string(c.SpaceCredentialWrites)),
		slog.Bool("EncryptKeyConfigured", c.EncryptKey != ""),
		slog.Bool("RuntimeUsageEnabled", c.RuntimeUsageEnabled),
		slog.Bool("RuntimeUsageInternalSecretConfigured", c.RuntimeUsageInternalSecret != ""),
		slog.Bool("SpaceChainCreateSecretRequired", c.SpaceChainCreateSecretRequired),
		slog.Bool("SpaceChainCreateSecretConfigured", c.SpaceChainCreateSecret != ""),
		// Add other non-sensitive fields as needed
	)
}
