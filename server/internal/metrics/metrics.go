package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const unmatchedRouteLabel = "unmatched"

var (
	// HTTPRequestsTotal counts requests by method, route pattern, and status code.
	HTTPRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "http_requests_total",
			Help:      "Total number of HTTP requests.",
		},
		[]string{"method", "route", "status"},
	)

	// HTTPRequestDuration observes request latency by method and route pattern.
	HTTPRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "mnemo",
			Name:      "http_request_duration_seconds",
			Help:      "HTTP request duration in seconds.",
			Buckets:   prometheus.DefBuckets,
		},
		[]string{"method", "route"},
	)

	// LocalRateLimitDenialsTotal counts denials from the in-process IP and API-key limiters.
	// PromQL: sum by (scope) (rate(mnemo_local_rate_limit_denials_total[5m]))
	LocalRateLimitDenialsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "local_rate_limit_denials_total",
			Help:      "Total local rate-limit denials, split by bounded scope.",
		},
		[]string{"scope"},
	)

	// TenantPoolHandles is the number of tenant database handles, updated every
	// minute. state labels: active counts toward the limit; retired handles are no
	// longer handed out and only wait for running work before they close.
	TenantPoolHandles = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "mnemo",
			Name:      "tenant_pool_handles",
			Help:      "Tenant database handles held by the process, by state.",
		},
		[]string{"state"},
	)

	// TenantPoolLimit is the configured limit of active handles.
	TenantPoolLimit = promauto.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "mnemo",
			Name:      "tenant_pool_limit",
			Help:      "Configured limit of active tenant database handles.",
		},
	)

	// TenantPoolEvictionsTotal counts handles the pool stopped handing out.
	// reason labels: idle, full. A steady rate of full means more tenants are
	// active at once than the limit allows.
	TenantPoolEvictionsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "tenant_pool_evictions_total",
			Help:      "Tenant database handles retired by the pool, by reason.",
		},
		[]string{"reason"},
	)

	// TenantPoolRejectionsTotal counts lookups refused because the pool was full.
	TenantPoolRejectionsTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "tenant_pool_rejections_total",
			Help:      "Tenant database lookups refused because the pool was full.",
		},
	)

	// ProvisionStepDuration observes the duration of each step in the provision flow.
	// step labels: tidb_zero_create_instance, create_tenant_record,
	//              init_schema_create_table, init_schema_vector_index,
	//              init_schema_fts_index, update_status, update_schema_version, total
	ProvisionStepDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "mnemo",
			Name:      "provision_step_duration_seconds",
			Help:      "Duration of each step in the provision flow.",
			Buckets:   []float64{0.05, 0.1, 0.5, 1, 2, 5, 10, 20, 30},
		},
		[]string{"step"},
	)

	// ProvisionTotal counts provision attempts by result (success or error).
	ProvisionTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "provision_total",
			Help:      "Total number of provision attempts.",
		},
		[]string{"result"}, // "success" | "error"
	)

	// LLMRequestDuration observes LLM API call latency by model and status.
	LLMRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "mnemo",
			Name:      "llm_request_duration_seconds",
			Help:      "LLM API request duration in seconds.",
			Buckets:   []float64{0.5, 1, 2, 5, 10, 20, 30, 45, 60, 90, 120},
		},
		[]string{"model", "status"}, // status: "success" | "error"
	)

	// NearDupCosineScore observes the cosine similarity of the nearest existing
	// memory to each extracted fact. Shadow mode only — facts always pass through
	// to reconcile unchanged. Used to calibrate the near-dup suppression threshold.
	NearDupCosineScore = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Namespace: "mnemo",
			Name:      "near_dup_cosine_score",
			Help:      "Cosine similarity of nearest memory to each extracted fact (shadow mode).",
			Buckets:   []float64{0.5, 0.6, 0.7, 0.75, 0.8, 0.85, 0.9, 0.92, 0.95, 0.97, 0.99},
		},
	)

	// LLMTokensTotal counts LLM token consumption by model and type (prompt/completion).
	// LLMTokensTotal counts LLM token consumption by model and type.
	// type: "input" | "output" | "total" | "cache_read" | "cache_creation"
	LLMTokensTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "llm_tokens_total",
			Help:      "Total number of LLM tokens consumed.",
		},
		[]string{"model", "type"},
	)
	// LLMTokensByStepTotal counts LLM token consumption split by step.
	// step: "extraction" | "extraction_and_classification" | "reconciliation"
	// type: "input" | "output"
	LLMTokensByStepTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "llm_tokens_by_step_total",
			Help:      "Total number of LLM tokens consumed, split by step.",
		},
		[]string{"step", "model", "type"},
	)
	// LLMRequestsByStepTotal counts LLM requests split by step.
	// status: "success" | "error"
	LLMRequestsByStepTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "llm_requests_by_step_total",
			Help:      "Total number of LLM requests, split by step.",
		},
		[]string{"step", "model", "status"},
	)
	// LLMRetryTotal counts retry attempts for LLM-backed steps.
	LLMRetryTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "llm_retry_total",
			Help:      "Total number of LLM retry attempts, split by step and reason.",
		},
		[]string{"step", "reason"},
	)
	// IngestFactsFilteredTotal counts extracted facts dropped before reconciliation
	// because they are not suitable for long-term insight memory.
	IngestFactsFilteredTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "ingest_facts_filtered_total",
			Help:      "Extracted facts filtered before reconciliation, split by reason and source.",
		},
		[]string{"reason", "source"},
	)
	// EmbeddingRequestsTotal counts model-backed embedding requests for recall query embedding.
	EmbeddingRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "embedding_requests_total",
			Help:      "Total number of embedding requests, split by step.",
		},
		[]string{"step", "model", "status"},
	)

	// MemoryRecallDuration observes end-to-end memory recall latency.
	// mode labels: default, single_pool, scan_all, chain, other
	// status labels: ok, error, timeout, canceled
	MemoryRecallDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "mnemo",
			Name:      "memory_recall_duration_seconds",
			Help:      "End-to-end memory recall request duration in seconds.",
			Buckets:   []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120},
		},
		[]string{"mode", "status"},
	)

	// MemoryRecallTimeoutsTotal counts memory recall requests that ended in a timeout.
	MemoryRecallTimeoutsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "memory_recall_timeouts_total",
			Help:      "Total number of memory recall requests that ended in a timeout.",
		},
		[]string{"mode"},
	)

	// MemoryListRequestsTotal counts all GET /memories operations.
	// mode and status values are bounded in handler.memoryListMode and memoryListStatus.
	// status labels: ok, error, timeout, canceled, budget_exceeded
	// PromQL: sum by (mode, status) (rate(mnemo_memory_list_requests_total[5m]))
	MemoryListRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "memory_list_requests_total",
			Help:      "Total memory list requests, split by bounded mode and outcome.",
		},
		[]string{"mode", "status"},
	)

	// MemoryListDuration observes all GET /memories operations end to end.
	// PromQL: histogram_quantile(0.95, sum by (le, mode) (rate(mnemo_memory_list_duration_seconds_bucket[5m])))
	MemoryListDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "mnemo",
			Name:      "memory_list_duration_seconds",
			Help:      "End-to-end memory list request duration in seconds.",
			Buckets:   []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120},
		},
		[]string{"mode", "status"},
	)

	// ActiveMemoryTotal is the current server-level total number of active memories.
	ActiveMemoryTotal = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "mnemo",
		Name:      "active_memory_total",
		Help:      "Total active memories across active tenants, refreshed after memory write, delete, or import.",
	})

	// ActiveMemory7dTotal is the current server-level total number of active memories
	// created in the last 7 days.
	ActiveMemory7dTotal = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "mnemo",
		Name:      "active_memory_7d_total",
		Help:      "Active memories created in the last 7 days across active tenants, refreshed after memory write, delete, or import.",
	})

	// ActiveTenants7dTotal is the current total number of active tenants with
	// recorded memory activity in the last 7 days. Value reflects the state at
	// the last write event; it is not updated between events.
	ActiveTenants7dTotal = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "mnemo",
		Name:      "active_tenants_7d_total",
		Help:      "Active tenants with recorded memory activity in the last 7 days.",
	})

	// MemoryChangesTotal counts the number of memory-level changes (ADD, UPDATE, and
	// post-reconcile tag/metadata patches) per cluster. One UPDATE counts as one change
	// even though it produces two DB rows (archive + create). DELETE actions are not
	// counted here; use active_memory_total to observe deletions.
	MemoryChangesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "mnemo",
		Name:      "memory_changes_total",
		Help:      "Memory-level ADD and UPDATE changes per cluster, as reported by the reconcile pipeline.",
	}, []string{"cluster_id"})

	// MemoryWriteDuration observes the latency of memory write operations by op type.
	// op labels: create, bulk_create, archive_and_create, update
	MemoryWriteDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "mnemo",
			Name:      "memory_write_duration_seconds",
			Help:      "Latency of create, bulk_create, archive_and_create, and update memory write operations.",
			Buckets:   []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
		},
		[]string{"op", "status"},
	)

	// RuntimeUsageManualReconciliationTotal counts runtime usage operations that
	// require operator reconciliation because local state cannot safely infer the
	// final quota or metering outcome.
	RuntimeUsageManualReconciliationTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "runtime_usage_manual_reconciliation_total",
			Help:      "Runtime usage operations requiring manual reconciliation.",
		},
		[]string{"reason"},
	)

	// RuntimeUsageReservationUnknownTotal counts reservations or adjustment
	// intents whose mem9 operation outcome was not durably persisted before the
	// local watchdog deadline.
	RuntimeUsageReservationUnknownTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "runtime_usage_reservation_unknown_total",
			Help:      "Runtime usage reservations or adjustment intents with unknown operation outcome after local deadline.",
		},
		[]string{"phase"},
	)

	// RuntimeUsageMeteringDeliveryFailedTotal counts runtime usage service
	// metering events that reached a terminal failed state.
	RuntimeUsageMeteringDeliveryFailedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "runtime_usage_metering_delivery_failed_total",
			Help:      "Runtime usage service metering events that reached terminal failed state.",
		},
		[]string{"reason"},
	)

	// SecretLegacyReadsTotal counts reads of pre-envelope control-plane secrets.
	SecretLegacyReadsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "secret_legacy_reads_total",
			Help:      "Total reads of legacy control-plane secret formats.",
		},
		[]string{"field"},
	)

	// SecretDecryptErrorsTotal counts control-plane secret decryption failures.
	SecretDecryptErrorsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "mnemo",
			Name:      "secret_decrypt_errors_total",
			Help:      "Total control-plane secret decryption failures.",
		},
		[]string{"field"},
	)
)

// Middleware records HTTP request count and duration for each request.
// It uses the chi route pattern (e.g. /v1alpha1/mem9s/{tenantID}/memories)
// rather than the raw URL to avoid high cardinality from tenant IDs.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := chimw.NewWrapResponseWriter(w, r.ProtoMajor)

		next.ServeHTTP(ww, r)

		status := strconv.Itoa(ww.Status())
		duration := time.Since(start).Seconds()
		route := routeLabel(r)

		HTTPRequestsTotal.WithLabelValues(r.Method, route, status).Inc()
		HTTPRequestDuration.WithLabelValues(r.Method, route).Observe(duration)
	})
}

func routeLabel(r *http.Request) string {
	routeCtx := chi.RouteContext(r.Context())
	if routeCtx == nil {
		return unmatchedRouteLabel
	}
	route := routeCtx.RoutePattern()
	if route == "" {
		return unmatchedRouteLabel
	}
	return route
}
