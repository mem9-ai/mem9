package credentials

import (
	"context"
	"crypto/hmac"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/logsafe"
)

const (
	SpaceKeyVersion      = "space_key_v1"
	ChainBindingVersion  = "chain_binding_v1"
	internalTenantPrefix = "tnt_"
)

// NewTenantID reserves a namespace distinct from legacy keys, even if a
// mapping is later lost. A compact UUID with the prefix fits VARCHAR(36).
func NewTenantID() string {
	return internalTenantPrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
}

func IsInternalTenantID(id string) bool {
	return len(id) == 36 && strings.HasPrefix(id, internalTenantPrefix) && uuid.Validate(id[len(internalTenantPrefix):]) == nil
}

// OutboxTenantID keeps internal IDs, but never copies a legacy Space key
// into a new outbox row. Metering retries may already carry a fingerprint.
func OutboxTenantID(id string) string {
	if IsInternalTenantID(id) || (len(id) == 31 && strings.HasPrefix(id, "sha256:")) {
		return id
	}
	return logsafe.TenantID(id)
}

// ResolveReference recovers the original billing subject for an accepted
// operation. It does not authorize new requests or follow a replacement key.
func (s *Store) ResolveReference(ctx context.Context, version, id, tenantID string) (string, error) {
	if s == nil || id == "" {
		return "", errors.New("missing credential reference")
	}
	switch version {
	case SpaceKeyVersion:
		var tenant, hashVersion, sealed string
		var digest []byte
		err := s.db.QueryRowContext(ctx, s.query("SELECT tenant_id, hash_version, key_hash, encrypted_key FROM space_keys WHERE id = ?"), id).
			Scan(&tenant, &hashVersion, &digest, &sealed)
		if err != nil || tenant == "" || OutboxTenantID(tenant) != tenantID || s.keys.hashes[hashVersion] == nil {
			return "", errors.New("space credential reference unavailable")
		}
		key, err := s.keys.open(id, sealed)
		if err != nil || key == "" || !hmac.Equal(digest, s.keys.digest(hashVersion, key)) {
			return "", errors.New("space credential verification failed")
		}
		return key, nil
	case ChainBindingVersion:
		// Disabling a binding stops new requests, not the settlement of
		// operations accepted while that binding was active.
		var key string
		err := s.db.QueryRowContext(ctx, s.query("SELECT chain_api_key FROM space_chain_bindings WHERE id = ?"), id).Scan(&key)
		if err != nil || !strings.HasPrefix(key, domain.ChainKeyPrefix) {
			return "", errors.New("chain binding reference unavailable")
		}
		return key, nil
	default:
		return "", errors.New("unsupported credential reference")
	}
}

// ReferenceForLegacySubject handles work accepted before reference writes
// were enabled. Ordinary requests already carry the ID from authentication.
func (s *Store) ReferenceForLegacySubject(ctx context.Context, key, tenantID string) (string, error) {
	if strings.HasPrefix(key, domain.ChainKeyPrefix) {
		var id, stored string
		err := s.db.QueryRowContext(ctx, s.query("SELECT id, chain_api_key FROM space_chain_bindings WHERE chain_api_key = ?"), key).Scan(&id, &stored)
		if err != nil || stored != key {
			return "", errors.New("legacy chain binding unavailable")
		}
		return id, nil
	}
	mapping, err := s.Lookup(ctx, key)
	if err != nil || mapping.TenantID != tenantID {
		return "", errors.New("legacy billing subject mismatch")
	}
	if mapping.ID != "" {
		return mapping.ID, nil
	}
	// An unbackfilled legacy tenant needs a durable reference before its
	// first outbox write. Authentication itself remains read-only.
	id, err := s.insertKey(ctx, s.db, tenantID, key)
	if err == nil {
		return id, nil
	}
	// A concurrent registration may have won either unique constraint.
	mapping, err = s.Lookup(ctx, key)
	if err != nil || mapping.ID == "" || mapping.TenantID != tenantID {
		return "", errors.New("legacy credential registration failed")
	}
	return mapping.ID, nil
}
