package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/webhook"
)

const (
	maxWebhookQueryScopes = 100
	maxWebhookQueryRefLen = 128
	maxWebhookQueryKeyLen = 255
	// Room for 100 scopes at their longest.
	maxWebhookQueryBodyBytes = 128 << 10
	webhookQueryTimeout      = 5 * time.Second

	// Each query uses the control-plane database that also serves authentication.
	webhookQueryConcurrency = 4
	webhookQueryBacklog     = 16
	webhookQueryQueueWait   = 3 * time.Second
)

type webhookQueryRequest struct {
	Scopes []webhookQueryScope `json:"scopes"`
}

// webhookQueryScope asks for the webhooks of one Space or Space Chain. APIKey is
// the Space key, or a management key of the chain named by ChainID.
type webhookQueryScope struct {
	Ref     string `json:"ref"`
	APIKey  string `json:"api_key"`
	ChainID string `json:"chain_id,omitempty"`
}

type webhookQueryResponse struct {
	Results []webhookQueryResult `json:"results"`
}

// webhookQueryResult repeats the ref of the request. Found is false for every
// kind of unusable key, so the answer never says why a key was refused.
type webhookQueryResult struct {
	Ref      string                    `json:"ref"`
	Found    bool                      `json:"found"`
	Webhooks []webhook.EndpointSummary `json:"webhooks"`
}

// readWebhookQueryBody reads the body before the request takes one of the few
// concurrency slots, so slow senders cannot hold them.
func readWebhookQueryBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookQueryBodyBytes))
		if err != nil {
			var sizeErr *http.MaxBytesError
			if errors.As(err, &sizeErr) {
				respondError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			respondError(w, http.StatusBadRequest, "could not read the request body")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// queryWebhooks lists the webhooks of many scopes. Each key gives access to its
// own scope only, as in the single-scope routes. Unlike those routes it reads
// only the control-plane database and never opens a Space database.
func (s *Server) queryWebhooks(w http.ResponseWriter, r *http.Request) {
	if !s.requireWebhookService(w) {
		return
	}
	var req webhookQueryRequest
	if err := decode(r, &req); err != nil {
		s.handleError(r.Context(), w, err)
		return
	}
	if err := validateWebhookQuery(req); err != nil {
		s.handleError(r.Context(), w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), webhookQueryTimeout)
	defer cancel()

	scopes, err := s.resolveWebhookQueryScopes(ctx, req.Scopes)
	if err != nil {
		s.handleError(r.Context(), w, err)
		return
	}
	known := make([]webhook.ScopeRef, 0, len(scopes))
	for _, scope := range scopes {
		if scope.ID != "" {
			known = append(known, scope)
		}
	}
	webhooks, err := s.webhooks.ListEndpointsByScopes(ctx, known)
	if err != nil {
		if errors.Is(err, webhook.ErrTooManyEndpoints) {
			respond(w, http.StatusUnprocessableEntity, map[string]string{
				"error": err.Error(),
				"code":  "too_many_webhooks",
			})
			return
		}
		s.handleError(r.Context(), w, err)
		return
	}

	results := make([]webhookQueryResult, len(req.Scopes))
	for i, item := range req.Scopes {
		results[i] = webhookQueryResult{Ref: item.Ref, Webhooks: []webhook.EndpointSummary{}}
		if scopes[i].ID == "" {
			continue
		}
		results[i].Found = true
		if found := webhooks[scopes[i]]; found != nil {
			results[i].Webhooks = found
		}
	}
	respond(w, http.StatusOK, webhookQueryResponse{Results: results})
}

func validateWebhookQuery(req webhookQueryRequest) error {
	if len(req.Scopes) == 0 || len(req.Scopes) > maxWebhookQueryScopes {
		return &domain.ValidationError{Field: "scopes", Message: "expected 1 to 100 scopes"}
	}
	seen := make(map[string]struct{}, len(req.Scopes))
	for _, scope := range req.Scopes {
		if scope.Ref == "" || len(scope.Ref) > maxWebhookQueryRefLen {
			return &domain.ValidationError{Field: "ref", Message: "required, at most 128 bytes"}
		}
		if _, ok := seen[scope.Ref]; ok {
			return &domain.ValidationError{Field: "ref", Message: "must be unique"}
		}
		seen[scope.Ref] = struct{}{}
		if scope.APIKey == "" || len(scope.APIKey) > maxWebhookQueryKeyLen {
			return &domain.ValidationError{Field: "api_key", Message: "required, at most 255 bytes"}
		}
	}
	return nil
}

// resolveWebhookQueryScopes returns one scope per item. The scope is empty when
// the key is not usable for that item.
func (s *Server) resolveWebhookQueryScopes(ctx context.Context, items []webhookQueryScope) ([]webhook.ScopeRef, error) {
	var spaceKeys, chainKeys []string
	for _, item := range items {
		if strings.HasPrefix(item.APIKey, domain.ChainKeyPrefix) {
			chainKeys = append(chainKeys, item.APIKey)
		} else {
			spaceKeys = append(spaceKeys, item.APIKey)
		}
	}
	var tenantIDs, chainIDs map[string]string
	var err error
	if len(spaceKeys) > 0 {
		if tenantIDs, err = s.tenant.ResolveActiveSpaceKeys(ctx, spaceKeys); err != nil {
			return nil, err
		}
	}
	if len(chainKeys) > 0 && s.chains != nil {
		if chainIDs, err = s.chains.ResolveManagementKeys(ctx, chainKeys); err != nil {
			return nil, err
		}
	}

	scopes := make([]webhook.ScopeRef, len(items))
	for i, item := range items {
		if strings.HasPrefix(item.APIKey, domain.ChainKeyPrefix) {
			if id := chainIDs[item.APIKey]; id != "" && id == item.ChainID {
				scopes[i] = webhook.ScopeRef{Type: webhook.ScopeChain, ID: id}
			}
			continue
		}
		if id := tenantIDs[item.APIKey]; id != "" && item.ChainID == "" {
			scopes[i] = webhook.ScopeRef{Type: webhook.ScopeTenant, ID: id}
		}
	}
	return scopes, nil
}
