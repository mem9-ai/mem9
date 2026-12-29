package runtimeusage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/metering"
	"github.com/qiffang/mnemos/server/internal/metrics"
)

const (
	DefaultReservationRetryBaseDelay = 500 * time.Millisecond
	DefaultReservationRetryMaxDelay  = time.Second
	MinReservationRetryBaseDelay     = 300 * time.Millisecond
	MaxReservationRetryBaseDelay     = time.Second
	MinReservationRetryMaxDelay      = 600 * time.Millisecond
	MaxReservationRetryMaxDelay      = 2 * time.Second
	reservationMaxAttempts           = 3
)

type manager struct {
	cfg          Config
	client       QuotaClient
	metering     metering.Writer
	outbox       OutboxStore
	logger       *slog.Logger
	now          func() time.Time
	wait         func(context.Context, time.Duration) error
	randomInt64N func(int64) int64

	noticeState *noticeStateCache
}

func NewManager(cfg Config, client QuotaClient, writer metering.Writer, logger *slog.Logger) Manager {
	if logger == nil {
		logger = slog.Default()
	}
	if !cfg.Enabled {
		return noopManager{}
	}
	if cfg.ReservationRetryBaseDelay == 0 {
		cfg.ReservationRetryBaseDelay = DefaultReservationRetryBaseDelay
	}
	if cfg.ReservationRetryMaxDelay == 0 {
		cfg.ReservationRetryMaxDelay = DefaultReservationRetryMaxDelay
	}
	manager := &manager{
		cfg:          cfg,
		client:       client,
		metering:     writer,
		outbox:       cfg.Outbox,
		logger:       logger,
		now:          time.Now,
		wait:         waitForContext,
		randomInt64N: rand.Int64N,
	}
	manager.noticeState = newNoticeStateCache(cfg, manager.runtimeStateProvider)
	return manager
}

type noopManager struct{}

func (noopManager) Enabled() bool { return false }
func (noopManager) ProviderID() string {
	return ""
}
func (noopManager) RuntimeState(_ context.Context, subject Subject) (RuntimeState, error) {
	return RuntimeUsageDisabledState(subject.APIKeyStatus), nil
}
func (noopManager) RuntimeStateForNotice(_ context.Context, subject Subject) (RuntimeState, error) {
	return RuntimeUsageDisabledState(subject.APIKeyStatus), nil
}
func (noopManager) BeforeRecall(context.Context, Subject) (*OperationLease, error) {
	return nil, nil
}
func (noopManager) AfterRecallSuccess(context.Context, *OperationLease, RecallResult) error {
	return nil
}
func (noopManager) AfterRecallFailure(context.Context, *OperationLease, error) {}
func (noopManager) BeforeMemoryCreate(context.Context, Subject, int64) (*OperationLease, error) {
	return nil, nil
}
func (noopManager) AfterMemoryCreateSuccess(context.Context, *OperationLease, MemoryCreateResult) error {
	return nil
}
func (noopManager) AfterMemoryCreateFailure(context.Context, *OperationLease, error) {}
func (noopManager) BeforeMemoryUpdate(context.Context, Subject) (*OperationLease, error) {
	return nil, nil
}
func (noopManager) AfterMemoryUpdateSuccess(context.Context, *OperationLease, MemoryUpdateResult) error {
	return nil
}
func (noopManager) AfterMemoryUpdateFailure(context.Context, *OperationLease, error) {}
func (noopManager) BeforeMemoryDelete(context.Context, Subject) (*OperationLease, error) {
	return nil, nil
}
func (noopManager) AfterMemoryDeleteSuccess(context.Context, *OperationLease, MemoryDeleteResult) error {
	return nil
}
func (noopManager) AfterMemoryDeleteFailure(context.Context, *OperationLease, error) {}

func (m *manager) Enabled() bool { return true }

func (m *manager) ProviderID() string {
	return strings.TrimSpace(m.cfg.ProviderID)
}

func (m *manager) RuntimeState(ctx context.Context, subject Subject) (RuntimeState, error) {
	state, err := m.runtimeStateProvider(ctx, subject)
	if err != nil {
		m.logger.WarnContext(ctx, "runtime usage state provider unavailable",
			"tenant_id", logsafe.TenantID(subject.TenantID),
			"cluster_id", logsafe.ClusterIDForTenant(subject.ClusterID, subject.TenantID),
			"err", logsafe.Error(err, subject.TenantID, subject.ClusterID, subject.APIKeySubject),
		)
		return RuntimeStateProviderUnavailable(subject.APIKeyStatus), nil
	}
	applySubjectStatus(&state, subject.APIKeyStatus)
	return state, nil
}

func (m *manager) RuntimeStateForNotice(ctx context.Context, subject Subject) (RuntimeState, error) {
	if m.noticeState == nil {
		state, err := m.runtimeStateProvider(ctx, subject)
		if err != nil {
			return RuntimeState{}, err
		}
		return cloneRuntimeStateForSubject(state, subject), nil
	}
	return m.noticeState.runtimeState(ctx, subject)
}

func (m *manager) runtimeStateProvider(ctx context.Context, subject Subject) (RuntimeState, error) {
	state, err := m.client.RuntimeState(ctx, subject)
	if err != nil {
		return RuntimeState{}, err
	}
	if err := state.NormalizeProviderData(); err != nil {
		return RuntimeState{}, &UnavailableError{Err: err}
	}
	state.SetProviderDefaults()
	providerID := m.ProviderID()
	state.ProviderID = providerID
	return state, nil
}

func (m *manager) BeforeRecall(ctx context.Context, subject Subject) (*OperationLease, error) {
	return m.reserve(ctx, subject, MeterMemoryRecallRequests, 1)
}

func (m *manager) AfterRecallSuccess(ctx context.Context, lease *OperationLease, result RecallResult) error {
	if lease == nil || !lease.Reserved {
		return nil
	}
	event := m.consoleMeteringEvent(lease, EventTypeMemoryRecall, result.AgentName, result.MemoryIDs, lease.Units, nil)
	if err := m.storeCommitPending(ctx, lease, event); err != nil {
		return m.commitReservationWithoutOutbox(ctx, lease, event, err)
	}
	if err := m.client.FinalizeReservation(ctx, lease.Subject, lease.OperationID, ReservationStatusCommitted, reservationCommitReason); err != nil {
		m.markRetryable(ctx, lease.OperationID, err)
		if m.outbox != nil {
			return nil
		}
		return err
	}
	m.recordConsoleMetering(lease, event)
	return nil
}

func (m *manager) AfterRecallFailure(ctx context.Context, lease *OperationLease, cause error) {
	m.release(ctx, lease, reservationReleaseReason(cause), releaseDetail("recallFailed", cause))
}

func (m *manager) BeforeMemoryCreate(ctx context.Context, subject Subject, _ int64) (*OperationLease, error) {
	return m.reserve(ctx, subject, MeterMemoryWriteRequests, 1)
}

func (m *manager) AfterMemoryCreateSuccess(ctx context.Context, lease *OperationLease, result MemoryCreateResult) error {
	if lease == nil || !lease.Reserved {
		return nil
	}
	event := m.consoleMeteringEvent(lease, EventTypeMemoryCreated, result.AgentName, result.MemoryIDs, lease.Units, objectsAffectedMetadata(result.ObjectsAffected))
	if err := m.storeCommitPending(ctx, lease, event); err != nil {
		return m.commitReservationWithoutOutbox(ctx, lease, event, err)
	}
	if err := m.client.FinalizeReservation(ctx, lease.Subject, lease.OperationID, ReservationStatusCommitted, reservationCommitReason); err != nil {
		m.markRetryable(ctx, lease.OperationID, err)
		if m.outbox != nil {
			return nil
		}
		return err
	}
	m.recordConsoleMetering(lease, event)
	return nil
}

func (m *manager) AfterMemoryCreateFailure(ctx context.Context, lease *OperationLease, cause error) {
	m.release(ctx, lease, reservationReleaseReason(cause), releaseDetail("memoryCreateFailed", cause))
}

func (m *manager) BeforeMemoryUpdate(ctx context.Context, subject Subject) (*OperationLease, error) {
	return m.reserve(ctx, subject, MeterMemoryWriteRequests, 1)
}

func (m *manager) AfterMemoryUpdateSuccess(ctx context.Context, lease *OperationLease, result MemoryUpdateResult) error {
	if lease == nil || !lease.Reserved {
		return nil
	}
	event := m.consoleMeteringEvent(lease, EventTypeMemoryUpdated, result.AgentName, result.MemoryIDs, lease.Units, objectsAffectedMetadata(result.ObjectsAffected))
	if err := m.storeCommitPending(ctx, lease, event); err != nil {
		return m.commitReservationWithoutOutbox(ctx, lease, event, err)
	}
	if err := m.client.FinalizeReservation(ctx, lease.Subject, lease.OperationID, ReservationStatusCommitted, reservationCommitReason); err != nil {
		m.markRetryable(ctx, lease.OperationID, err)
		if m.outbox != nil {
			return nil
		}
		return err
	}
	m.recordConsoleMetering(lease, event)
	return nil
}

func (m *manager) AfterMemoryUpdateFailure(ctx context.Context, lease *OperationLease, cause error) {
	m.release(ctx, lease, reservationReleaseReason(cause), releaseDetail("memoryUpdateFailed", cause))
}

func (m *manager) BeforeMemoryDelete(ctx context.Context, subject Subject) (*OperationLease, error) {
	return m.reserve(ctx, subject, MeterMemoryWriteRequests, 1)
}

func (m *manager) AfterMemoryDeleteSuccess(ctx context.Context, lease *OperationLease, result MemoryDeleteResult) error {
	if lease == nil || !lease.Reserved {
		return nil
	}
	event := m.consoleMeteringEvent(lease, EventTypeMemoryDeleted, result.AgentName, result.MemoryIDs, lease.Units, objectsAffectedMetadata(result.ObjectsAffected))
	if err := m.storeCommitPending(ctx, lease, event); err != nil {
		return m.commitReservationWithoutOutbox(ctx, lease, event, err)
	}
	if err := m.client.FinalizeReservation(ctx, lease.Subject, lease.OperationID, ReservationStatusCommitted, reservationCommitReason); err != nil {
		m.markRetryable(ctx, lease.OperationID, err)
		if m.outbox != nil {
			return nil
		}
		return err
	}
	m.recordConsoleMetering(lease, event)
	return nil
}

func (m *manager) AfterMemoryDeleteFailure(ctx context.Context, lease *OperationLease, cause error) {
	m.release(ctx, lease, reservationReleaseReason(cause), releaseDetail("memoryDeleteFailed", cause))
}

func (m *manager) reserve(ctx context.Context, subject Subject, meter string, units int64) (*OperationLease, error) {
	units = 1
	operationID, err := newOperationID()
	if err != nil {
		return nil, err
	}
	lease := &OperationLease{
		OperationID: operationID,
		Subject:     subject,
		Meter:       meter,
		Units:       units,
		Reserved:    true,
	}
	op := Operation{Meter: meter, Units: units}
	for attempt := 0; attempt < reservationMaxAttempts; attempt++ {
		_, err = m.client.Reserve(ctx, subject, operationID, op)
		if err == nil {
			return lease, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, &UnavailableError{Err: ctxErr}
		}
		var denied *QuotaDeniedError
		if errors.As(err, &denied) {
			return nil, err
		}
		var reservationErr *reservationError
		if errors.As(err, &reservationErr) {
			if reservationErr.code == reservationErrorCodeOperationConflict {
				err = withFinalReservationDecision(err, attempt+1, reservationRetryDecisionTerminal, reservationExhaustionContractNotRetryable)
				return nil, err
			}
			if reservationErr.ReservationRetryable() && attempt+1 < reservationMaxAttempts {
				delay := m.reservationRetryDelay(attempt, reservationErr)
				if waitErr := m.wait(ctx, delay); waitErr != nil {
					return nil, &UnavailableError{Err: waitErr}
				}
				continue
			}
			if reservationErr.ReservationRetryable() {
				err = withFinalReservationDecision(err, attempt+1, reservationRetryDecisionExhausted, reservationExhaustionMaxAttempts)
			} else {
				err = withFinalReservationDecision(err, attempt+1, reservationRetryDecisionTerminal, reservationExhaustionContractNotRetryable)
			}
			break
		}
		var conflict *ConflictError
		if errors.As(err, &conflict) {
			err = withFinalReservationDecision(err, attempt+1, reservationRetryDecisionTerminal, reservationExhaustionUnrecognizedContract)
			return nil, err
		}
		err = withFinalReservationDecision(err, attempt+1, reservationRetryDecisionTerminal, reservationExhaustionUnrecognizedContract)
		break
	}
	if m.cfg.FailOpen {
		m.logger.WarnContext(ctx, "runtime usage reserve failed open",
			"operation_id", operationID,
			"tenant_id", logsafe.TenantID(subject.TenantID),
			"cluster_id", logsafe.ClusterIDForTenant(subject.ClusterID, subject.TenantID),
			"meter", meter,
			"err", logsafe.Error(err, subject.TenantID, subject.ClusterID, subject.APIKeySubject),
		)
		lease.Reserved = false
		return lease, nil
	}
	return nil, err
}

func (m *manager) reservationRetryDelay(retry int, reservationErr *reservationError) time.Duration {
	base := m.cfg.ReservationRetryBaseDelay
	maximum := m.cfg.ReservationRetryMaxDelay
	midpoint := base + (maximum-base)/2
	minimum := base
	upper := midpoint
	if retry > 0 {
		minimum = midpoint
		upper = maximum
	}

	floor := minimum
	if (reservationErr.upstreamStatus == http.StatusTooManyRequests ||
		reservationErr.upstreamStatus == http.StatusServiceUnavailable) &&
		reservationErr.retryAfter > floor {
		floor = reservationErr.retryAfter
	}

	var offset time.Duration
	if span := upper - minimum; span > 0 {
		if span < math.MaxInt64 {
			offset = time.Duration(m.randomInt64N(int64(span) + 1))
		} else {
			offset = time.Duration(m.randomInt64N(math.MaxInt64))
		}
	}
	if offset > math.MaxInt64-floor {
		return math.MaxInt64
	}
	return floor + offset
}

func waitForContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *manager) release(ctx context.Context, lease *OperationLease, reason string, detail string) {
	if lease == nil || !lease.Reserved {
		return
	}
	if m.outbox != nil {
		if err := m.outbox.StoreReleasePending(ctx, lease, reason); err != nil {
			m.logger.WarnContext(ctx, "runtime usage release pending outbox failed",
				"operation_id", lease.OperationID,
				"tenant_id", logsafe.TenantID(lease.Subject.TenantID),
				"cluster_id", logsafe.ClusterIDForTenant(lease.Subject.ClusterID, lease.Subject.TenantID),
				"err", logsafe.Error(err, lease.Subject.TenantID, lease.Subject.ClusterID, lease.Subject.APIKeySubject),
			)
		}
		if detail != "" && detail != reason {
			m.markRetryable(ctx, lease.OperationID, errors.New(detail))
		}
	}
	if err := m.client.FinalizeReservation(ctx, lease.Subject, lease.OperationID, ReservationStatusReleased, reason); err != nil {
		m.markRetryable(ctx, lease.OperationID, err)
		m.logger.WarnContext(ctx, "runtime usage release failed",
			"operation_id", lease.OperationID,
			"tenant_id", logsafe.TenantID(lease.Subject.TenantID),
			"cluster_id", logsafe.ClusterIDForTenant(lease.Subject.ClusterID, lease.Subject.TenantID),
			"err", logsafe.Error(err, lease.Subject.TenantID, lease.Subject.ClusterID, lease.Subject.APIKeySubject),
		)
		return
	}
	if m.outbox != nil {
		if err := m.outbox.MarkOperationDone(ctx, lease.OperationID, "reservationReleased"); err != nil {
			m.logger.WarnContext(ctx, "runtime usage release done outbox failed",
				"operation_id", lease.OperationID,
				"tenant_id", logsafe.TenantID(lease.Subject.TenantID),
				"cluster_id", logsafe.ClusterIDForTenant(lease.Subject.ClusterID, lease.Subject.TenantID),
				"err", logsafe.Error(err, lease.Subject.TenantID, lease.Subject.ClusterID, lease.Subject.APIKeySubject),
			)
		}
	}
}

func (m *manager) consoleMeteringEvent(lease *OperationLease, eventType, agentName string, memoryIDs []string, units int64, metadata map[string]any) MeteringEvent {
	occurredAt := m.now().UTC().Truncate(time.Second)
	return MeteringEvent{
		EventType:  eventType,
		Meter:      lease.Meter,
		Units:      units,
		OccurredAt: occurredAt,
		AgentName:  agentName,
		MemoryIDs:  append([]string(nil), memoryIDs...),
		Metadata:   cloneMetadata(metadata),
	}
}

func (m *manager) recordConsoleMetering(lease *OperationLease, event MeteringEvent) {
	if m.metering == nil || lease == nil || event.Units == 0 {
		return
	}
	m.metering.Record(metering.Event{
		Category:      "runtime-usage",
		TenantID:      lease.Subject.TenantID,
		ClusterID:     lease.Subject.ClusterID,
		AgentID:       event.AgentName,
		OperationID:   lease.OperationID,
		APIKeySubject: lease.Subject.APIKeySubject,
		CredentialID:  lease.Subject.CredentialID,
		EventType:     event.EventType,
		Meter:         event.Meter,
		Units:         event.Units,
		OccurredAt:    event.OccurredAt,
		MemoryIDs:     append([]string(nil), event.MemoryIDs...),
		Metadata:      cloneMetadata(event.Metadata),
	})
}

func (m *manager) commitReservationWithoutOutbox(ctx context.Context, lease *OperationLease, event MeteringEvent, outboxErr error) error {
	if err := m.client.FinalizeReservation(ctx, lease.Subject, lease.OperationID, ReservationStatusCommitted, reservationCommitReason); err != nil {
		metrics.RuntimeUsageManualReconciliationTotal.WithLabelValues("commit_after_outbox_failed").Inc()
		m.logger.ErrorContext(ctx, "manual_reconciliation_required: runtime usage commit failed after outbox failure",
			"operation_id", lease.OperationID,
			"tenant_id", logsafe.TenantID(lease.Subject.TenantID),
			"cluster_id", logsafe.ClusterIDForTenant(lease.Subject.ClusterID, lease.Subject.TenantID),
			"outbox_err", logsafe.Error(outboxErr, lease.Subject.TenantID, lease.Subject.ClusterID, lease.Subject.APIKeySubject),
			"err", logsafe.Error(err, lease.Subject.TenantID, lease.Subject.ClusterID, lease.Subject.APIKeySubject),
		)
		return fmt.Errorf("runtime usage commit not durable: outbox: %v; finalize: %w", outboxErr, err)
	}
	m.markDoneBestEffort(ctx, lease, "quotaFinalizedWithoutOutbox")
	m.recordConsoleMetering(lease, event)
	return nil
}

func (m *manager) markDoneBestEffort(ctx context.Context, lease *OperationLease, reason string) {
	if m.outbox == nil || lease == nil {
		return
	}
	if err := m.outbox.MarkOperationDone(ctx, lease.OperationID, reason); err != nil {
		m.logger.WarnContext(ctx, "runtime usage outbox done update failed after direct finalization",
			"operation_id", lease.OperationID,
			"tenant_id", logsafe.TenantID(lease.Subject.TenantID),
			"cluster_id", logsafe.ClusterIDForTenant(lease.Subject.ClusterID, lease.Subject.TenantID),
			"err", logsafe.Error(err, lease.Subject.TenantID, lease.Subject.ClusterID, lease.Subject.APIKeySubject),
		)
	}
}

func (m *manager) storeCommitPending(ctx context.Context, lease *OperationLease, event MeteringEvent) error {
	if m.outbox == nil {
		return nil
	}
	if err := m.outbox.StoreCommitPending(ctx, lease, event); err != nil {
		metrics.RuntimeUsageManualReconciliationTotal.WithLabelValues("commit_pending_outbox_failed").Inc()
		m.logger.ErrorContext(ctx, "manual_reconciliation_required: runtime usage commit pending outbox failed",
			"operation_id", lease.OperationID,
			"tenant_id", logsafe.TenantID(lease.Subject.TenantID),
			"cluster_id", logsafe.ClusterIDForTenant(lease.Subject.ClusterID, lease.Subject.TenantID),
			"err", logsafe.Error(err, lease.Subject.TenantID, lease.Subject.ClusterID, lease.Subject.APIKeySubject),
		)
		return err
	}
	return nil
}

func (m *manager) markRetryable(ctx context.Context, operationID string, err error) {
	if m.outbox == nil || operationID == "" || err == nil {
		return
	}
	if markErr := m.outbox.MarkOperationRetryableFailure(ctx, operationID, err.Error()); markErr != nil {
		m.logger.WarnContext(ctx, "runtime usage retryable outbox update failed",
			"operation_id", operationID,
			"err", markErr,
		)
	}
}

func reservationReleaseReason(cause error) string {
	switch {
	case errors.Is(cause, context.Canceled):
		return reservationReleaseClientCancelled
	case errors.Is(cause, context.DeadlineExceeded):
		return reservationReleaseTimeout
	case cause == nil:
		return reservationReleaseOperationAbandoned
	default:
		return reservationReleaseOperationFailed
	}
}

func releaseDetail(prefix string, cause error) string {
	if cause == nil {
		return prefix
	}
	return fmt.Sprintf("%s: %v", prefix, cause)
}

func objectsAffectedMetadata(objectsAffected int64) map[string]any {
	if objectsAffected <= 0 {
		return nil
	}
	return map[string]any{"objectsAffected": objectsAffected}
}

func cloneMetadata(metadata map[string]any) map[string]any {
	if len(metadata) == 0 {
		return nil
	}
	out := make(map[string]any, len(metadata))
	for k, v := range metadata {
		out[k] = v
	}
	return out
}

func newOperationID() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}
