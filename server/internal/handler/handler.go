package handler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/qiffang/mnemos/server/internal/background"
	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/embed"
	"github.com/qiffang/mnemos/server/internal/llm"
	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/metering"
	"github.com/qiffang/mnemos/server/internal/metrics"
	"github.com/qiffang/mnemos/server/internal/middleware"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/reqid"
	"github.com/qiffang/mnemos/server/internal/runtimeusage"
	"github.com/qiffang/mnemos/server/internal/service"
	"github.com/qiffang/mnemos/server/internal/webhook"
)

// Server holds the HTTP handlers and their dependencies.
type Server struct {
	tenant                *service.TenantService
	chains                *service.SpaceChainService
	uploadTasks           repository.UploadTaskRepo
	uploadDir             string
	uploadChecker         *service.UploadChecker
	embedder              *embed.Embedder
	llmClient             *llm.Client
	autoModel             string
	ftsEnabled            bool
	ingestMode            service.IngestMode
	dbBackend             string
	logger                *slog.Logger
	metering              metering.Writer
	runtimeUsage          runtimeusage.Manager
	webhooks              *webhook.Service
	activity              *service.ActivityTracker
	startedAt             time.Time
	svcCache              sync.Map
	background            *background.Group
	chainRecallStopScore  float64
	disableSessionSave    bool
	includeAssistantFacts bool
	recallRequestTimeout  time.Duration
	recallResponseReserve time.Duration
	provisionRateLimit    func(http.Handler) http.Handler
	spaceRevokeDigest     [sha256.Size]byte
	// chainCreateGateRequired is the create gate switch for POST /v1alpha2/space-chains.
	// Only a digest of the create secret is kept.
	chainCreateGateRequired bool
	chainCreateSecretDigest [sha256.Size]byte
}

// NewServer creates a new HTTP handler server.
func NewServer(
	tenantSvc *service.TenantService,
	uploadTasks repository.UploadTaskRepo,
	uploadDir string,
	embedder *embed.Embedder,
	llmClient *llm.Client,
	autoModel string,
	ftsEnabled bool,
	ingestMode service.IngestMode,
	dbBackend string,
	logger *slog.Logger,
) *Server {
	return &Server{
		tenant:                tenantSvc,
		uploadTasks:           uploadTasks,
		uploadDir:             uploadDir,
		uploadChecker:         service.NewUploadChecker(uploadTasks, llmClient != nil && ingestMode != service.ModeRaw),
		embedder:              embedder,
		llmClient:             llmClient,
		autoModel:             autoModel,
		ftsEnabled:            ftsEnabled,
		ingestMode:            ingestMode,
		dbBackend:             dbBackend,
		logger:                logger,
		startedAt:             time.Now().UTC(),
		chainRecallStopScore:  0.8,
		recallRequestTimeout:  defaultRecallRequestTimeout,
		recallResponseReserve: defaultRecallResponseReserve,
	}
}

// WithBackground tracks the work that continues after a response in group, so the
// process can wait for it before it stops. Handlers must start such work with
// s.background.Go, never with a bare go statement.
func (s *Server) WithBackground(group *background.Group) *Server {
	s.background = group
	return s
}

func (s *Server) WithSpaceChainService(chains *service.SpaceChainService, stopScore float64) *Server {
	s.chains = chains
	if stopScore >= 0 {
		s.chainRecallStopScore = stopScore
	}
	return s
}

// WithSpaceRevokeSecret enables service-only revocation. An empty secret disables it.
func (s *Server) WithSpaceRevokeSecret(secret string) *Server {
	s.spaceRevokeDigest = sha256.Sum256([]byte(strings.TrimSpace(secret)))
	return s
}

// WithSpaceChainCreateGate sets the create gate for POST /v1alpha2/space-chains.
// While required is false the Authorization header is not looked at. While it
// is true, creation needs "Authorization: Bearer <secret>". Whitespace around
// the secret is ignored, as it is when configuration is loaded. An empty secret
// then refuses every creation, because the token read from a request is never
// empty. The secret itself is not kept, only its digest.
func (s *Server) WithSpaceChainCreateGate(required bool, secret string) *Server {
	s.chainCreateGateRequired = required
	s.chainCreateSecretDigest = sha256.Sum256([]byte(strings.TrimSpace(secret)))
	return s
}

func (s *Server) WithProvisionRateLimit(mw func(http.Handler) http.Handler) *Server {
	s.provisionRateLimit = mw
	return s
}

// WithImportLimits limits the imports of 24 hours. Zero is no limit.
func (s *Server) WithImportLimits(limits service.UploadDailyLimits) *Server {
	s.uploadChecker.SetDailyLimits(limits)
	return s
}

func (s *Server) WithMetering(writer metering.Writer) *Server {
	s.metering = writer
	return s
}

func (s *Server) WithRuntimeUsage(manager runtimeusage.Manager) *Server {
	s.runtimeUsage = manager
	return s
}

func (s *Server) WithWebhookService(service *webhook.Service) *Server {
	s.webhooks = service
	return s
}

func (s *Server) WithActivityTracker(tracker *service.ActivityTracker) *Server {
	s.activity = tracker
	return s
}

func (s *Server) WithDisableSessionSave(disabled bool) *Server {
	s.disableSessionSave = disabled
	return s
}

func (s *Server) WithAssistantFactExtraction(enabled bool) *Server {
	s.includeAssistantFacts = enabled
	return s
}

func (s *Server) WithRecallRequestBudget(timeout, responseReserve time.Duration) *Server {
	s.recallRequestTimeout = timeout
	s.recallResponseReserve = responseReserve
	return s
}

// resolvedSvc holds the correct service instances for a request.
// Services are always backed by the tenant's dedicated DB.
type resolvedSvc struct {
	memory  *service.MemoryService
	ingest  *service.IngestService
	session *service.SessionService
}

type tenantSvcKey string

// ForgetTenantDB drops the services cached for a closed tenant database handle.
// Without it they would keep the handle in memory for good.
func (s *Server) ForgetTenantDB(tenantID string, db *sql.DB) {
	s.svcCache.Delete(tenantSvcKey(fmt.Sprintf("db-%p", db)))
	s.svcCache.Delete(tenantSvcKey(fmt.Sprintf("%s-%p", tenantID, db)))
}

// resolveServices returns the correct services for a request.
func (s *Server) resolveServices(auth *domain.AuthInfo) resolvedSvc {
	// Repositories only use the cluster ID in diagnostics.
	clusterLabel := logsafe.ClusterIDForTenant(auth.ClusterID, auth.TenantID)
	if auth.TenantID == "" {
		key := tenantSvcKey(fmt.Sprintf("db-%p", auth.TenantDB))
		if cached, ok := s.svcCache.Load(key); ok {
			return cached.(resolvedSvc)
		}
		schemaReady := s.ensureTenantRuntimeSchema(auth)
		memRepo := repository.NewMemoryRepo(s.dbBackend, auth.TenantDB, s.autoModel, s.ftsEnabled, clusterLabel)
		sessRepo := repository.NewSessionRepo(s.dbBackend, auth.TenantDB, s.autoModel, s.ftsEnabled, clusterLabel)
		ingestOption := service.WithAssistantFactExtraction(s.includeAssistantFacts)
		svc := resolvedSvc{
			memory:  service.NewMemoryService(memRepo, s.llmClient, s.embedder, s.autoModel, s.ingestMode, ingestOption),
			ingest:  service.NewIngestService(memRepo, s.llmClient, s.embedder, s.autoModel, s.ingestMode, ingestOption),
			session: service.NewSessionService(sessRepo, s.embedder, s.autoModel),
		}
		if !schemaReady {
			return svc
		}
		actual, _ := s.svcCache.LoadOrStore(key, svc)
		return actual.(resolvedSvc)
	}
	key := tenantSvcKey(fmt.Sprintf("%s-%p", auth.TenantID, auth.TenantDB))
	if cached, ok := s.svcCache.Load(key); ok {
		return cached.(resolvedSvc)
	}
	schemaReady := s.ensureTenantRuntimeSchema(auth)
	memRepo := repository.NewMemoryRepo(s.dbBackend, auth.TenantDB, s.autoModel, s.ftsEnabled, clusterLabel)
	sessRepo := repository.NewSessionRepo(s.dbBackend, auth.TenantDB, s.autoModel, s.ftsEnabled, clusterLabel)
	ingestOption := service.WithAssistantFactExtraction(s.includeAssistantFacts)
	svc := resolvedSvc{
		memory:  service.NewMemoryService(memRepo, s.llmClient, s.embedder, s.autoModel, s.ingestMode, ingestOption),
		ingest:  service.NewIngestService(memRepo, s.llmClient, s.embedder, s.autoModel, s.ingestMode, ingestOption),
		session: service.NewSessionService(sessRepo, s.embedder, s.autoModel),
	}
	if !schemaReady {
		return svc
	}
	actual, _ := s.svcCache.LoadOrStore(key, svc)
	return actual.(resolvedSvc)
}

func (s *Server) ensureTenantRuntimeSchema(auth *domain.AuthInfo) bool {
	if s.tenant == nil || auth == nil || auth.TenantDB == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.tenant.EnsureRuntimeSchema(ctx, auth.TenantDB); err != nil {
		logger := s.logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("runtime schema ensure failed",
			"cluster_id", logsafe.ClusterIDForTenant(auth.ClusterID, auth.TenantID),
			"tenant", logsafe.TenantID(auth.TenantID),
			"err", logsafe.Error(err, auth.TenantID, auth.ClusterID, auth.APIKeySubject))
		return false
	}
	return true
}

// Router builds the chi router with all routes and middleware.
func (s *Server) Router(
	tenantMW func(http.Handler) http.Handler,
	rateLimitMW func(http.Handler) http.Handler,
	apiKeyMW func(http.Handler) http.Handler,
	corsMW func(http.Handler) http.Handler,
) http.Handler {
	r := chi.NewRouter()

	// Global middleware.
	r.Use(reqid.Middleware)
	r.Use(requestLogger(s.logger))
	r.Use(metrics.Middleware)
	r.Use(s.recallRequestBudgetMiddleware)
	r.Use(chimw.Recoverer)
	r.Use(corsMW)
	r.Use(rateLimitMW)

	// Health check.
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.Get("/versionz", func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusOK, map[string]string{
			"go_version": runtime.Version(),
			"started_at": s.startedAt.Format(time.RFC3339Nano),
		})
	})

	r.Get("/metrics", promhttp.Handler().ServeHTTP)

	// Provision a new tenant — no auth, no body.
	var provision http.Handler = http.HandlerFunc(s.provisionMem9s)
	if s.provisionRateLimit != nil {
		provision = s.provisionRateLimit(provision)
	}
	r.Method(http.MethodPost, "/v1alpha1/mem9s", provision)

	r.Post("/internal/v1/spaces/revoke", s.revokeSpaceKey)
	r.With(readWebhookQueryBody, chimw.ThrottleBacklog(webhookQueryConcurrency, webhookQueryBacklog, webhookQueryQueueWait)).
		Post("/internal/v1/webhooks/query", s.queryWebhooks)

	// Key status validates X-API-Key against control-plane state only.
	r.Get("/v1alpha2/status", s.getKeyStatus)
	r.Get("/v1alpha2/mem9s/runtime-state", s.getRuntimeState)

	r.Post("/v1alpha2/space-chains", s.createSpaceChain)
	r.Get("/v1alpha2/space-chains/by-key", s.getSpaceChainByKey)
	r.Route("/v1alpha2/space-chains/{chainID}", func(r chi.Router) {
		r.Get("/", s.getSpaceChain)
		r.Patch("/", s.updateSpaceChain)
		r.Delete("/", s.deleteSpaceChain)
		r.Get("/nodes", s.listSpaceChainNodes)
		r.Put("/nodes", s.replaceSpaceChainNodes)
		r.Put("/nodes/{nodeID}/routing-policy", s.updateSpaceChainNodeRoutingPolicy)
		r.Get("/bindings", s.listSpaceChainBindings)
		r.Post("/bindings", s.createSpaceChainBinding)
		r.Patch("/bindings/{bindingID}", s.disableSpaceChainBinding)
		r.Get("/webhooks", s.listSpaceChainWebhooks)
		r.Post("/webhooks", s.createSpaceChainWebhook)
		r.Get("/webhooks/{webhookID}", s.getSpaceChainWebhook)
		r.Patch("/webhooks/{webhookID}", s.updateSpaceChainWebhook)
		r.Delete("/webhooks/{webhookID}", s.deleteSpaceChainWebhook)
		r.Post("/webhooks/{webhookID}/test", s.testSpaceChainWebhook)
		r.Post("/webhooks/{webhookID}/rotate-secret", s.rotateSpaceChainWebhookSecret)
		r.Get("/webhook-deliveries", s.listSpaceChainWebhookDeliveries)
	})

	// Tenant-scoped routes — tenantMW resolves {tenantID} to DB connection.
	r.Route("/v1alpha1/mem9s/{tenantID}", func(r chi.Router) {
		r.Use(tenantMW)

		// Memory CRUD.
		r.Post("/memories", s.createMemory)
		r.Get("/memories", s.listMemories)
		r.Get("/memories/{id}", s.getMemory)
		r.Put("/memories/{id}", s.updateMemory)
		r.Delete("/memories/{id}", s.deleteMemory)

		// Imports (async file ingest).
		r.Post("/imports", s.createTask)
		r.Get("/imports", s.listTasks)
		r.Get("/imports/{id}", s.getTask)

		// Session messages (raw captured turns).
		r.Get("/session-messages", s.handleListSessionMessages)
	})

	r.Route("/v1alpha2/mem9s", func(r chi.Router) {
		r.Use(apiKeyMW)

		r.Post("/memories", s.createMemory)
		r.Get("/memories", s.listMemories)
		r.Get("/memories/{id}", s.getMemory)
		r.Put("/memories/{id}", s.updateMemory)
		r.Delete("/memories/{id}", s.deleteMemory)
		r.Post("/memories/batch-delete", s.batchDeleteMemories)
		r.Get("/webhooks", s.listTenantWebhooks)
		r.Post("/webhooks", s.createTenantWebhook)
		r.Get("/webhooks/{webhookID}", s.getTenantWebhook)
		r.Patch("/webhooks/{webhookID}", s.updateTenantWebhook)
		r.Delete("/webhooks/{webhookID}", s.deleteTenantWebhook)
		r.Post("/webhooks/{webhookID}/test", s.testTenantWebhook)
		r.Post("/webhooks/{webhookID}/rotate-secret", s.rotateTenantWebhookSecret)
		r.Get("/webhook-deliveries", s.listTenantWebhookDeliveries)

		r.Post("/imports", s.createTask)
		r.Get("/imports", s.listTasks)
		r.Get("/imports/{id}", s.getTask)

		// Session messages (raw captured turns).
		r.Get("/session-messages", s.handleListSessionMessages)
		// Raw-session edit overlay (display-only; only affects Session Search
		// rendering, never the sessions/memories tables or recall).
		r.Put("/session-messages/{id}", s.editSessionMessage)
		r.Get("/session-messages/{id}/edit", s.getSessionMessageEdit)
		r.Delete("/session-messages/{id}/edit", s.deleteSessionMessageEdit)
		// Correctness review mark (correct|incorrect) on a raw session turn.
		r.Put("/session-messages/{id}/mark", s.markSessionMessage)
		r.Delete("/session-messages/{id}/mark", s.unmarkSessionMessage)
	})

	return r
}

// respond writes a JSON response.
func respond(w http.ResponseWriter, status int, data any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if data != nil {
		if err := json.NewEncoder(w).Encode(data); err != nil {
			slog.Warn("failed to encode response", "err", err)
			return err
		}
	}
	return nil
}

// respondError writes a JSON error response.
func respondError(w http.ResponseWriter, status int, msg string) error {
	return respond(w, status, map[string]string{"error": msg})
}

// handleError maps domain errors to HTTP status codes.
func (s *Server) handleError(ctx context.Context, w http.ResponseWriter, err error) error {
	var diagnosticError any = err
	if auth := middleware.AuthFromContext(ctx); auth != nil {
		diagnosticError = logsafe.Error(err, auth.TenantID, auth.ClusterID, auth.APIKeySubject)
	}
	var budgetErr *memoryListBudgetExceededError
	var sizeErr *http.MaxBytesError
	switch {
	case errors.As(err, &sizeErr):
		return respondError(w, http.StatusRequestEntityTooLarge, "request body too large")
	case isRecallServerDeadline(err):
		attrs := []any{
			"error_role", "final",
			"error_class", "server_deadline_exceeded",
			"error_source", "server_budget",
			"retryable", true,
			"http_status", http.StatusGatewayTimeout,
			"err", diagnosticError,
		}
		if auth := middleware.AuthFromContext(ctx); auth != nil && auth.ClusterID != "" {
			attrs = append(attrs, "cluster_id", logsafe.ClusterIDForTenant(auth.ClusterID, auth.TenantID))
		}
		s.logger.ErrorContext(ctx, "request deadline exceeded", attrs...)
		return respond(w, http.StatusGatewayTimeout, recallServerDeadlinePayload())
	case errors.As(err, &budgetErr):
		return respond(w, http.StatusUnprocessableEntity, map[string]string{
			"error": memoryListBudgetErrorMessage,
			"code":  memoryListBudgetErrorCode,
		})
	case errors.Is(err, domain.ErrNotFound):
		return respondError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrManagementKeyRequired):
		// A valid key of the wrong role: say what is needed, never echo the key.
		return respondError(w, http.StatusUnauthorized, domain.ErrManagementKeyRequired.Error())
	case errors.Is(err, domain.ErrWriteConflict):
		return respondError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, domain.ErrConflict):
		return respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrDuplicateKey):
		return respondError(w, http.StatusConflict, "duplicate key: "+err.Error())
	case errors.Is(err, domain.ErrValidation):
		return respondError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrNotSupported):
		return respondError(w, http.StatusNotImplemented, err.Error())
	case errors.Is(err, domain.ErrSchemaIncompatible):
		return respondError(w, http.StatusConflict, err.Error())
	default:
		classification := classifyInternalError(err)
		status := http.StatusInternalServerError
		responseMessage := "internal server error"
		logMessage := "internal error"
		logLevel := slog.LevelError
		clientCanceled := isClientCanceledRequest(ctx, err)
		if clientCanceled {
			classification.class, classification.source, classification.retryable = clientCanceledClassification()
			status = statusClientClosedRequest
			responseMessage = "client closed request"
			logMessage = "request canceled"
			logLevel = slog.LevelInfo
		}
		attrs := []slog.Attr{
			slog.String("error_role", "final"),
			slog.String("error_class", classification.class),
			slog.String("error_source", classification.source),
			slog.Bool("retryable", classification.retryable),
			slog.Any("err", diagnosticError),
		}
		if classification.dbErrorCode != 0 {
			attrs = append(attrs, slog.Uint64("db_error_code", uint64(classification.dbErrorCode)))
		}
		if classification.upstreamStatus != 0 {
			attrs = append(attrs, slog.Int("upstream_status", classification.upstreamStatus))
		}
		if clientCanceled {
			attrs = append(attrs, slog.Int("http_status", statusClientClosedRequest))
		}
		if auth := middleware.AuthFromContext(ctx); auth != nil && auth.ClusterID != "" {
			attrs = append(attrs, slog.String("cluster_id", logsafe.ClusterIDForTenant(auth.ClusterID, auth.TenantID)))
		}
		s.logger.LogAttrs(ctx, logLevel, logMessage, attrs...)
		return respondError(w, status, responseMessage)
	}
}

// decode reads and JSON-decodes the request body.
func decode(r *http.Request, dst any) error {
	return decodeBody(r, dst, false)
}

// decodeOptional is decode for requests whose body may be left out: an empty
// body is read as an empty JSON object. Invalid JSON and oversized bodies are
// still errors.
func decodeOptional(r *http.Request, dst any) error {
	return decodeBody(r, dst, true)
}

func decodeBody(r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return &domain.ValidationError{Message: "request body required"}
	}
	const maxJSONBodyBytes = 1 << 20
	if r.ContentLength > maxJSONBodyBytes {
		return &http.MaxBytesError{Limit: maxJSONBodyBytes}
	}
	r.Body = http.MaxBytesReader(nil, r.Body, maxJSONBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var sizeErr *http.MaxBytesError
		if errors.As(err, &sizeErr) {
			return err
		}
		return &domain.ValidationError{Message: "invalid JSON: " + err.Error()}
	}
	if allowEmpty && len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return &domain.ValidationError{Message: "invalid JSON: " + err.Error()}
	}
	return nil
}

// authInfo extracts AuthInfo from context.
func authInfo(r *http.Request) *domain.AuthInfo {
	return middleware.AuthFromContext(r.Context())
}

// requestLogger returns a middleware that logs each request.
// It uses the chi route pattern (e.g. /v1alpha1/mem9s/{tenantID}/memories)
// instead of the raw URL path to avoid logging sensitive tenant IDs.
func requestLogger(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := chimw.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)
			// Use route pattern to avoid exposing sensitive path params (e.g. tenantID).
			routeCtx := chi.RouteContext(r.Context())
			path := "unmatched"
			if routeCtx != nil {
				if pattern := routeCtx.RoutePattern(); pattern != "" {
					path = pattern
				}
			}
			status := ww.Status()
			if status == 0 && errors.Is(r.Context().Err(), context.Canceled) && errors.Is(context.Cause(r.Context()), context.Canceled) {
				status = statusClientClosedRequest
			}
			level := slog.LevelInfo
			if status >= 500 {
				level = slog.LevelError
			}
			attrs := []slog.Attr{
				slog.String("method", r.Method),
				slog.String("path", path),
				slog.Int("status", status),
				slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			}
			attrs = append(attrs, middleware.ClientIPLogAttrs(r)...)
			logger.LogAttrs(r.Context(), level, "handle request done", attrs...)
		})
	}
}
