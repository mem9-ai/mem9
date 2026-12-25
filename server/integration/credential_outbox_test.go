//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/qiffang/mnemos/server/internal/credentials"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/metering"
	"github.com/qiffang/mnemos/server/internal/runtimeusage"
	"github.com/qiffang/mnemos/server/internal/secretmigrate"
	"github.com/qiffang/mnemos/server/internal/secrets"
)

// Write on an upgraded replica and retry on a replica still configured for
// legacy writes. Both quota and metering must see the original client key.
func testReferenceOutbox(t *testing.T, ctx context.Context, db *sql.DB, writer, reader *credentials.Store, space, legacy, chain runtimeusage.Subject) {
	t.Helper()
	outbox := runtimeusage.NewSQLStore(db, "tidb").WithCredentials(writer)
	must(t, outbox.EnsureSchema(ctx))
	testMeteringRetry(t, ctx, db, outbox, space)
	legacy.ClusterID = legacy.TenantID // Historical Zero cluster IDs can be keys.
	ids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	subjects := []runtimeusage.Subject{space, legacy, chain}
	want := map[string]string{}
	for i, subject := range subjects {
		lease := &runtimeusage.OperationLease{OperationID: ids[i], Subject: subject, Meter: runtimeusage.MeterMemoryRecallRequests, Units: 1}
		want["PATCH "+ids[i]] = subject.APIKeySubject
		if i == 1 {
			must(t, outbox.StoreReleasePending(ctx, lease, "operationFailed"))
		} else {
			must(t, outbox.StoreCommitPending(ctx, lease, runtimeusage.MeteringEvent{
				EventType: runtimeusage.EventTypeMemoryRecall, Meter: lease.Meter, Units: 1, OccurredAt: time.Now(),
			}))
			want["PUT "+ids[i]] = subject.APIKeySubject
		}
	}

	checkStored := func(status string) {
		t.Helper()
		for i, id := range ids {
			var version, tenant, cluster, payload, state string
			must(t, db.QueryRowContext(ctx, "SELECT subject_version, tenant_id, COALESCE(cluster_id,''), payload_json, status FROM runtime_usage_outbox WHERE operation_id=?", id).
				Scan(&version, &tenant, &cluster, &payload, &state))
			expected := credentials.SpaceKeyVersion
			if i == 2 {
				expected = credentials.ChainBindingVersion
			}
			if state != status || version != expected || !strings.Contains(payload, "credentialId") || strings.Contains(payload, "apiKeySubject") ||
				strings.Contains(tenant+cluster+payload, subjects[i].APIKeySubject) {
				t.Fatalf("unexpected %s outbox row for subject %d", status, i)
			}
		}
	}
	checkStored("pending")

	// A pre-upgrade Chain reservation carries an inline subject. It must
	// settle alongside the new rows, without using the member's tenant ID.
	replay := runtimeusage.NewSQLStore(db, "tidb").WithCredentials(reader)
	inline := &runtimeusage.OperationLease{
		OperationID: uuid.NewString(), Meter: runtimeusage.MeterMemoryRecallRequests, Units: 1,
		Subject: runtimeusage.Subject{TenantID: legacy.TenantID, APIKeySubject: chain.APIKeySubject},
	}
	must(t, replay.StoreReleasePending(ctx, inline, "operationFailed"))
	want["PATCH "+inline.OperationID] = chain.APIKeySubject

	type delivery struct{ operation, key string }
	deliveries := make(chan delivery, len(want)+1)
	console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deliveries <- delivery{r.Method + " " + path.Base(r.URL.Path), r.Header.Get("X-API-Key")}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer console.Close()
	meter, err := metering.NewConsoleRuntime(metering.ConsoleRuntimeConfig{BaseURL: console.URL, InternalSecret: "fixture", Store: replay}, nil)
	must(t, err)
	defer meter.Close(ctx)
	worker := runtimeusage.NewWorker(replay, runtimeusage.NewHTTPClient(console.URL, "fixture", time.Second), meter, nil)
	run, cancel := context.WithTimeout(ctx, 5*time.Second)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = worker.Run(run)
	}()
	defer func() { cancel(); <-stopped }()
	for len(want) > 0 {
		select {
		case got := <-deliveries:
			if got.key == "" || want[got.operation] != got.key {
				t.Fatal("replay changed the operation or billing subject")
			}
			delete(want, got.operation)
		case <-run.Done():
			t.Fatalf("%d missing replay requests", len(want))
		}
	}
	// The HTTP response precedes the worker's final status update.
	for {
		var count int
		must(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM runtime_usage_outbox WHERE status <> 'done'").Scan(&count))
		if count == 0 {
			break
		}
		select {
		case <-run.Done():
			t.Fatal("outbox replay did not finish")
		case <-time.After(10 * time.Millisecond):
		}
	}
	checkStored("done")
	protector, err := secrets.New(reader.Keyring(), encrypt.NewPlainEncryptor(), secrets.WriteFormatLegacy)
	must(t, err)
	var logs bytes.Buffer
	must(t, secretmigrate.Run(ctx, secretmigrate.Deps{DB: db, Backend: "tidb", Credentials: reader, Protector: protector},
		secretmigrate.Options{Mode: secretmigrate.ModeInspectOutbox, TenantFingerprint: logsafe.TenantID(space.TenantID), Limit: 5},
		slog.New(slog.NewJSONHandler(&logs, nil))))
	if !strings.Contains(logs.String(), logsafe.TenantID(space.APIKeySubject)) || strings.Contains(logs.String(), space.APIKeySubject) {
		t.Fatal("inspection must resolve references and print fingerprints only")
	}
}

func testMeteringRetry(t *testing.T, ctx context.Context, db *sql.DB, store *runtimeusage.SQLStore, space runtimeusage.Subject) {
	t.Helper()
	lease := &runtimeusage.OperationLease{OperationID: uuid.NewString(), Subject: space, Meter: runtimeusage.MeterMemoryRecallRequests, Units: 1}
	event := runtimeusage.MeteringEvent{EventType: runtimeusage.EventTypeMemoryRecall, Meter: lease.Meter, Units: 1, OccurredAt: time.Now()}
	must(t, store.StoreCommitPending(ctx, lease, event))
	defer exec(t, ctx, db, "DELETE FROM runtime_usage_outbox WHERE operation_id=?", lease.OperationID)

	evt := metering.Event{
		OperationID: lease.OperationID, TenantID: space.TenantID, APIKeySubject: space.APIKeySubject, CredentialID: space.CredentialID,
		EventType: event.EventType, Meter: event.Meter, Units: event.Units, OccurredAt: event.OccurredAt,
	}
	hash := strings.Repeat("a", 64)
	must(t, store.UpsertMeteringPending(ctx, evt, nil, hash))
	must(t, store.UpsertMeteringPending(ctx, evt, nil, hash))

	evt.Units++
	if err := store.UpsertMeteringPending(ctx, evt, nil, strings.Repeat("b", 64)); err == nil || !strings.Contains(err.Error(), "payload hash conflict") {
		t.Fatalf("changed metering event should conflict, got %v", err)
	}
	var storedHash, status string
	must(t, db.QueryRowContext(ctx, "SELECT payload_hash, status FROM runtime_usage_outbox WHERE operation_id=?", lease.OperationID).Scan(&storedHash, &status))
	if storedHash != hash || status != "terminal_failed" {
		t.Fatal("conflict must retain the original metering hash and stop retries")
	}
}
