package credentials

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/qiffang/mnemos/server/internal/domain"
)

// WriteMode affects only new work. Readers support all formats during a rollout.
type WriteMode string

const (
	WriteLegacy      WriteMode = "legacy"
	WriteReferences  WriteMode = "references"
	WriteIndependent WriteMode = "independent"
)

// Store resolves client Space keys to control-plane tenant identities.
type Store struct {
	db        *sql.DB
	backend   string
	keys      *Keyring
	writeMode WriteMode
}

func New(db *sql.DB, backend, secretFile string, mode WriteMode) (*Store, error) {
	keys, err := LoadKeyring(secretFile)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, backend: backend, keys: keys, writeMode: mode}, nil
}

func (s *Store) IssuesIndependentKeys() bool {
	return s != nil && s.writeMode == WriteIndependent
}

func (s *Store) WritesReferences() bool {
	return s != nil && (s.writeMode == WriteReferences || s.writeMode == WriteIndependent)
}

// Keyring returns the keyring loaded for credential storage.
func (s *Store) Keyring() *Keyring {
	if s == nil {
		return nil
	}
	return s.keys
}

func (s *Store) query(q string) string {
	if s.backend != "postgres" && s.backend != "db9" {
		return q
	}
	var b strings.Builder
	index := 0
	for _, r := range q {
		if r == '?' {
			index++
			b.WriteString("$" + strconv.Itoa(index))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (s *Store) CheckSchema(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT id, hash_version, key_hash, encrypted_key, tenant_id FROM space_keys LIMIT 0")
	if err != nil {
		return errors.New("credential schema missing; apply the space_keys schema before starting the server")
	}
	return rows.Close()
}

type Mapping struct {
	ID       string // Empty only for legacy tenants without a mapping.
	TenantID string
}

// Lookup accepts a Space key, never an internal tenant ID. Only an exact,
// unmapped legacy identity can fall back after all key versions miss.
func (s *Store) Lookup(ctx context.Context, key string) (Mapping, error) {
	key = strings.TrimSpace(key)
	if key == "" || IsInternalTenantID(key) {
		return Mapping{}, domain.ErrNotFound
	}
	if s == nil {
		return Mapping{TenantID: key}, nil
	}
	var m Mapping
	for _, version := range s.keys.versions() {
		err := s.db.QueryRowContext(ctx, s.query("SELECT id, tenant_id FROM space_keys WHERE hash_version = ? AND key_hash = ?"), version, s.keys.digest(version, key)).Scan(&m.ID, &m.TenantID)
		if err == nil {
			if m.ID == "" || m.TenantID == "" {
				return Mapping{}, errors.New("invalid credential mapping")
			}
			return m, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Mapping{}, errors.New("credential lookup failed")
		}
	}

	// Compare the stored bytes too, since the database may use a
	// case-insensitive or space-insensitive collation.
	err := s.db.QueryRowContext(ctx, s.query(`SELECT t.id FROM tenants t
LEFT JOIN space_keys k ON k.tenant_id = t.id WHERE t.id = ? AND k.id IS NULL`), key).Scan(&m.TenantID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && m.TenantID != key) {
		return Mapping{}, domain.ErrNotFound
	}
	if err != nil {
		return Mapping{}, errors.New("legacy credential lookup failed")
	}
	return m, nil
}

// Revoke soft-deletes the one tenant behind a Space key. Keep its original
// mapping for retries of accepted work. Both mapped and legacy lookups still
// resolve after deletion, so a lost response can safely be retried.
// It returns the tenant ID whenever the key resolved, even if revocation failed.
func (s *Store) Revoke(ctx context.Context, key string) (string, error) {
	mapping, err := s.Lookup(ctx, key)
	if err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return mapping.TenantID, errors.New("begin space revocation failed")
	}
	defer tx.Rollback()

	// Serialize with node replacement, including a retry after a lost response.
	var deleted bool
	if err := tx.QueryRowContext(ctx, s.query("SELECT deleted_at IS NOT NULL FROM tenants WHERE id = ? FOR UPDATE"), mapping.TenantID).Scan(&deleted); err != nil {
		return mapping.TenantID, errors.New("could not confirm space identity")
	}
	if !deleted {
		if _, err := tx.ExecContext(ctx, s.query(`UPDATE tenants
SET status = 'deleted', deleted_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
WHERE id = ?`), mapping.TenantID); err != nil {
			return mapping.TenantID, errors.New("space revocation failed")
		}
	}
	if _, err := tx.ExecContext(ctx, s.query("DELETE FROM space_chain_nodes WHERE tenant_id = ?"), mapping.TenantID); err != nil {
		return mapping.TenantID, errors.New("detach revoked space failed")
	}
	return mapping.TenantID, tx.Commit()
}

// CreateTenant registers the tenant and its client key in one transaction.
func (s *Store) CreateTenant(ctx context.Context, t *domain.Tenant, apiKey string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("begin tenant registration failed")
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, s.query(`INSERT INTO tenants
(id, name, db_host, db_port, db_user, db_password, db_name, db_tls, provider, cluster_id, claim_url, claim_expires_at, status, schema_version, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`),
		t.ID, t.Name, t.DBHost, t.DBPort, t.DBUser, t.DBPassword, t.DBName, t.DBTLS,
		t.Provider, optionalString(t.ClusterID), optionalString(t.ClaimURL), t.ClaimExpiresAt, string(t.Status), t.SchemaVersion)
	if err != nil {
		return errors.New("tenant registration failed")
	}
	if _, err := s.insertKey(ctx, tx, t.ID, apiKey); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errors.New("commit tenant registration failed")
	}
	return nil
}

type keyExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Store) insertKey(ctx context.Context, db keyExecer, tenantID, apiKey string) (string, error) {
	id := uuid.NewString()
	sealed, err := s.keys.seal(id, apiKey)
	if err != nil {
		return "", err
	}
	_, err = db.ExecContext(ctx, s.query("INSERT INTO space_keys (id, hash_version, key_hash, encrypted_key, tenant_id) VALUES (?, ?, ?, ?, ?)"),
		id, s.keys.HashVersion, s.keys.digest(s.keys.HashVersion, apiKey), sealed, tenantID)
	if err != nil {
		return "", errors.New("tenant credential registration failed")
	}
	return id, nil
}

func optionalString(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}

// LookupActive resolves many Space keys in a fixed number of queries. The result
// maps each accepted key, exactly as passed in, to its tenant ID. Keys that are
// unknown or belong to an inactive or deleted Space are left out. It follows the
// same version order and exact legacy fallback as Lookup.
func (s *Store) LookupActive(ctx context.Context, keys []string) (map[string]string, error) {
	if s == nil {
		return nil, errors.New("space credential store unavailable")
	}
	tenantIDs := make(map[string]string, len(keys))
	pending := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if key != "" && key == strings.TrimSpace(key) && !IsInternalTenantID(key) {
			pending[key] = struct{}{}
		}
	}

	for _, version := range s.keys.versions() {
		if len(pending) == 0 {
			break
		}
		byDigest := make(map[string]string, len(pending))
		args := make([]any, 0, len(pending)+1)
		args = append(args, version)
		for key := range pending {
			digest := s.keys.digest(version, key)
			byDigest[string(digest)] = key
			args = append(args, digest)
		}
		err := s.eachPair(ctx, "SELECT key_hash, tenant_id FROM space_keys WHERE hash_version = ? AND key_hash IN ("+marks(len(byDigest))+")", args, func(digest []byte, tenantID string) {
			if key, ok := byDigest[string(digest)]; ok && tenantID != "" {
				tenantIDs[key] = tenantID
				delete(pending, key)
			}
		})
		if err != nil {
			return nil, errors.New("credential lookup failed")
		}
	}

	if len(pending) > 0 {
		args := make([]any, 0, len(pending))
		for key := range pending {
			args = append(args, key)
		}
		err := s.eachPair(ctx, `SELECT t.id, t.id FROM tenants t
LEFT JOIN space_keys k ON k.tenant_id = t.id WHERE t.id IN (`+marks(len(args))+`) AND k.id IS NULL`, args, func(_ []byte, tenantID string) {
			// Compare the stored bytes too, as Lookup does.
			if _, ok := pending[tenantID]; ok {
				tenantIDs[tenantID] = tenantID
			}
		})
		if err != nil {
			return nil, errors.New("legacy credential lookup failed")
		}
	}
	if len(tenantIDs) == 0 {
		return tenantIDs, nil
	}

	args := make([]any, 0, len(tenantIDs)+1)
	args = append(args, string(domain.TenantActive))
	for _, tenantID := range tenantIDs {
		args = append(args, tenantID)
	}
	active := make(map[string]struct{}, len(tenantIDs))
	err := s.eachPair(ctx, "SELECT id, id FROM tenants WHERE status = ? AND deleted_at IS NULL AND id IN ("+marks(len(tenantIDs))+")", args, func(_ []byte, tenantID string) {
		active[tenantID] = struct{}{}
	})
	if err != nil {
		return nil, errors.New("space status lookup failed")
	}
	for key, tenantID := range tenantIDs {
		if _, ok := active[tenantID]; !ok {
			delete(tenantIDs, key)
		}
	}
	return tenantIDs, nil
}

func (s *Store) eachPair(ctx context.Context, query string, args []any, visit func([]byte, string)) error {
	rows, err := s.db.QueryContext(ctx, s.query(query), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var first []byte
		var second string
		if err := rows.Scan(&first, &second); err != nil {
			return err
		}
		visit(first, second)
	}
	return rows.Err()
}

func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
