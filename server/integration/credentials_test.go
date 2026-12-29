//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"github.com/qiffang/mnemos/server/internal/credentials"
	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/handler"
	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/middleware"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/runtimeusage"
	"github.com/qiffang/mnemos/server/internal/service"
	"github.com/qiffang/mnemos/server/internal/tenant"
)

// Exercise real SQL transactions and HTTP auth with synthetic provider/Console
// boundaries. Only this scenario's randomly named disposable database is removed.
func TestCredentialMappings(t *testing.T) {
	dsn := os.Getenv("MNEMO_CREDENTIAL_TEST_DSN")
	if dsn == "" {
		t.Skip("set MNEMO_CREDENTIAL_TEST_DSN to a disposable TiDB DSN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cfg, err := mysql.ParseDSN(dsn)
	must(t, err)
	root, err := sql.Open("mysql", dsn)
	must(t, err)
	defer root.Close()
	var version string
	must(t, root.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version))
	t.Log("database version:", version)
	name := "credential_mapping_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = root.ExecContext(ctx, "CREATE DATABASE "+name)
	must(t, err)
	defer func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		_, err := root.ExecContext(cleanupCtx, "DROP DATABASE "+name)
		if err != nil {
			t.Error("disposable database cleanup failed")
		}
	}()
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	must(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(30 * time.Second)
	schema, err := os.ReadFile("../schema.sql")
	must(t, err)
	for _, statement := range statements(string(schema)) {
		for _, table := range []string{"tenants", "space_keys", "tenant_utm", "space_chains", "space_chain_bindings", "space_chain_nodes"} {
			if strings.HasPrefix(strings.TrimSpace(statement), "CREATE TABLE IF NOT EXISTS "+table+" (") {
				exec(t, ctx, db, statement)
				if table == "space_keys" {
					// Schema preparation must be safe to repeat.
					exec(t, ctx, db, statement)
				}
			}
		}
	}

	secret := filepath.Join(t.TempDir(), "keys.json")
	data, err := json.Marshal(map[string]any{
		"hash_version": "v1", "hmac_keys": map[string]string{"v1": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("h", 32)))},
		"encryption_kid": "k1", "encryption_keys": map[string]string{"k1": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("e", 32)))},
	})
	must(t, err)
	must(t, os.WriteFile(secret, data, 0600))
	store, err := credentials.New(db, "tidb", secret, credentials.WriteLegacy)
	must(t, err)
	must(t, store.CheckSchema(ctx))
	repo := repository.NewTenantRepo("tidb", db)
	old, fresh := uuid.NewString(), uuid.NewString()
	must(t, repo.Create(ctx, &domain.Tenant{ID: old, Name: old, DBHost: "unused", DBPort: 4000, DBUser: "unused", DBPassword: "unused", DBName: "unused", Provider: "tidb_zero", Status: domain.TenantActive}))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := service.NewTenantService(repo, fixtureProvisioner{id: fresh}, realPool{db}, logger, "", 0, 0, false, encrypt.NewPlainEncryptor()).WithCredentials(store)
	chains := repository.NewSpaceChainRepo("tidb", db)
	authPool := &observedPool{realPool: realPool{db}}
	authEncryptor := &observedEncryptor{Encryptor: encrypt.NewPlainEncryptor()}
	tenantMW := middleware.ResolveTenant(repo, authPool, authEncryptor, nil, middleware.WithCredentials(store))
	apiMW := middleware.ResolveApiKey(repo, authPool, authEncryptor, nil, middleware.WithCredentials(store), middleware.WithSpaceChainRepo(chains))
	consoleKeys := make(chan string, 10)
	console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		consoleKeys <- r.Header.Get("X-API-Key")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"mem9ApiKey":{"status":"active"},"meters":[]}`)
	}))
	defer console.Close()
	quota := runtimeusage.NewHTTPClient(console.URL, "synthetic-internal-secret", time.Second)
	manager := runtimeusage.NewManager(runtimeusage.Config{Enabled: true}, quota, nil, logger)
	pass := func(h http.Handler) http.Handler { return h }
	router := handler.NewServer(svc, nil, "", nil, nil, "", false, service.IngestMode(""), "tidb", logger).
		WithSpaceRevokeSecret("test-revoke").
		WithSpaceChainService(service.NewSpaceChainService(chains).WithCredentials(store), 0.8).
		WithRuntimeUsage(manager).Router(tenantMW, pass, apiMW, pass)

	created := request(t, router, http.MethodPost, "/v1alpha1/mem9s", "", http.StatusCreated)
	var provision struct {
		ID string `json:"id"`
	}
	must(t, json.Unmarshal(created.Body.Bytes(), &provision))
	if provision.ID != fresh {
		t.Fatal("provisioning changed the provider-issued API key")
	}
	var mappedID, ciphertext string
	var digest []byte
	must(t, db.QueryRowContext(ctx, "SELECT tenant_id, key_hash, encrypted_key FROM space_keys").Scan(&mappedID, &digest, &ciphertext))
	hash := hmac.New(sha256.New, []byte(strings.Repeat("h", 32)))
	hash.Write([]byte(fresh))
	if mappedID != fresh || !hmac.Equal(digest, hash.Sum(nil)) || strings.Contains(ciphertext, fresh) {
		t.Fatal("provisioned mapping changed identity or did not protect the credential")
	}
	var nullMetadata bool
	must(t, db.QueryRowContext(ctx, "SELECT cluster_id IS NULL AND claim_url IS NULL AND claim_expires_at IS NULL FROM tenants WHERE id=?", fresh).Scan(&nullMetadata))
	if !nullMetadata {
		t.Fatal("provisioning changed nullable provider metadata")
	}

	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := middleware.AuthFromContext(r.Context())
		json.NewEncoder(w).Encode(map[string]string{"tenant": auth.TenantID, "subject": auth.APIKeySubject})
	})
	api := apiMW(echo)
	pathAPI := chi.NewRouter()
	pathAPI.With(tenantMW).Get("/{tenantID}", echo.ServeHTTP)
	assertAuth := func(key, tenantID string) {
		t.Helper()
		for _, result := range []*httptest.ResponseRecorder{
			request(t, api, http.MethodGet, "/", key, http.StatusOK),
			request(t, pathAPI, http.MethodGet, "/"+key, "", http.StatusOK),
		} {
			var got map[string]string
			must(t, json.Unmarshal(result.Body.Bytes(), &got))
			if got["tenant"] != tenantID || got["subject"] != key {
				t.Fatal("authentication confused tenant identity and original request key")
			}
		}
		request(t, router, http.MethodGet, "/v1alpha2/status", key, http.StatusOK)
		request(t, router, http.MethodGet, "/v1alpha2/mem9s/runtime-state", key, http.StatusOK)
		select {
		case got := <-consoleKeys:
			if got != key {
				t.Fatal("Console received an internal identity instead of the original key")
			}
		case <-ctx.Done():
			t.Fatal("Console did not receive runtime-state request")
		}
	}
	assertAuth(old, old)
	assertAuth(fresh, fresh)
	var count int
	must(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM space_keys").Scan(&count))
	if count != 1 {
		t.Fatal("authentication unexpectedly registered an old key")
	}
	request(t, api, http.MethodGet, "/", uuid.NewString(), http.StatusBadRequest)

	// A synthetic remapping proves lookup precedence and raw-key propagation
	// even when the resolved tenant ID differs.
	exec(t, ctx, db, "UPDATE space_keys SET tenant_id=? WHERE tenant_id=?", old, fresh)
	assertAuth(fresh, old)
	exec(t, ctx, db, "UPDATE space_keys SET tenant_id=? WHERE tenant_id=?", fresh, old)

	chain, chainKey := uuid.NewString(), "chain_"+uuid.NewString()
	exec(t, ctx, db, "INSERT INTO space_chains(id,name) VALUES(?,'integration')", chain)
	exec(t, ctx, db, "INSERT INTO space_chain_bindings(id,chain_id,chain_api_key) VALUES(?,?,?)", uuid.NewString(), chain, chainKey)
	for position, id := range []string{old, fresh} {
		exec(t, ctx, db, "INSERT INTO space_chain_nodes(id,chain_id,tenant_id,position) VALUES(?,?,?,?)", uuid.NewString(), chain, id, position)
	}
	chainResponse := request(t, api, http.MethodGet, "/", chainKey, http.StatusOK)
	var chainAuth map[string]string
	must(t, json.Unmarshal(chainResponse.Body.Bytes(), &chainAuth))
	if chainAuth["subject"] != chainKey {
		t.Fatal("Chain authentication changed its original subject")
	}
	request(t, router, http.MethodGet, "/v1alpha2/mem9s/runtime-state", chainKey, http.StatusOK)
	if <-consoleKeys != chainKey {
		t.Fatal("Console did not receive the original Chain key")
	}

	for _, provider := range []string{tenant.ZeroProvisionerType, tenant.StarterProvisionerType} {
		for _, id := range []string{old, fresh} {
			exec(t, ctx, db, "UPDATE tenants SET provider=? WHERE id=?", provider, id)
			assertAuth(id, id)
			for _, state := range []struct {
				status  domain.TenantStatus
				deleted bool
			}{
				{domain.TenantProvisioning, false},
				{domain.TenantSuspended, false},
				{domain.TenantDeleted, false},
				{"unknown", false},
				{domain.TenantActive, true},
				{domain.TenantSuspended, true},
			} {
				exec(t, ctx, db, "UPDATE tenants SET status=?,deleted_at=IF(?,CURRENT_TIMESTAMP,NULL) WHERE id=?", state.status, state.deleted, id)
				decrypts, gets := authEncryptor.decrypts.Load(), authPool.gets.Load()
				request(t, api, http.MethodGet, "/", id, http.StatusBadRequest)
				if authEncryptor.decrypts.Load() != decrypts || authPool.gets.Load() != gets {
					t.Fatal("header auth rejection reached credential decryption or the database pool")
				}
				if provider == tenant.StarterProvisionerType && !state.deleted {
					request(t, pathAPI, http.MethodGet, "/"+id, "", http.StatusOK)
				} else {
					request(t, pathAPI, http.MethodGet, "/"+id, "", http.StatusForbidden)
					if authEncryptor.decrypts.Load() != decrypts || authPool.gets.Load() != gets {
						t.Fatal("path auth rejection reached credential decryption or the database pool")
					}
				}
				status, err := svc.KeyStatus(ctx, id)
				if state.deleted || state.status == domain.TenantDeleted {
					if !errors.Is(err, domain.ErrNotFound) {
						t.Fatal("key status bypassed tenant deletion")
					}
				} else {
					must(t, err)
					if status != domain.KeyStatusInactive {
						t.Fatal("key status bypassed tenant lifecycle")
					}
				}
			}
			exec(t, ctx, db, "UPDATE tenants SET status='active',deleted_at=NULL WHERE id=?", id)
			assertAuth(id, id)
		}
	}

	// A reader-only replica and a writer share the same database.
	writer, err := credentials.New(db, "tidb", secret, credentials.WriteReferences)
	must(t, err)
	writerMW := middleware.ResolveApiKey(repo, authPool, authEncryptor, nil, middleware.WithCredentials(writer), middleware.WithSpaceChainRepo(chains))
	subject := func(key string) runtimeusage.Subject {
		t.Helper()
		var result runtimeusage.Subject
		h := writerMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := middleware.AuthFromContext(r.Context())
			result = runtimeusage.Subject{TenantID: auth.TenantID, ClusterID: auth.ClusterID, APIKeySubject: auth.APIKeySubject, CredentialID: auth.CredentialID}
		}))
		request(t, h, http.MethodGet, "/", key, http.StatusOK)
		return result
	}
	if subject(fresh).CredentialID == "" || subject(chainKey).CredentialID == "" || subject(old).CredentialID != "" {
		t.Fatal("expected references for mapped Space and Chain keys only")
	}
	testReferenceOutbox(t, ctx, db, writer, store, subject(fresh), subject(old), subject(chainKey))
	assertAuth(old, old)

	splitWriter, err := credentials.New(db, "tidb", secret, credentials.WriteIndependent)
	must(t, err)
	clusterID := uuid.NewString()
	splitSvc := service.NewTenantService(repo, fixtureProvisioner{id: clusterID, clusterID: clusterID}, realPool{db}, logger, "", 0, 0, false, encrypt.NewPlainEncryptor()).WithCredentials(splitWriter)
	splitSvc.WithUTMRepo(repository.NewUTMRepo("tidb", db))
	splitRouter := handler.NewServer(splitSvc, nil, "", nil, nil, "", false, service.IngestMode(""), "tidb", logger).Router(tenantMW, pass, writerMW, pass)
	created = request(t, splitRouter, http.MethodPost, "/v1alpha1/mem9s?utm_source=split", "", http.StatusCreated)
	must(t, json.Unmarshal(created.Body.Bytes(), &provision))
	key := provision.ID
	mapping, err := store.Lookup(ctx, key)
	must(t, err)
	tenantID := mapping.TenantID
	if uuid.Validate(key) != nil || key == clusterID || key == mapping.ID || !credentials.IsInternalTenantID(tenantID) || tenantID == mapping.ID {
		t.Fatal("client key, credential ID, internal ID and Zero cluster ID must be distinct")
	}
	registered, err := repo.GetByID(ctx, tenantID)
	must(t, err)
	if registered.Name != tenantID || registered.ClusterID != clusterID || registered.Status != domain.TenantActive || registered.SchemaVersion != 1 {
		t.Fatal("new tenant metadata or activation changed")
	}
	var source string
	must(t, db.QueryRowContext(ctx, "SELECT source FROM tenant_utm WHERE tenant_id=?", tenantID).Scan(&source))
	if source != "split" {
		t.Fatal("UTM attribution did not follow the internal tenant ID")
	}
	assertAuth(key, tenantID)
	for _, invalid := range []string{tenantID, mapping.ID, clusterID} {
		request(t, api, http.MethodGet, "/", invalid, http.StatusBadRequest)
		request(t, pathAPI, http.MethodGet, "/"+invalid, "", http.StatusNotFound)
		request(t, router, http.MethodGet, "/v1alpha2/status", invalid, http.StatusNotFound)
		request(t, router, http.MethodGet, "/v1alpha2/mem9s/runtime-state", invalid, http.StatusNotFound)
	}
	replace := func(candidate string, status int) {
		t.Helper()
		body := `{"nodes":[{"tenant_id":"` + old + `"},{"tenant_id":"` + candidate + `"}]}`
		r := httptest.NewRequest(http.MethodPut, "/v1alpha2/space-chains/"+chain+"/nodes", strings.NewReader(body))
		r.Header.Set("X-API-Key", chainKey)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != status || strings.Contains(w.Body.String(), key) || strings.Contains(w.Body.String(), tenantID) {
			t.Fatalf("unexpected Chain node response, status %d", w.Code)
		}
	}
	replace(key, http.StatusOK)
	replace(tenantID, http.StatusNotFound)
	nodes, err := chains.ListNodes(ctx, chain)
	must(t, err)
	if len(nodes) != 2 || nodes[0].TenantID != old || nodes[1].TenantID != tenantID {
		t.Fatal("Chain did not persist internal tenant IDs")
	}
	request(t, api, http.MethodGet, "/", chainKey, http.StatusOK)
	testReferenceOutbox(t, ctx, db, splitWriter, store, subject(key), subject(fresh), subject(chainKey))
	if _, err := store.ResolveReference(ctx, credentials.SpaceKeyVersion, mapping.ID, fresh); err == nil {
		t.Fatal("resolved a reference for the wrong tenant")
	}
	var auditLogs bytes.Buffer
	revokeRouter := handler.NewServer(svc, nil, "", nil, nil, "", false, service.IngestMode(""), "tidb", slog.New(slog.NewJSONHandler(&auditLogs, nil))).
		WithSpaceRevokeSecret("test-revoke").
		Router(pass, pass, pass, pass)
	revoke := func(candidate, wantTenant string, want int) {
		t.Helper()
		auditLogs.Reset()
		r := httptest.NewRequest(http.MethodPost, "/internal/v1/spaces/revoke", strings.NewReader(`{"revoked_by_user_id":"user-1"}`))
		r.Header.Set("Authorization", "Bearer test-revoke")
		r.Header.Set("X-API-Key", candidate)
		w := httptest.NewRecorder()
		revokeRouter.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), candidate) {
			t.Fatalf("unexpected revocation response, status %d", w.Code)
		}
		var record struct {
			Msg     string `json:"msg"`
			Outcome string `json:"outcome"`
			Tenant  string `json:"tenant"`
			UserID  string `json:"revoked_by_user_id"`
		}
		must(t, json.NewDecoder(bytes.NewReader(auditLogs.Bytes())).Decode(&record))
		wantOutcome := "failed"
		if want == http.StatusNoContent {
			wantOutcome = "succeeded"
		}
		if record.Msg != "space revocation" || record.Outcome != wantOutcome || record.Tenant != logsafe.TenantID(wantTenant) || record.UserID != "user-1" || strings.Contains(auditLogs.String(), candidate) {
			t.Fatalf("unexpected audit record for status %d", w.Code)
		}
	}
	revoke(tenantID, "", http.StatusNotFound)
	revoke(chainKey, "", http.StatusBadRequest)
	assertAuth(key, tenantID)
	revoke(key, tenantID, http.StatusNoContent)
	revoke(key, tenantID, http.StatusNoContent)
	replace(key, http.StatusNotFound)
	nodes, err = chains.ListNodes(ctx, chain)
	must(t, err)
	if len(nodes) != 1 || nodes[0].TenantID != old {
		t.Fatal("revoked Space was reattached or a healthy node was lost")
	}
	request(t, api, http.MethodGet, "/", chainKey, http.StatusOK)
	request(t, api, http.MethodGet, "/", key, http.StatusBadRequest)
	request(t, pathAPI, http.MethodGet, "/"+key, "", http.StatusForbidden)
	request(t, router, http.MethodGet, "/v1alpha2/status", key, http.StatusNotFound)
	if resolved, err := store.ResolveReference(ctx, credentials.SpaceKeyVersion, mapping.ID, tenantID); err != nil || resolved != key {
		t.Fatal("revocation broke an accepted billing reference")
	}
	exec(t, ctx, db, "UPDATE space_keys SET encrypted_key=? WHERE id=?", ciphertext, mapping.ID)
	if _, err := store.ResolveReference(ctx, credentials.SpaceKeyVersion, mapping.ID, tenantID); err == nil {
		t.Fatal("accepted another credential's ciphertext")
	}
	exec(t, ctx, db, "DELETE FROM space_keys WHERE id=?", mapping.ID)
	request(t, api, http.MethodGet, "/", key, http.StatusBadRequest)
	request(t, api, http.MethodGet, "/", tenantID, http.StatusBadRequest)
	replace(tenantID, http.StatusNotFound)

	// Removing the mapping table must fail reads explicitly, not fall through.
	// A failed mapping insert must also roll back its preceding tenant insert.
	exec(t, ctx, db, "RENAME TABLE space_keys TO space_keys_unavailable")
	request(t, api, http.MethodGet, "/", old, http.StatusServiceUnavailable)
	failedID := uuid.NewString()
	failedSvc := service.NewTenantService(repo, fixtureProvisioner{id: failedID}, realPool{db}, logger, "", 0, 0, false, encrypt.NewPlainEncryptor()).WithCredentials(store)
	if _, err := failedSvc.Provision(ctx, service.ProvisionRequest{}); err == nil {
		t.Fatal("provisioning succeeded without its credential mapping")
	}
	if _, err := splitSvc.Provision(ctx, service.ProvisionRequest{}); err == nil {
		t.Fatal("split provisioning succeeded without its credential mapping")
	}
	must(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tenants").Scan(&count))
	if count != 3 {
		t.Fatal("failed mapping insert left a partially provisioned tenant")
	}
	exec(t, ctx, db, "RENAME TABLE space_keys_unavailable TO space_keys")
	assertAuth(fresh, fresh)
	unmapped := uuid.NewString()
	must(t, repo.Create(ctx, &domain.Tenant{ID: unmapped, Name: unmapped, DBHost: "unused", DBPort: 4000, DBUser: "unused", DBPassword: "unused", DBName: "unused", Provider: tenant.StarterProvisionerType, Status: domain.TenantActive}))
	// Two deletes can both plan replacements from [old, unmapped, fresh].
	// Even if the last replacement put a node back, revocation must remove
	// both deleted tenants and preserve the third as the new first node.
	var planned []domain.SpaceChainNode
	for i, id := range []string{old, unmapped, fresh} {
		planned = append(planned, domain.SpaceChainNode{ID: uuid.NewString(), ChainID: chain, TenantID: id, Position: i})
	}
	must(t, chains.ReplaceNodes(ctx, chain, planned))
	db.SetMaxOpenConns(3)
	results := make(chan error, 2)
	for _, raw := range []string{old, unmapped} {
		go func() {
			_, err := store.Revoke(ctx, raw)
			results <- err
		}()
	}
	for range 2 {
		must(t, <-results)
	}
	if err := chains.ReplaceNodes(ctx, chain, planned[1:]); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stale replacement after concurrent deletes: %v", err)
	}
	nodes, err = chains.ListNodes(ctx, chain)
	must(t, err)
	if len(nodes) != 1 || nodes[0].TenantID != fresh || nodes[0].Position != 0 {
		t.Fatal("concurrent deletes damaged the remaining Chain")
	}
	request(t, api, http.MethodGet, "/", chainKey, http.StatusOK)
	revoke(unmapped, unmapped, http.StatusNoContent)
	request(t, pathAPI, http.MethodGet, "/"+unmapped, "", http.StatusForbidden)
	revoke(old, old, http.StatusNoContent)
	request(t, api, http.MethodGet, "/", old, http.StatusBadRequest)
	request(t, pathAPI, http.MethodGet, "/"+old, "", http.StatusForbidden)
	// A lost response must not strand a billable Chain in Console. Only
	// DELETE can confirm a tombstone, using the exact management credential.
	path := "/v1alpha2/space-chains/" + chain
	memoryKey := "chain_" + uuid.NewString()
	exec(t, ctx, db, "INSERT INTO space_chain_bindings(id,chain_id,chain_api_key,role) VALUES(?,?,?,'memory')", uuid.NewString(), chain, memoryKey)
	request(t, router, http.MethodDelete, path, chainKey, http.StatusNoContent)
	request(t, router, http.MethodDelete, path, chainKey, http.StatusNoContent)
	request(t, router, http.MethodGet, path, chainKey, http.StatusNotFound)
	request(t, router, http.MethodDelete, path, memoryKey, http.StatusNotFound)
	request(t, router, http.MethodDelete, path, "chain_"+uuid.NewString(), http.StatusNotFound)
	request(t, router, http.MethodDelete, "/v1alpha2/space-chains/"+uuid.NewString(), chainKey, http.StatusNotFound)
	exec(t, ctx, db, "UPDATE space_chain_bindings SET disabled=1 WHERE chain_id=?", chain)
	request(t, router, http.MethodDelete, path, chainKey, http.StatusNotFound)
	t.Log("verified unchanged keys, transactional mappings, legacy fallback, read-only auth, raw Console subjects, Chain compatibility and transaction rollback")
}

type realPool struct{ db *sql.DB }

func (p realPool) Get(context.Context, string, string) (*sql.DB, error) { return p.db, nil }
func (p realPool) Backend() string                                      { return "tidb" }

type observedPool struct {
	realPool
	gets atomic.Int64
}

func (p *observedPool) Get(ctx context.Context, id, dsn string) (*sql.DB, error) {
	p.gets.Add(1)
	return p.realPool.Get(ctx, id, dsn)
}

type observedEncryptor struct {
	encrypt.Encryptor
	decrypts atomic.Int64
}

func (e *observedEncryptor) Decrypt(ctx context.Context, ciphertext string) (string, error) {
	e.decrypts.Add(1)
	return e.Encryptor.Decrypt(ctx, ciphertext)
}

type fixtureProvisioner struct{ id, clusterID string }

func (p fixtureProvisioner) Provision(context.Context) (*tenant.ClusterInfo, error) {
	return &tenant.ClusterInfo{ID: p.id, ClusterID: p.clusterID, Host: "unused", Port: 4000, Username: "unused", Password: "unused", DBName: "unused"}, nil
}
func (fixtureProvisioner) InitSchema(context.Context, *sql.DB) error { return nil }
func (fixtureProvisioner) ProviderType() string                      { return "tidb_zero" }

func request(t *testing.T, h http.Handler, method, path, key string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	if key != "" {
		r.Header.Set("X-API-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, status)
	}
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func exec(t *testing.T, ctx context.Context, db *sql.DB, q string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(ctx, q, args...)
	must(t, err)
}

func statements(data string) []string {
	var lines []string
	for _, line := range strings.Split(data, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			lines = append(lines, line)
		}
	}
	return strings.Split(strings.Join(lines, "\n"), ";")
}
