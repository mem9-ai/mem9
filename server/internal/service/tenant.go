package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/qiffang/mnemos/server/internal/credentials"
	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/metrics"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/reqid"
	"github.com/qiffang/mnemos/server/internal/tenant"
)

const (
	defaultProvisionDBReadinessTimeout = 30 * time.Second
	defaultProvisionDBRetryDelay       = 500 * time.Millisecond
)

type utmRepo interface {
	Create(ctx context.Context, utm *domain.TenantUTM) error
}

type tenantDBPool interface {
	Backend() string
	Get(ctx context.Context, tenantID, dsn string) (*sql.DB, error)
}

type TenantService struct {
	credentials       *credentials.Store
	tenants           repository.TenantRepo
	utms              utmRepo
	provisioner       tenant.Provisioner
	pool              tenantDBPool
	logger            *slog.Logger
	autoModel         string
	autoDims          int
	clientDims        int
	ftsEnabled        bool
	encryptor                   encrypt.Encryptor
	claimURLEncryptor           encrypt.Encryptor
	provisionDBReadinessTimeout time.Duration
	provisionDBRetryDelay       time.Duration
}

type APIKeyStatusResult struct {
	Status    domain.KeyStatus
	TenantID  string
	ClusterID string
}

func NewTenantService(
	tenants repository.TenantRepo,
	provisioner tenant.Provisioner,
	pool tenantDBPool,
	logger *slog.Logger,
	autoModel string,
	autoDims int,
	clientDims int,
	ftsEnabled bool,
	encryptor encrypt.Encryptor,
) *TenantService {
	return &TenantService{
		tenants:     tenants,
		provisioner: provisioner,
		pool:        pool,
		logger:      logger,
		autoModel:   autoModel,
		autoDims:    autoDims,
		clientDims:  clientDims,
		ftsEnabled:  ftsEnabled,
		encryptor:   encryptor,
	}
}

func (s *TenantService) WithUTMRepo(r utmRepo) *TenantService {
	s.utms = r
	return s
}

func (s *TenantService) WithCredentials(store *credentials.Store) *TenantService {
	s.credentials = store
	return s
}

func (s *TenantService) WithClaimURLEncryptor(enc encrypt.Encryptor) *TenantService {
	s.claimURLEncryptor = enc
	return s
}

// RevokeSpaceKey invalidates access without dropping stored data or billing references.
// It returns the tenant ID whenever the key resolved, even if revocation failed.
func (s *TenantService) RevokeSpaceKey(ctx context.Context, apiKey string) (string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || strings.HasPrefix(apiKey, domain.ChainKeyPrefix) {
		return "", &domain.ValidationError{Field: "X-API-Key", Message: "expected a Space key"}
	}
	if s.credentials == nil {
		return "", errors.New("space credential store unavailable")
	}
	return s.credentials.Revoke(ctx, apiKey)
}

// ResolveActiveSpaceKeys maps each usable Space key to its tenant ID, reading only
// the control-plane database. Unknown keys and inactive Spaces are left out.
func (s *TenantService) ResolveActiveSpaceKeys(ctx context.Context, apiKeys []string) (map[string]string, error) {
	return s.credentials.LookupActive(ctx, apiKeys)
}

// KeyStatus validates a candidate API key against the control-plane tenant row.
func (s *TenantService) KeyStatus(ctx context.Context, apiKey string) (domain.KeyStatus, error) {
	result, err := s.ResolveAPIKeyStatus(ctx, apiKey)
	if err != nil {
		return "", err
	}
	return result.Status, nil
}

func (s *TenantService) ResolveAPIKeyStatus(ctx context.Context, apiKey string) (APIKeyStatusResult, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return APIKeyStatusResult{}, &domain.ValidationError{Field: "X-API-Key", Message: "missing or malformed X-API-Key"}
	}
	if s.tenants == nil {
		return APIKeyStatusResult{}, fmt.Errorf("tenant repository not configured")
	}

	mapping, err := s.credentials.Lookup(ctx, apiKey)
	if err != nil {
		return APIKeyStatusResult{}, err
	}
	t, err := s.tenants.GetByID(ctx, mapping.TenantID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return APIKeyStatusResult{}, domain.ErrNotFound
		}
		return APIKeyStatusResult{}, fmt.Errorf("get tenant for key status: %w", err)
	}

	if t.DeletedAt != nil {
		if t.Status != domain.TenantDeleted && s.logger != nil {
			s.logger.WarnContext(ctx, "tenant deleted_at set with non-deleted status",
				"status", t.Status,
			)
		}
		return APIKeyStatusResult{}, domain.ErrNotFound
	}

	result := APIKeyStatusResult{
		TenantID:  t.ID,
		ClusterID: t.ClusterID,
	}
	switch t.Status {
	case domain.TenantActive:
		result.Status = domain.KeyStatusActive
	case domain.TenantProvisioning, domain.TenantSuspended:
		result.Status = domain.KeyStatusInactive
	case domain.TenantDeleted:
		return APIKeyStatusResult{}, domain.ErrNotFound
	default:
		if s.logger != nil {
			s.logger.WarnContext(ctx, "unknown tenant status for key status",
				"status", t.Status,
			)
		}
		result.Status = domain.KeyStatusInactive
	}
	return result, nil
}

// ProvisionResult.ID is the client API key, regardless of the tenant ID format.
type ProvisionResult struct {
	ID string `json:"id"`
}

type ProvisionRequest struct {
	UTM map[string]string `json:"utm,omitempty"`
}

func (s *TenantService) logProvisionStart(ctx context.Context, req ProvisionRequest) {
	if s.logger == nil {
		return
	}

	s.logger.Info("tenant provision start",
		"request_id", reqid.FromContext(ctx),
		"utm", req.UTM,
	)
}

func (s *TenantService) logProvisionComplete(ctx context.Context, tenantID string, req ProvisionRequest) {
	if s.logger == nil {
		return
	}

	s.logger.Info("tenant provision complete",
		"request_id", reqid.FromContext(ctx),
		"tenant_id", logsafe.TenantID(tenantID),
		"utm", req.UTM,
	)
}

func (s *TenantService) logProvisionFailure(ctx context.Context, tenantID string, req ProvisionRequest, err error) {
	if s.logger == nil {
		return
	}

	attrs := []any{
		"request_id", reqid.FromContext(ctx),
		"utm", req.UTM,
		"err", logsafe.Error(err, tenantID),
	}
	if tenantID != "" {
		attrs = append(attrs, "tenant_id", logsafe.TenantID(tenantID))
	}

	s.logger.Error("tenant provision failed", attrs...)
}

// Provision creates a new cluster and registers it as a tenant.
func (s *TenantService) Provision(ctx context.Context, req ProvisionRequest) (*ProvisionResult, error) {
	s.logProvisionStart(ctx, req)

	if s.pool == nil {
		err := fmt.Errorf("tenant pool not configured")
		s.logProvisionFailure(ctx, "", req, err)
		return nil, err
	}
	if s.pool.Backend() != "tidb" {
		err := &domain.ValidationError{Message: fmt.Sprintf("auto-provisioning requires tidb backend; got %q", s.pool.Backend())}
		s.logProvisionFailure(ctx, "", req, err)
		return nil, err
	}
	if s.provisioner == nil {
		err := &domain.ValidationError{Message: "provisioning not configured"}
		s.logProvisionFailure(ctx, "", req, err)
		return nil, err
	}

	total := time.Now()
	tenantID := ""

	// Step 1: Acquire cluster from provisioner
	t0 := time.Now()
	info, err := s.provisioner.Provision(ctx)
	elapsed := time.Since(t0)
	providerType := s.provisioner.ProviderType()
	s.logger.Info("provision step", "step", "cluster_acquire", "provider", providerType, "duration_ms", elapsed.Milliseconds())
	metrics.ProvisionStepDuration.WithLabelValues("cluster_acquire_" + providerType).Observe(elapsed.Seconds())
	if err != nil {
		metrics.ProvisionTotal.WithLabelValues("error").Inc()
		s.logProvisionFailure(ctx, tenantID, req, err)
		return nil, fmt.Errorf("provision cluster: %w", err)
	}
	tenantID = info.ID
	apiKey := info.ID
	if s.credentials.IssuesIndependentKeys() {
		// Zero can return the cluster ID as info.ID. Neither the cluster
		// nor the new tenant identity may double as a client credential.
		tenantID = credentials.NewTenantID()
		apiKey = uuid.NewString()
	}

	// Encrypt password before storing
	encryptedPassword, err := s.encryptor.Encrypt(ctx, info.Password)
	if err != nil {
		metrics.ProvisionTotal.WithLabelValues("error").Inc()
		s.logProvisionFailure(ctx, tenantID, req, err)
		return nil, fmt.Errorf("encrypt tenant password: %w", err)
	}

	claimURL := info.ClaimURL
	if claimURL != "" && s.claimURLEncryptor != nil {
		encryptedClaimURL, err := s.claimURLEncryptor.Encrypt(ctx, claimURL)
		if err != nil {
			metrics.ProvisionTotal.WithLabelValues("error").Inc()
			s.logProvisionFailure(ctx, tenantID, req, err)
			return nil, fmt.Errorf("encrypt tenant claim URL: %w", err)
		}
		claimURL = encryptedClaimURL
	}

	// Build tenant record
	t := &domain.Tenant{
		ID:             tenantID,
		Name:           tenantID,
		DBHost:         info.Host,
		DBPort:         info.Port,
		DBUser:         info.Username,
		DBPassword:     encryptedPassword,
		DBName:         info.DBName,
		DBTLS:          true,
		Provider:       providerType,
		ClusterID:      info.ClusterID,
		ClaimURL:       claimURL,
		ClaimExpiresAt: info.ClaimExpiresAt,
		Status:         domain.TenantProvisioning,
		SchemaVersion:  0,
	}

	t0 = time.Now()
	if s.credentials != nil {
		err = s.credentials.CreateTenant(ctx, t, apiKey)
	} else {
		err = s.tenants.Create(ctx, t)
	}
	if err != nil {
		metrics.ProvisionTotal.WithLabelValues("error").Inc()
		s.logger.Error("orphaned cluster: tenants.Create failed",
			"tenant_id", logsafe.TenantID(tenantID),
			"cluster_id", logsafe.ClusterIDForTenant(info.ClusterID, tenantID),
			"provider", providerType,
			"err", logsafe.Error(err, tenantID, info.ClusterID))
		s.logProvisionFailure(ctx, tenantID, req, err)
		return nil, fmt.Errorf("create tenant record: %w", err)
	}
	elapsed = time.Since(t0)
	s.logger.Info("provision step", "step", "create_tenant_record", "duration_ms", elapsed.Milliseconds())
	metrics.ProvisionStepDuration.WithLabelValues("create_tenant_record").Observe(elapsed.Seconds())

	// Get DB connection for schema initialization
	// Use plaintext password for DSN (DBPassword in t is encrypted for storage)
	plainTenant := *t
	plainTenant.DBPassword = info.Password
	db, attempts, err := s.getProvisionDB(ctx, tenantID, plainTenant.DSNForBackend(s.pool.Backend()))
	if err != nil {
		if s.logger != nil {
			s.logger.Error("tenant db readiness failed",
				"tenant_id", logsafe.TenantID(tenantID),
				"attempts", attempts,
				"err", logsafe.Error(err, tenantID))
		}
		metrics.ProvisionTotal.WithLabelValues("error").Inc()
		s.logProvisionFailure(ctx, tenantID, req, err)
		return nil, fmt.Errorf("get tenant db: %w", err)
	}
	if attempts > 1 && s.logger != nil {
		s.logger.Info("tenant db became ready after retry",
			"tenant_id", logsafe.TenantID(tenantID),
			"attempts", attempts)
	}

	t0 = time.Now()
	if err := s.provisioner.InitSchema(ctx, db); err != nil {
		if s.logger != nil {
			s.logger.Error("tenant schema init failed", "tenant_id", logsafe.TenantID(tenantID), "err", logsafe.Error(err, tenantID))
		}
		metrics.ProvisionTotal.WithLabelValues("error").Inc()
		s.logProvisionFailure(ctx, tenantID, req, err)
		return nil, fmt.Errorf("init tenant schema: %w", err)
	}
	elapsed = time.Since(t0)
	s.logger.Info("provision step", "step", "init_schema", "duration_ms", elapsed.Milliseconds())
	metrics.ProvisionStepDuration.WithLabelValues("init_schema").Observe(elapsed.Seconds())

	t0 = time.Now()
	if err := s.tenants.UpdateSchemaVersion(ctx, tenantID, 1); err != nil {
		metrics.ProvisionTotal.WithLabelValues("error").Inc()
		s.logProvisionFailure(ctx, tenantID, req, err)
		return nil, fmt.Errorf("update schema version: %w", err)
	}
	elapsed = time.Since(t0)
	s.logger.Info("provision step", "step", "update_schema_version", "duration_ms", elapsed.Milliseconds())
	metrics.ProvisionStepDuration.WithLabelValues("update_schema_version").Observe(elapsed.Seconds())

	t0 = time.Now()
	if err := s.tenants.UpdateStatus(ctx, tenantID, domain.TenantActive); err != nil {
		metrics.ProvisionTotal.WithLabelValues("error").Inc()
		s.logProvisionFailure(ctx, tenantID, req, err)
		return nil, fmt.Errorf("activate tenant: %w", err)
	}
	elapsed = time.Since(t0)
	s.logger.Info("provision step", "step", "update_status", "duration_ms", elapsed.Milliseconds())
	metrics.ProvisionStepDuration.WithLabelValues("update_status").Observe(elapsed.Seconds())

	totalElapsed := time.Since(total)
	s.logger.Info("provision step", "step", "total", "duration_ms", totalElapsed.Milliseconds(), "tenant_id", logsafe.TenantID(tenantID))
	metrics.ProvisionStepDuration.WithLabelValues("total").Observe(totalElapsed.Seconds())
	metrics.ProvisionTotal.WithLabelValues("success").Inc()
	s.logProvisionComplete(ctx, tenantID, req)

	if len(req.UTM) > 0 && s.utms != nil {
		utm := utmFromRequest(tenantID, req.UTM)
		if err := s.utms.Create(ctx, utm); err != nil {
			s.logger.Warn("utm save failed (non-fatal)", "tenant_id", logsafe.TenantID(tenantID), "err", logsafe.Error(err, tenantID))
		}
	}

	return &ProvisionResult{ID: apiKey}, nil
}

func (s *TenantService) getProvisionDB(ctx context.Context, tenantID, dsn string) (*sql.DB, int, error) {
	timeout := s.provisionDBReadinessTimeout
	if timeout <= 0 {
		timeout = defaultProvisionDBReadinessTimeout
	}
	retryDelay := s.provisionDBRetryDelay
	if retryDelay <= 0 {
		retryDelay = defaultProvisionDBRetryDelay
	}
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	attempts := 0
	for {
		attempts++
		db, err := s.pool.Get(readyCtx, tenantID, dsn)
		if err == nil {
			return db, attempts, nil
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			return nil, attempts, err
		}
		lastErr = err
		if readyCtx.Err() != nil {
			return nil, attempts, fmt.Errorf("tenant db readiness deadline exceeded after %d attempts: %w", attempts, lastErr)
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-readyCtx.Done():
			timer.Stop()
			return nil, attempts, fmt.Errorf("tenant db readiness deadline exceeded after %d attempts: %w", attempts, lastErr)
		case <-timer.C:
		}
	}
}

// GetInfo returns tenant info including agent and memory counts.
func (s *TenantService) GetInfo(ctx context.Context, tenantID string) (*domain.TenantInfo, error) {
	t, err := s.tenants.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	// Decrypt password before using
	decryptedPassword, err := s.encryptor.Decrypt(ctx, t.DBPassword)
	if err != nil {
		return nil, fmt.Errorf("decrypt tenant password: %w", err)
	}
	t.DBPassword = decryptedPassword

	if s.pool == nil {
		return nil, fmt.Errorf("tenant pool not configured")
	}
	db, err := s.pool.Get(ctx, tenantID, t.DSNForBackend(s.pool.Backend()))
	if err != nil {
		return nil, err
	}

	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM memories").Scan(&count); err != nil {
		return nil, err
	}

	return &domain.TenantInfo{
		TenantID:    t.ID,
		Name:        t.Name,
		Status:      t.Status,
		Provider:    t.Provider,
		MemoryCount: count,
		CreatedAt:   t.CreatedAt,
	}, nil
}

func (s *TenantService) EnsureRuntimeSchema(ctx context.Context, db *sql.DB) error {
	backend := "tidb"
	if s.pool != nil {
		backend = s.pool.Backend()
	}
	switch backend {
	case "tidb":
		if err := tenant.EnsureTiDBTenantRuntimeSchema(ctx, db, s.autoModel, s.autoDims, s.clientDims, s.ftsEnabled); err != nil {
			return fmt.Errorf("ensure runtime schema: tidb: %w", err)
		}
		return nil
	case "postgres", "db9":
		if err := tenant.ValidatePostgresMemoryRuntimeSchema(ctx, db, backend); err != nil {
			return fmt.Errorf("ensure runtime schema: %s: %w", backend, err)
		}
		return nil
	default:
		return fmt.Errorf("ensure runtime schema: unsupported backend %q", backend)
	}
}

func utmFromRequest(tenantID string, raw map[string]string) *domain.TenantUTM {
	return &domain.TenantUTM{
		TenantID: tenantID,
		Source:   raw["utm_source"],
		Medium:   raw["utm_medium"],
		Campaign: raw["utm_campaign"],
		Content:  raw["utm_content"],
	}
}
