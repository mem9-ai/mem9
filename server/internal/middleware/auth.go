package middleware

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/sync/errgroup"

	"github.com/qiffang/mnemos/server/internal/credentials"
	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/tenant"
)

type contextKey string

const authInfoKey contextKey = "authInfo"

const AgentIDHeader = "X-Mnemo-Agent-Id"
const APIKeyHeader = "X-API-Key"

type tenantDBGetter interface {
	Get(ctx context.Context, tenantID string, dsn string) (*sql.DB, error)
	Backend() string
}

type authOption func(*authConfig)

type authConfig struct {
	spendLimitAdjuster tenant.SpendLimitAdjuster
	spendLimitCooldown *SpendLimitCooldown
	autoSpendLimitCfg  AutoSpendLimitConfig
	spaceChains        repository.SpaceChainRepo
	credentials        *credentials.Store
}

// AutoSpendLimitConfig controls auto spend-limit adjustment behavior.
type AutoSpendLimitConfig struct {
	Enabled   bool
	Increment int
	Max       int
}

// WithSpendLimitAdjuster wires spend-limit adjustment dependencies into auth middleware.
func WithSpendLimitAdjuster(adjuster tenant.SpendLimitAdjuster, cooldown *SpendLimitCooldown, cfg AutoSpendLimitConfig) authOption {
	return func(c *authConfig) {
		c.spendLimitAdjuster = adjuster
		c.spendLimitCooldown = cooldown
		c.autoSpendLimitCfg = cfg
	}
}

func WithSpaceChainRepo(chains repository.SpaceChainRepo) authOption {
	return func(c *authConfig) {
		c.spaceChains = chains
	}
}

func WithCredentials(store *credentials.Store) authOption {
	return func(c *authConfig) { c.credentials = store }
}

func lookupCredentialTenant(ctx context.Context, repo repository.TenantRepo, key string, store *credentials.Store) (*domain.Tenant, string, error) {
	mapping, err := store.Lookup(ctx, key)
	if err != nil {
		return nil, "", err
	}
	// Even after stopping new registrations, split tenants must keep
	// producing reference-only retries on every instance.
	if !store.WritesReferences() && !credentials.IsInternalTenantID(mapping.TenantID) {
		mapping.ID = ""
	}
	t, err := repo.GetByID(ctx, mapping.TenantID)
	return t, mapping.ID, err
}

func isSpendLimitError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "usage quota being exhausted")
}

func classifyConnError(blacklist map[string]struct{}, clusterID string, err error) string {
	if _, blocked := blacklist[clusterID]; blocked && isSpendLimitError(err) {
		return "cluster_quota_exhausted"
	}
	return "connection_error"
}

type authResolutionError struct {
	status  int
	message string
	err     error
}

func (e *authResolutionError) Error() string {
	if e == nil {
		return ""
	}
	if e.err != nil {
		return e.err.Error()
	}
	return e.message
}

func (e *authResolutionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// maxParallelChainNodes keeps one request to a long chain from taking every open
// slot of the tenant pool at once.
const maxParallelChainNodes = 32

func resolveSpaceChainAuthNodes(
	ctx context.Context,
	chainID string,
	nodes []domain.SpaceChainNode,
	tenantRepo repository.TenantRepo,
	pool tenantDBGetter,
	enc encrypt.Encryptor,
	clusterBlacklist map[string]struct{},
) ([]domain.ChainAuthNode, time.Duration, error) {
	resolved := make([]domain.ChainAuthNode, len(nodes))
	var totalPoolNanos atomic.Int64
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxParallelChainNodes)

	for i, node := range nodes {
		i, node := i, node
		group.Go(func() error {
			t, err := tenantRepo.GetByID(groupCtx, node.TenantID)
			if err != nil || t == nil || t.DeletedAt != nil || t.Status != domain.TenantActive {
				slog.ErrorContext(groupCtx, "space chain node tenant unavailable",
					"chain_id", chainID,
					"node_position", node.Position,
					"tenant_id", logsafe.TenantID(node.TenantID),
					"err", logsafe.Error(err, node.TenantID))
				return &authResolutionError{
					status:  http.StatusServiceUnavailable,
					message: "chain node tenant unavailable",
					err:     err,
				}
			}

			decryptedPassword, err := enc.Decrypt(groupCtx, t.DBPassword)
			if err != nil {
				return &authResolutionError{
					status:  http.StatusInternalServerError,
					message: "failed to decrypt tenant credentials",
					err:     err,
				}
			}
			t.DBPassword = decryptedPassword

			poolStart := time.Now()
			db, err := pool.Get(groupCtx, t.ID, t.DSNForBackend(pool.Backend()))
			poolDuration := time.Since(poolStart)
			totalPoolNanos.Add(int64(poolDuration))
			if err != nil {
				slog.ErrorContext(groupCtx, "cannot connect to space chain node database",
					"chain_id", chainID,
					"node_position", node.Position,
					"tenant_id", logsafe.TenantID(t.ID),
					"cluster_id", logsafe.ClusterIDForTenant(t.ClusterID, t.ID),
					"duration_ms", poolDuration.Milliseconds(),
					"classified_reason", classifyConnError(clusterBlacklist, t.ClusterID, err),
					"err", logsafe.Error(err, t.ID, t.ClusterID))
				switch {
				case errors.Is(err, domain.ErrSchemaIncompatible):
					return &authResolutionError{
						status:  http.StatusConflict,
						message: err.Error(),
						err:     err,
					}
				case isBlacklistedSpendLimitError(clusterBlacklist, t.ClusterID, err):
					return &authResolutionError{
						status:  http.StatusTooManyRequests,
						message: "cluster quota exhausted",
						err:     err,
					}
				default:
					return &authResolutionError{
						status:  http.StatusServiceUnavailable,
						message: "chain node tenant unavailable",
						err:     err,
					}
				}
			}

			resolved[i] = domain.ChainAuthNode{
				SpaceChainNode: node,
				TenantDB:       db,
				ClusterID:      t.ClusterID,
			}
			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return nil, time.Duration(totalPoolNanos.Load()), err
	}
	return resolved, time.Duration(totalPoolNanos.Load()), nil
}

func isBlacklistedSpendLimitError(blacklist map[string]struct{}, clusterID string, err error) bool {
	_, blocked := blacklist[clusterID]
	return blocked && isSpendLimitError(err)
}

// ResolveTenant is middleware that extracts {tenantID} from the URL path,
// validates the tenant exists and is active, obtains a DB connection from the
// pool, and stores an AuthInfo in the request context.
func ResolveTenant(
	tenantRepo repository.TenantRepo,
	pool tenantDBGetter,
	enc encrypt.Encryptor,
	clusterBlacklist map[string]struct{},
	opts ...authOption,
) func(http.Handler) http.Handler {
	state := authConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&state)
		}
	}
	_ = state

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authStart := time.Now()
			tenantID := strings.TrimSpace(chi.URLParam(r, "tenantID"))
			if tenantID == "" {
				writeError(w, http.StatusBadRequest, "missing tenant ID in path")
				return
			}

			lookupStart := time.Now()
			t, credentialID, err := lookupCredentialTenant(r.Context(), tenantRepo, tenantID, state.credentials)
			lookupDuration := time.Since(lookupStart)
			if err != nil {
				if state.credentials != nil && !errors.Is(err, domain.ErrNotFound) {
					writeError(w, http.StatusServiceUnavailable, "auth backend unavailable; retry request")
					return
				}
				writeError(w, http.StatusNotFound, "tenant not found")
				return
			}

			// Starter tenants retain their status exemption, but never bypass soft deletion.
			if t.DeletedAt != nil || (t.Status != domain.TenantActive && t.Provider != tenant.StarterProvisionerType) {
				writeError(w, http.StatusForbidden, "tenant is not active")
				return
			}

			// Decrypt password before using
			decryptStart := time.Now()
			decryptedPassword, err := enc.Decrypt(r.Context(), t.DBPassword)
			decryptDuration := time.Since(decryptStart)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to decrypt tenant credentials")
				return
			}
			t.DBPassword = decryptedPassword

			poolStart := time.Now()
			db, err := pool.Get(r.Context(), t.ID, t.DSNForBackend(pool.Backend()))
			poolDuration := time.Since(poolStart)
			if err != nil {
				isStarterOrZero := t.Provider == tenant.StarterProvisionerType || t.Provider == tenant.ZeroProvisionerType
				if state.spendLimitAdjuster != nil && state.autoSpendLimitCfg.Enabled && isSpendLimitError(err) {
					if isStarterOrZero && state.spendLimitCooldown.TryStartRaise(t.ClusterID) {
						adjuster := state.spendLimitAdjuster
						cool := state.spendLimitCooldown
						cfg := state.autoSpendLimitCfg
						cid := t.ClusterID
						go func() {
							succeeded := false
							defer func() {
								if !succeeded {
									cool.RecordFailure(cid)
								}
							}()
							ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
							defer cancel()
							currentLimit, err := adjuster.GetSpendLimit(ctx, cid)
							if err != nil {
								slog.ErrorContext(ctx, "auto spend limit: get current limit failed",
									"cluster_id", logsafe.ClusterIDForTenant(cid, t.ID), "err", logsafe.Error(err, cid))
								return
							}
							newLimit := min(currentLimit+cfg.Increment, cfg.Max)
							if newLimit <= currentLimit {
								slog.InfoContext(ctx, "auto spend limit: already at max cap",
									"cluster_id", logsafe.ClusterIDForTenant(cid, t.ID), "current", currentLimit, "max", cfg.Max)
								return
							}
							if err := adjuster.IncreaseSpendLimit(ctx, cid, newLimit); err != nil {
								slog.ErrorContext(ctx, "auto spend limit: PATCH failed",
									"cluster_id", logsafe.ClusterIDForTenant(cid, t.ID), "from_amount", currentLimit, "to_amount", newLimit, "err", logsafe.Error(err, cid))
								return
							}
							succeeded = true
							cool.RecordSuccess(cid)
							slog.InfoContext(ctx, "auto spend limit: increased",
								"cluster_id", logsafe.ClusterIDForTenant(cid, t.ID), "from_amount", currentLimit, "to_amount", newLimit)
						}()
					}
				}
				slog.ErrorContext(r.Context(), "cannot connect to tenant database", "cluster_id", logsafe.ClusterIDForTenant(t.ClusterID, t.ID), "duration_ms", poolDuration.Milliseconds(), "classified_reason", classifyConnError(clusterBlacklist, t.ClusterID, err), "err", logsafe.Error(err, t.ClusterID))
				if errors.Is(err, domain.ErrSchemaIncompatible) {
					writeError(w, http.StatusConflict, err.Error())
					return
				}
				if _, blocked := clusterBlacklist[t.ClusterID]; blocked && isSpendLimitError(err) {
					writeError(w, http.StatusTooManyRequests, "cluster quota exhausted")
					return
				}
				writeError(w, http.StatusServiceUnavailable, "cannot connect to tenant database")
				return
			}
			slog.InfoContext(r.Context(), "tenant auth resolved",
				"auth_mode", "path_tenant",
				"cluster_id", logsafe.ClusterIDForTenant(t.ClusterID, t.ID),
				"tenant_lookup_ms", lookupDuration.Milliseconds(),
				"decrypt_ms", decryptDuration.Milliseconds(),
				"pool_get_ms", poolDuration.Milliseconds(),
				"total_ms", time.Since(authStart).Milliseconds(),
			)

			info := &domain.AuthInfo{
				TenantID:      t.ID,
				TenantDB:      db,
				ClusterID:     t.ClusterID,
				APIKeySubject: tenantID,
				CredentialID:  credentialID,
			}
			if agentID := r.Header.Get(AgentIDHeader); agentID != "" {
				info.AgentName = agentID
			}

			ctx := context.WithValue(r.Context(), authInfoKey, info)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// ResolveApiKey is middleware that extracts X-API-Key from the request headers,
// validates the tenant exists and is active, obtains a DB connection from the
// pool, and stores an AuthInfo in the request context.
func ResolveApiKey(
	tenantRepo repository.TenantRepo,
	pool tenantDBGetter,
	enc encrypt.Encryptor,
	clusterBlacklist map[string]struct{},
	opts ...authOption,
) func(http.Handler) http.Handler {
	state := authConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&state)
		}
	}
	_ = state

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authStart := time.Now()
			apiKey := strings.TrimSpace(r.Header.Get(APIKeyHeader))
			if apiKey == "" {
				writeError(w, http.StatusBadRequest, "missing API key")
				return
			}

			if strings.HasPrefix(apiKey, domain.ChainKeyPrefix) {
				if state.spaceChains == nil {
					writeError(w, http.StatusServiceUnavailable, "space chain auth unavailable")
					return
				}
				chainLookupStart := time.Now()
				chain, err := state.spaceChains.GetByKey(r.Context(), apiKey)
				chainLookupDuration := time.Since(chainLookupStart)
				if err != nil {
					writeError(w, http.StatusBadRequest, "invalid API key")
					return
				}
				if len(chain.Nodes) == 0 {
					writeError(w, http.StatusBadRequest, "Space Chain has no nodes.")
					return
				}

				info := &domain.AuthInfo{
					Chain: &domain.ChainAuth{
						ChainID: chain.ID,
						APIKey:  apiKey,
						Nodes:   make([]domain.ChainAuthNode, 0, len(chain.Nodes)),
					},
				}
				if agentID := r.Header.Get(AgentIDHeader); agentID != "" {
					info.AgentName = agentID
				}

				info.APIKeySubject = apiKey
				if state.credentials.WritesReferences() {
					for _, binding := range chain.Bindings {
						if binding.ChainAPIKey == apiKey && !binding.Disabled {
							info.CredentialID = binding.ID
							break
						}
					}
					if info.CredentialID == "" {
						writeError(w, http.StatusBadRequest, "invalid API key")
						return
					}
				}

				nodes, totalPoolDuration, err := resolveSpaceChainAuthNodes(
					r.Context(),
					chain.ID,
					chain.Nodes,
					tenantRepo,
					pool,
					enc,
					clusterBlacklist,
				)
				if err != nil {
					var authErr *authResolutionError
					if errors.As(err, &authErr) {
						writeError(w, authErr.status, authErr.message)
					} else {
						writeError(w, http.StatusServiceUnavailable, "chain node tenant unavailable")
					}
					return
				}
				info.Chain.Nodes = nodes

				slog.InfoContext(r.Context(), "tenant auth resolved",
					"auth_mode", "space_chain_key",
					"chain_id", chain.ID,
					"nodes", len(info.Chain.Nodes),
					"chain_lookup_ms", chainLookupDuration.Milliseconds(),
					"pool_get_ms", totalPoolDuration.Milliseconds(),
					"total_ms", time.Since(authStart).Milliseconds(),
				)
				ctx := context.WithValue(r.Context(), authInfoKey, info)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			lookupStart := time.Now()
			t, credentialID, err := lookupCredentialTenant(r.Context(), tenantRepo, apiKey, state.credentials)
			lookupDuration := time.Since(lookupStart)
			if err != nil {
				if state.credentials != nil && !errors.Is(err, domain.ErrNotFound) {
					writeError(w, http.StatusServiceUnavailable, "auth backend unavailable; retry request")
					return
				}
				writeError(w, http.StatusBadRequest, "invalid API key")
				return
			}
			if t.DeletedAt != nil || t.Status != domain.TenantActive {
				writeError(w, http.StatusBadRequest, "invalid API key")
				return
			}

			// Decrypt password before using
			decryptStart := time.Now()
			decryptedPassword, err := enc.Decrypt(r.Context(), t.DBPassword)
			decryptDuration := time.Since(decryptStart)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to decrypt tenant credentials")
				return
			}
			t.DBPassword = decryptedPassword

			poolStart := time.Now()
			db, err := pool.Get(r.Context(), t.ID, t.DSNForBackend(pool.Backend()))
			poolDuration := time.Since(poolStart)
			if err != nil {
				isStarterOrZero := t.Provider == tenant.StarterProvisionerType || t.Provider == tenant.ZeroProvisionerType
				if state.spendLimitAdjuster != nil && state.autoSpendLimitCfg.Enabled && isSpendLimitError(err) {
					if isStarterOrZero && state.spendLimitCooldown.TryStartRaise(t.ClusterID) {
						adjuster := state.spendLimitAdjuster
						cool := state.spendLimitCooldown
						cfg := state.autoSpendLimitCfg
						cid := t.ClusterID
						go func() {
							succeeded := false
							defer func() {
								if !succeeded {
									cool.RecordFailure(cid)
								}
							}()
							ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
							defer cancel()
							currentLimit, err := adjuster.GetSpendLimit(ctx, cid)
							if err != nil {
								slog.ErrorContext(ctx, "auto spend limit: get current limit failed",
									"cluster_id", logsafe.ClusterIDForTenant(cid, t.ID), "err", logsafe.Error(err, cid))
								return
							}
							newLimit := min(currentLimit+cfg.Increment, cfg.Max)
							if newLimit <= currentLimit {
								slog.InfoContext(ctx, "auto spend limit: already at max cap",
									"cluster_id", logsafe.ClusterIDForTenant(cid, t.ID), "current", currentLimit, "max", cfg.Max)
								return
							}
							if err := adjuster.IncreaseSpendLimit(ctx, cid, newLimit); err != nil {
								slog.ErrorContext(ctx, "auto spend limit: PATCH failed",
									"cluster_id", logsafe.ClusterIDForTenant(cid, t.ID), "from_amount", currentLimit, "to_amount", newLimit, "err", logsafe.Error(err, cid))
								return
							}
							succeeded = true
							cool.RecordSuccess(cid)
							slog.InfoContext(ctx, "auto spend limit: increased",
								"cluster_id", logsafe.ClusterIDForTenant(cid, t.ID), "from_amount", currentLimit, "to_amount", newLimit)
						}()
					}
				}
				slog.ErrorContext(r.Context(), "cannot connect to tenant database", "cluster_id", logsafe.ClusterIDForTenant(t.ClusterID, t.ID), "duration_ms", poolDuration.Milliseconds(), "classified_reason", classifyConnError(clusterBlacklist, t.ClusterID, err), "err", logsafe.Error(err, t.ClusterID))
				if errors.Is(err, domain.ErrSchemaIncompatible) {
					writeError(w, http.StatusConflict, err.Error())
					return
				}
				if _, blocked := clusterBlacklist[t.ClusterID]; blocked && isSpendLimitError(err) {
					writeError(w, http.StatusTooManyRequests, "cluster quota exhausted")
					return
				}
				writeError(w, http.StatusServiceUnavailable, "cannot connect to tenant database")
				return
			}
			slog.InfoContext(r.Context(), "tenant auth resolved",
				"auth_mode", "api_key",
				"cluster_id", logsafe.ClusterIDForTenant(t.ClusterID, t.ID),
				"tenant_lookup_ms", lookupDuration.Milliseconds(),
				"decrypt_ms", decryptDuration.Milliseconds(),
				"pool_get_ms", poolDuration.Milliseconds(),
				"total_ms", time.Since(authStart).Milliseconds(),
			)

			info := &domain.AuthInfo{
				TenantID:      t.ID,
				TenantDB:      db,
				ClusterID:     t.ClusterID,
				APIKeySubject: apiKey,
				CredentialID:  credentialID,
			}
			if agentID := r.Header.Get(AgentIDHeader); agentID != "" {
				info.AgentName = agentID
			}

			ctx := context.WithValue(r.Context(), authInfoKey, info)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func AuthFromContext(ctx context.Context) *domain.AuthInfo {
	info, _ := ctx.Value(authInfoKey).(*domain.AuthInfo)
	return info
}

// WithAuthContext returns a copy of ctx carrying the given AuthInfo.
// Exported for use in handler tests.
func WithAuthContext(ctx context.Context, info *domain.AuthInfo) context.Context {
	return context.WithValue(ctx, authInfoKey, info)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
