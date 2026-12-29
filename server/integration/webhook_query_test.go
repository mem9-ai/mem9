//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"github.com/qiffang/mnemos/server/internal/credentials"
	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/handler"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/service"
	"github.com/qiffang/mnemos/server/internal/webhook"
)

type queryResult struct {
	Ref      string `json:"ref"`
	Found    bool   `json:"found"`
	Webhooks []struct {
		ID                 string `json:"id"`
		LastDeliveryStatus string `json:"last_delivery_status"`
	} `json:"webhooks"`
}

// The batch route must give each key exactly what the single-scope routes give
// it, and must do so without opening a Space database.
func TestWebhookQuery(t *testing.T) {
	dsn := os.Getenv("MNEMO_CREDENTIAL_TEST_DSN")
	if dsn == "" {
		t.Skip("set MNEMO_CREDENTIAL_TEST_DSN to a disposable TiDB DSN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	db := disposableDatabase(t, ctx, dsn)

	secret := filepath.Join(t.TempDir(), "keys.json")
	hmacKey := func(c string) string { return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(c, 32))) }
	writeKeyring := func(current string) {
		data, err := json.Marshal(map[string]any{
			"hash_version": current, "hmac_keys": map[string]string{"v1": hmacKey("h"), "v2": hmacKey("i")},
			"encryption_kid": "k1", "encryption_keys": map[string]string{"k1": hmacKey("e")},
		})
		must(t, err)
		must(t, os.WriteFile(secret, data, 0600))
	}
	newTenant := func(id string, status domain.TenantStatus) *domain.Tenant {
		return &domain.Tenant{ID: id, Name: id, DBHost: "unused", DBPort: 4000, DBUser: "unused", DBPassword: "unused", DBName: "unused", Provider: "tidb_zero", Status: status}
	}
	repo := repository.NewTenantRepo("tidb", db)
	webhookStore := webhook.NewSQLStore(db, "tidb")

	// legacy: the tenant ID is the key and has no mapping.
	legacy, suspended := "abc-legacy-"+uuid.NewString()[:8], uuid.NewString()
	must(t, repo.Create(ctx, newTenant(legacy, domain.TenantActive)))
	must(t, repo.Create(ctx, newTenant(suspended, domain.TenantSuspended)))
	// mapped: the key differs from the tenant ID and uses an older hash version.
	writeKeyring("v1")
	oldStore, err := credentials.New(db, "tidb", secret, credentials.WriteIndependent)
	must(t, err)
	mapped, mappedKey := credentials.NewTenantID(), uuid.NewString()
	must(t, oldStore.CreateTenant(ctx, newTenant(mapped, domain.TenantActive), mappedKey))
	deleted, deletedKey := credentials.NewTenantID(), uuid.NewString()
	must(t, oldStore.CreateTenant(ctx, newTenant(deleted, domain.TenantActive), deletedKey))
	_, err = oldStore.Revoke(ctx, deletedKey)
	must(t, err)
	writeKeyring("v2")
	store, err := credentials.New(db, "tidb", secret, credentials.WriteIndependent)
	must(t, err)

	chain, otherChain := uuid.NewString(), uuid.NewString()
	managementKey, memoryKey, disabledKey := "chain_"+uuid.NewString(), "chain_"+uuid.NewString(), "chain_"+uuid.NewString()
	exec(t, ctx, db, "INSERT INTO space_chains(id,name) VALUES(?,'one'),(?,'two')", chain, otherChain)
	exec(t, ctx, db, "INSERT INTO space_chain_bindings(id,chain_id,role,chain_api_key,disabled) VALUES(?,?,'management',?,0),(?,?,'memory',?,0),(?,?,'management',?,1)",
		uuid.NewString(), chain, managementKey, uuid.NewString(), chain, memoryKey, uuid.NewString(), chain, disabledKey)

	addWebhook := func(scopeType, scopeID string) string {
		id := uuid.NewString()
		now := time.Now().UTC().Truncate(time.Second)
		must(t, webhookStore.CreateEndpoint(ctx, webhook.Endpoint{ID: id, ScopeType: scopeType, ScopeID: scopeID, Name: "hook", URL: "https://example.com/hook", Enabled: true, Events: []string{webhook.EventMemoryAdded}, SecretCiphertext: "sealed-signing-secret", CreatedAt: now, UpdatedAt: now}))
		return id
	}
	addDelivery := func(scopeType, scopeID, endpointID, status string, at time.Time) {
		event := uuid.NewString()
		exec(t, ctx, db, "INSERT INTO webhook_events(id,scope_type,scope_id,event_type,payload_json) VALUES(?,?,?,'memory.added','{}')", event, scopeType, scopeID)
		exec(t, ctx, db, "INSERT INTO webhook_deliveries(id,event_id,endpoint_id,status,created_at) VALUES(?,?,?,?,?)", uuid.NewString(), event, endpointID, status, at)
	}
	quiet, busy := addWebhook(webhook.ScopeTenant, legacy), addWebhook(webhook.ScopeTenant, legacy)
	mappedHook := addWebhook(webhook.ScopeTenant, mapped)
	chainHook := addWebhook(webhook.ScopeChain, chain)
	for scopeType, ids := range map[string][]string{webhook.ScopeTenant: {suspended, deleted, strings.ToUpper(legacy)}, webhook.ScopeChain: {otherChain}} {
		for _, id := range ids {
			addWebhook(scopeType, id)
		}
	}
	base := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	addDelivery(webhook.ScopeTenant, legacy, quiet, "failed", base)
	for i := range 60 {
		addDelivery(webhook.ScopeTenant, legacy, busy, "pending", base.Add(time.Duration(i+1)*time.Minute))
	}
	addDelivery(webhook.ScopeTenant, legacy, busy, "delivered", base.Add(2*time.Hour))

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	pass := func(h http.Handler) http.Handler { return h }
	// Any use of the Space authentication middleware would open a Space database.
	closed := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the batch route used Space authentication") })
	}
	tenantSvc := service.NewTenantService(repo, nil, nil, logger, "", 0, 0, false, encrypt.NewPlainEncryptor()).WithCredentials(store)
	router := handler.NewServer(tenantSvc, nil, "", nil, nil, "", false, service.IngestMode(""), "tidb", logger).
		WithSpaceChainService(service.NewSpaceChainService(repository.NewSpaceChainRepo("tidb", db)).WithCredentials(store), 0.8).
		WithWebhookService(webhook.NewService(webhookStore, encrypt.NewPlainEncryptor(), false)).
		Router(closed, pass, closed, pass)
	post := func(body any) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		must(t, err)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/v1/webhooks/query", bytes.NewReader(data)))
		return w
	}
	type scope map[string]string

	w := post(map[string]any{"scopes": []scope{
		{"ref": "legacy", "api_key": legacy},
		{"ref": "unknown", "api_key": uuid.NewString()},
		{"ref": "mapped", "api_key": mappedKey},
		{"ref": "mapped-id", "api_key": mapped},
		{"ref": "case", "api_key": strings.ToUpper(legacy)},
		{"ref": "suspended", "api_key": suspended},
		{"ref": "deleted", "api_key": deletedKey},
		{"ref": "chain", "api_key": managementKey, "chain_id": chain},
		{"ref": "wrong-chain", "api_key": managementKey, "chain_id": otherChain},
		{"ref": "no-chain-id", "api_key": managementKey},
		{"ref": "memory-key", "api_key": memoryKey, "chain_id": chain},
		{"ref": "disabled-key", "api_key": disabledKey, "chain_id": chain},
		{"ref": "missing-key"},
		{"ref": "long-key", "api_key": strings.Repeat("k", 512)},
		{"ref": "long-chain-key", "api_key": "chain_" + strings.Repeat("k", 512), "chain_id": chain},
		{"ref": "space-as-chain", "api_key": legacy, "chain_id": chain},
	}})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got struct {
		Results []queryResult `json:"results"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &got))
	want := map[string]map[string]string{
		"legacy": {quiet: "failed", busy: "delivered"},
		"mapped": {mappedHook: ""},
		"chain":  {chainHook: ""},
	}
	if len(got.Results) != 16 {
		t.Fatalf("results = %d, want one per scope", len(got.Results))
	}
	for _, result := range got.Results {
		expected, usable := want[result.Ref]
		if result.Found != usable || len(result.Webhooks) != len(expected) {
			t.Errorf("%s: found = %v with %d webhooks, want %v with %d", result.Ref, result.Found, len(result.Webhooks), usable, len(expected))
			continue
		}
		for _, hook := range result.Webhooks {
			if status, ok := expected[hook.ID]; !ok || status != hook.LastDeliveryStatus {
				t.Errorf("%s: unexpected webhook or status %q", result.Ref, hook.LastDeliveryStatus)
			}
		}
	}
	for _, private := range []string{legacy, mappedKey, mapped, suspended, deletedKey, managementKey, memoryKey, disabledKey, "sealed-signing-secret"} {
		if strings.Contains(w.Body.String(), private) || strings.Contains(logs.String(), private) {
			t.Error("a key, tenant ID or signing secret reached the response or the log")
		}
	}

	many := make([]scope, 101)
	for i := range many {
		many[i] = scope{"ref": fmt.Sprint(i), "api_key": legacy}
	}
	for name, body := range map[string]any{
		"empty":         map[string]any{"scopes": []scope{}},
		"too many":      map[string]any{"scopes": many},
		"duplicate ref": map[string]any{"scopes": []scope{{"ref": "a", "api_key": legacy}, {"ref": "a", "api_key": mappedKey}}},
		"missing ref":   map[string]any{"scopes": []scope{{"api_key": legacy}}},
	} {
		if w := post(body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, w.Code)
		}
	}
	if w := post(map[string]any{"scopes": many[:100]}); w.Code != http.StatusOK {
		t.Errorf("100 scopes: status = %d, want 200", w.Code)
	}

	if w := post(map[string]any{"scopes": []scope{{"ref": "a", "api_key": strings.Repeat("k", 200<<10)}}}); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: status = %d, want 413", w.Code)
	}

	// An upgraded database gets the index; repeating the change is safe.
	exec(t, ctx, db, "CREATE INDEX for_foreign_key ON webhook_deliveries (endpoint_id)")
	exec(t, ctx, db, "DROP INDEX idx_webhook_deliveries_endpoint ON webhook_deliveries")
	for range 2 {
		must(t, webhookStore.EnsureDeliveryIndex(ctx))
	}
	var indexed int
	must(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND index_name = 'idx_webhook_deliveries_endpoint'").Scan(&indexed))
	if indexed != 3 {
		t.Errorf("index columns = %d, want 3", indexed)
	}

	deliveries, err := webhookStore.ListEndpointDeliveries(ctx, quiet, 10)
	must(t, err)
	if len(deliveries) != 1 || deliveries[0].EndpointID != quiet || deliveries[0].EventType != webhook.EventMemoryAdded {
		t.Errorf("quiet webhook deliveries = %d, want its own one", len(deliveries))
	}
	hooks := webhook.NewService(webhookStore, encrypt.NewPlainEncryptor(), false)
	if _, err := hooks.ListEndpointDeliveries(ctx, webhook.ScopeTenant, mapped, quiet, 10); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("deliveries of another Space's webhook: error = %v, want not found", err)
	}
	deliveries, err = webhookStore.ListEndpointDeliveries(ctx, busy, 10)
	must(t, err)
	if len(deliveries) != 10 || deliveries[0].Status != "delivered" || !deliveries[0].CreatedAt.After(deliveries[9].CreatedAt) {
		t.Error("busy webhook deliveries are not the newest ten, newest first")
	}

	rows, args := make([]string, 1000), make([]any, 0, 2000)
	for i := range rows {
		rows[i] = "(?, 'tenant', ?, 'hook', 'https://example.com/hook', '[]', 'sealed')"
		args = append(args, uuid.NewString(), mapped)
	}
	exec(t, ctx, db, "INSERT INTO webhook_endpoints(id,scope_type,scope_id,name,url,events_json,secret_ciphertext) VALUES "+strings.Join(rows, ","), args...)
	if w := post(map[string]any{"scopes": []scope{{"ref": "a", "api_key": mappedKey}}}); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "too_many_webhooks") {
		t.Errorf("1001 webhooks: status = %d, want an explicit 422", w.Code)
	}
}

func disposableDatabase(t *testing.T, ctx context.Context, dsn string) *sql.DB {
	t.Helper()
	cfg, err := mysql.ParseDSN(dsn)
	must(t, err)
	root, err := sql.Open("mysql", dsn)
	must(t, err)
	t.Cleanup(func() { root.Close() })
	name := "webhook_query_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = root.ExecContext(ctx, "CREATE DATABASE "+name)
	must(t, err)
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		if _, err := root.ExecContext(cleanupCtx, "DROP DATABASE "+name); err != nil {
			t.Error("disposable database cleanup failed")
		}
	})
	cfg.DBName = name
	cfg.ParseTime = true
	db, err := sql.Open("mysql", cfg.FormatDSN())
	must(t, err)
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("../schema.sql")
	must(t, err)
	for _, statement := range statements(string(schema)) {
		for _, table := range []string{"tenants", "space_keys", "space_chains", "space_chain_bindings", "space_chain_nodes", "webhook_endpoints", "webhook_events", "webhook_deliveries", "upload_tasks"} {
			if strings.HasPrefix(strings.TrimSpace(statement), "CREATE TABLE IF NOT EXISTS "+table+" (") {
				exec(t, ctx, db, statement)
			}
		}
	}
	return db
}
