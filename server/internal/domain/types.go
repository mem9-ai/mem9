package domain

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// MemoryType classifies how a memory was created.
type MemoryType string

const (
	TypePinned  MemoryType = "pinned"
	TypeInsight MemoryType = "insight"
	TypeSession MemoryType = "session"
)

// MemoryState represents the lifecycle state of a memory.
type MemoryState string

const (
	StateActive   MemoryState = "active"
	StatePaused   MemoryState = "paused"
	StateArchived MemoryState = "archived"
	StateDeleted  MemoryState = "deleted"
)

// Memory represents a piece of shared knowledge stored in a space.
type Memory struct {
	ID         string          `json:"id"`
	Content    string          `json:"content"`
	MemoryType MemoryType      `json:"memory_type"`
	Source     string          `json:"source,omitempty"`
	Tags       []string        `json:"tags,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
	Embedding  []float32       `json:"-"`

	AgentID      string `json:"agent_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	AppID        string `json:"appId,omitempty"`
	UpdatedBy    string `json:"updated_by,omitempty"`
	SupersededBy string `json:"superseded_by,omitempty"`

	State     MemoryState `json:"state"`
	Version   int         `json:"version"`
	CreatedAt time.Time   `json:"created_at"`
	UpdatedAt time.Time   `json:"updated_at"`

	Score *float64 `json:"score,omitempty"`

	Confidence *int `json:"confidence,omitempty"`

	// RelativeAge is a human-readable recency string (e.g. "3 days ago").
	// Populated server-side at query time for search results only; never stored.
	RelativeAge string `json:"relative_age,omitempty"`

	// ChainSource is populated only when the response was produced through a Space Chain.
	ChainSource *ChainSource `json:"chain_source,omitempty"`
}

const ChainKeyPrefix = "chain_"

// ChainSource identifies which Space Chain node produced a response item.
type ChainSource struct {
	ChainID      string `json:"chain_id"`
	NodePosition int    `json:"node_position"`
	// TenantID can be a legacy Space key. It is computed per request, never stored,
	// and must not leave the server: runtime code uses it to de-duplicate and to
	// pick the Space-scoped webhook, but it is hidden from every JSON encoding.
	TenantID        string `json:"-"`
	ExternalSpaceID string `json:"external_space_id,omitempty"`
}

type AuthInfo struct {
	AgentName string

	// Dedicated-cluster model (non-empty when using tenant token)
	TenantID  string
	TenantDB  *sql.DB
	ClusterID string

	// APIKeySubject is the billing/quota subject passed to runtime usage
	// service APIs. It must not be logged raw.
	APIKeySubject string
	// CredentialID identifies the exact Space key or Chain binding used for billing.
	CredentialID string

	// Chain is non-nil when X-API-Key resolved to a Space Chain key.
	Chain *ChainAuth
}

func (a *AuthInfo) IsChain() bool {
	return a != nil && a.Chain != nil
}

// ChainAuth is request auth material resolved from a chain_ API key.
type ChainAuth struct {
	ChainID string
	APIKey  string
	Nodes   []ChainAuthNode
}

// ChainAuthNode is a resolved Space Chain node with an open tenant DB handle.
type ChainAuthNode struct {
	SpaceChainNode
	TenantDB  *sql.DB
	ClusterID string
}

// SpaceChain is the control-plane source of truth for an ordered chain of Spaces.
type SpaceChain struct {
	ID              string     `json:"id"`
	ProjectID       string     `json:"project_id,omitempty"`
	Name            string     `json:"name"`
	Description     string     `json:"description,omitempty"`
	CreatedByUserID string     `json:"created_by_user_id,omitempty"`
	DeletedAt       *time.Time `json:"deleted_at,omitempty"`
	DeletedByUserID string     `json:"deleted_by_user_id,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`

	Bindings []SpaceChainBinding `json:"bindings,omitempty"`
	Nodes    []SpaceChainNode    `json:"nodes,omitempty"`
}

// Roles of a Space Chain binding. A management key can change the chain and can
// also read and write memory; a memory key can only read and write memory. The
// server decides the role; a request never chooses it.
const (
	SpaceChainRoleManagement = "management"
	SpaceChainRoleMemory     = "memory"
)

type SpaceChainBinding struct {
	ID               string     `json:"id"`
	ChainID          string     `json:"chain_id"`
	Role             string     `json:"role"`
	ChainAPIKey      string     `json:"chain_api_key,omitempty"`
	CreatedByUserID  string     `json:"created_by_user_id,omitempty"`
	Disabled         bool       `json:"disabled"`
	DisabledAt       *time.Time `json:"disabled_at,omitempty"`
	DisabledByUserID string     `json:"disabled_by_user_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

type SpaceChainNode struct {
	ID                       string    `json:"id"`
	ChainID                  string    `json:"chain_id"`
	TenantID                 string    `json:"tenant_id"`
	ExternalSpaceID          string    `json:"external_space_id,omitempty"`
	DisplayName              string    `json:"display_name,omitempty"`
	Position                 int       `json:"position"`
	RoutingPolicyEnabled     bool      `json:"routing_policy_enabled"`
	RoutingPolicyPrompt      string    `json:"routing_policy_prompt,omitempty"`
	RoutingPolicyWebhookOnly bool      `json:"routing_policy_webhook_only"`
	CreatedAt                time.Time `json:"created_at"`
	UpdatedAt                time.Time `json:"updated_at"`
}

// MemoryFilter encapsulates search/list query parameters.
type MemoryFilter struct {
	Query      string
	Tags       []string
	Source     string
	State      string
	MemoryType string
	AgentID    string
	SessionID  string
	AppID      *string
	SortBy     string
	SortDir    string
	Limit      int
	Offset     int
	ScanAll    bool
	MinScore   float64 // minimum cosine similarity for vector results; 0 = use default (0.3); -1 = disabled (return all)
	// CreatedAfter / CreatedBefore bound results to a created_at window
	// (closed interval). nil = unbounded on that side. Currently consumed
	// only by the raw-session search/list path (buildSessionFilterConds);
	// other pools ignore them so normal memory search is unchanged.
	CreatedAfter  *time.Time
	CreatedBefore *time.Time
}

// TenantStatus represents the lifecycle status of a tenant.
type TenantStatus string

const (
	TenantProvisioning TenantStatus = "provisioning"
	TenantActive       TenantStatus = "active"
	TenantSuspended    TenantStatus = "suspended"
	TenantDeleted      TenantStatus = "deleted"
)

// KeyStatus is the normalized API-key validation result exposed to console.
type KeyStatus string

const (
	KeyStatusActive   KeyStatus = "active"
	KeyStatusInactive KeyStatus = "inactive"
)

// Tenant represents a provisioned customer with a dedicated database.
type Tenant struct {
	ID   string `json:"id"`
	Name string `json:"name"`

	// Connection info (never exposed in API responses)
	DBHost     string `json:"-"`
	DBPort     int    `json:"-"`
	DBUser     string `json:"-"`
	DBPassword string `json:"-"`
	DBName     string `json:"-"`
	DBTLS      bool   `json:"-"`

	// Provisioning metadata
	Provider       string     `json:"provider"`
	ClusterID      string     `json:"cluster_id,omitempty"`
	ClaimURL       string     `json:"-"`
	ClaimExpiresAt *time.Time `json:"-"`

	// Lifecycle
	Status        TenantStatus `json:"status"`
	SchemaVersion int          `json:"schema_version"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	DeletedAt     *time.Time   `json:"-"`
}

// DSNForBackend builds a connection string for the specified backend.
// backend must be "postgres", "db9", or "tidb" (MySQL-compatible); empty string panics.
func (t *Tenant) DSNForBackend(backend string) string {
	if backend == "" {
		panic("DSNForBackend: backend must be specified explicitly (\"postgres\", \"db9\", or \"tidb\")")
	}
	switch backend {
	case "postgres", "db9":
		sslmode := "disable"
		if t.DBTLS {
			sslmode = "require"
		}
		return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=%s",
			t.DBUser, t.DBPassword, t.DBHost, t.DBPort, t.DBName, sslmode)
	default:
		// MySQL/TiDB format
		dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true",
			t.DBUser, t.DBPassword, t.DBHost, t.DBPort, t.DBName)
		if t.DBTLS {
			dsn += "&tls=true"
		}
		return dsn
	}
}

// TenantUTM holds marketing attribution params captured at provision time.
// Immutable after creation; one row per tenant.
type TenantUTM struct {
	TenantID  string    `json:"tenant_id"`
	Source    string    `json:"utm_source,omitempty"`
	Medium    string    `json:"utm_medium,omitempty"`
	Campaign  string    `json:"utm_campaign,omitempty"`
	Content   string    `json:"utm_content,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// TenantInfo describes tenant metadata.
type TenantInfo struct {
	TenantID    string       `json:"tenant_id"`
	Name        string       `json:"name"`
	Status      TenantStatus `json:"status"`
	Provider    string       `json:"provider"`
	MemoryCount int          `json:"memory_count"`
	CreatedAt   time.Time    `json:"created_at"`
}

// Session represents a single raw message persisted from a conversation.
// Messages are stored per-ingest-call with content-hash deduplication so
// re-sent overlapping slices (cumulative agent_end hook) produce one row.
type Session struct {
	ID          string      `json:"id"`
	SessionID   string      `json:"session_id,omitempty"`
	AgentID     string      `json:"agent_id,omitempty"`
	AppID       string      `json:"appId,omitempty"`
	Source      string      `json:"source,omitempty"`
	Seq         int         `json:"seq"`
	Role        string      `json:"role"`
	Content     string      `json:"content"`
	ContentType string      `json:"content_type"`
	ContentHash string      `json:"content_hash"`
	Tags        []string    `json:"tags"`
	Embedding   []float32   `json:"-"`
	State       MemoryState `json:"state"`
	CreatedAt   time.Time   `json:"created_at"`
	UpdatedAt   time.Time   `json:"updated_at"`
}

// SessionEdit is a display overlay for a single raw session row. It is a
// current-overlay record (at most one per session row; ID == sessions.id),
// not an audit history: re-editing the same row upserts this one row and
// bumps Version. The sessions table is never modified, so the overlay only
// changes how Session Search renders an already-matched row.
type SessionEdit struct {
	ID              string `json:"id"` // == sessions.id
	AppID           string `json:"appId,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	Seq             int    `json:"seq"`
	AgentID         string `json:"agent_id,omitempty"`
	OriginalContent string `json:"original_content"`
	EditedContent   string `json:"edited_content,omitempty"`
	// EditedContentSet mirrors whether the edited_content column is non-NULL.
	// A row can exist with only a correctness mark and no content override
	// (mark-only row); the overlay replaces rendered content only when this
	// is true.
	EditedContentSet bool     `json:"-"`
	EditedTags       []string `json:"edited_tags,omitempty"`
	// EditedTagsSet distinguishes "tags omitted (leave display tags as-is)"
	// from "tags explicitly set (including [] to clear)". It mirrors whether
	// the edited_tags column is non-NULL; only when true does the overlay
	// replace a row's rendered tags.
	EditedTagsSet bool `json:"-"`
	// Correctness is a human review mark: "correct" or "incorrect"; empty
	// means unmarked. A content edit auto-sets it to "correct".
	Correctness string      `json:"correctness,omitempty"`
	EditedBy    string      `json:"edited_by,omitempty"`
	Reason      string      `json:"reason,omitempty"`
	Version     int         `json:"version"`
	State       MemoryState `json:"state"`
	CreatedAt   time.Time   `json:"created_at"`
	UpdatedAt   time.Time   `json:"updated_at"`
}

// SessionEdit correctness mark values.
const (
	SessionEditCorrect   = "correct"
	SessionEditIncorrect = "incorrect"
)
