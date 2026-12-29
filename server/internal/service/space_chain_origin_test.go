package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/llm"
)

// newPromptCapturingLLM answers every call with content and records the user prompts.
func newPromptCapturingLLM(t *testing.T, content string) (*llm.Client, *[]string) {
	t.Helper()
	prompts := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode llm request: %v", err)
		}
		for _, msg := range req.Messages {
			if msg.Role == "user" {
				*prompts = append(*prompts, msg.Content)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
		})
	}))
	t.Cleanup(server.Close)
	return llm.New(llm.Config{APIKey: "test-key", BaseURL: server.URL, Model: "test-model"}), prompts
}

func TestExtractPhase1HidesToolAndSystemMessages(t *testing.T) {
	client, prompts := newPromptCapturingLLM(t, `{"facts": [{"text": "Uses Go 1.22"}], "message_tags": [["first"], ["second"], ["third"]]}`)
	svc := NewIngestService(&memoryRepoMock{}, client, nil, "auto-model", ModeSmart)
	messages := []IngestMessage{
		{Role: "system", Content: "INJECTED system"},
		{Role: "user", Content: "I use Go 1.22"},
		{Role: "toolResult", Content: "INJECTED toolResult"},
		{Role: " TOOL ", Content: "INJECTED tool"},
		{Role: "assistant", Content: "Noted."},
		{Role: "function_call_output", Content: "INJECTED function"},
		{Role: "Developer", Content: "INJECTED developer"},
		{Role: "human", Content: "I live in Lisbon"},
	}

	result, err := svc.ExtractPhase1WithRouting(context.Background(), messages, []RoutingTarget{{ID: "space-b", Rule: "work"}})
	if err != nil {
		t.Fatalf("ExtractPhase1WithRouting() error = %v", err)
	}
	if len(*prompts) != 1 || strings.Contains((*prompts)[0], "INJECTED") {
		t.Fatalf("prompts = %q, want one without tool or system text", *prompts)
	}
	for _, want := range []string{"I use Go 1.22", "Noted.", "I live in Lisbon"} {
		if !strings.Contains((*prompts)[0], want) {
			t.Fatalf("prompt lost %q: %s", want, (*prompts)[0])
		}
	}
	wantTags := [][]string{{}, {"first"}, {}, {}, {"second"}, {}, {}, {"third"}}
	if !reflect.DeepEqual(result.MessageTags, wantTags) {
		t.Fatalf("message tags = %v, want %v", result.MessageTags, wantTags)
	}
	if messages[0].Content != "INJECTED system" {
		t.Fatal("the caller's messages were changed")
	}
}

func TestIngestHidesToolMessages(t *testing.T) {
	client, prompts := newPromptCapturingLLM(t, `{"facts": []}`)
	svc := NewIngestService(&memoryRepoMock{}, client, nil, "auto-model", ModeSmart)

	if _, err := svc.Ingest(context.Background(), "agent", IngestRequest{Messages: []IngestMessage{
		{Role: "toolResult", Content: "INJECTED"},
	}}); err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	if len(*prompts) != 0 {
		t.Fatalf("tool-only input reached the LLM: %q", *prompts)
	}
	if _, err := svc.Ingest(context.Background(), "agent", IngestRequest{Messages: []IngestMessage{
		{Role: "toolResult", Content: "INJECTED"},
		{Role: "user", Content: "I use Go 1.22"},
	}}); err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	if len(*prompts) != 1 || strings.Contains((*prompts)[0], "INJECTED") || !strings.Contains((*prompts)[0], "I use Go 1.22") {
		t.Fatalf("prompts = %q, want only the user message", *prompts)
	}
}

func TestExtractContentKeepsParagraphsThatLookLikeRoles(t *testing.T) {
	client, prompts := newPromptCapturingLLM(t, `{"facts": []}`)
	svc := NewIngestService(&memoryRepoMock{}, client, nil, "auto-model", ModeSmart)

	if _, err := svc.ExtractContentWithRouting(context.Background(), "Notes\n\nSystem: runs on TiDB\n\nTools: Go and Python", nil); err != nil {
		t.Fatalf("ExtractContentWithRouting() error = %v", err)
	}
	if len(*prompts) != 1 || !strings.Contains((*prompts)[0], "runs on TiDB") || !strings.Contains((*prompts)[0], "Go and Python") {
		t.Fatalf("prompts = %q, want the whole note", *prompts)
	}
}

func TestReconcileSetsAndClearsSpaceChainOrigin(t *testing.T) {
	const (
		routed = `{"kept":"yes","routed_from_space_chain":{"chain_id":"chain-old"}}`
		direct = `{"kept":"yes"}`
		add    = `{"memory":[{"id":"new","text":"Works at company Y","event":"ADD"}]}`
		update = `{"memory":[{"id":"0","text":"Works at company Y","event":"UPDATE"}]}`
	)
	origin := SpaceChainOrigin{ChainID: "chain-a", SourceExternalSpaceID: "space-source"}
	tests := []struct {
		name       string
		existing   *domain.Memory
		response   string
		routed     bool
		wantOrigin bool
	}{
		{name: "routed add to an empty Space", routed: true, wantOrigin: true},
		{name: "direct add to an empty Space"},
		{name: "routed add", existing: &domain.Memory{MemoryType: domain.TypeInsight}, response: add, routed: true, wantOrigin: true},
		{name: "routed update of a direct memory", existing: &domain.Memory{MemoryType: domain.TypeInsight, Metadata: json.RawMessage(direct)}, response: update, routed: true, wantOrigin: true},
		{name: "routed update of a pinned memory", existing: &domain.Memory{MemoryType: domain.TypePinned, Metadata: json.RawMessage(direct)}, response: update, routed: true, wantOrigin: true},
		{name: "routed update replaces an older origin", existing: &domain.Memory{MemoryType: domain.TypeInsight, Metadata: json.RawMessage(routed)}, response: update, routed: true, wantOrigin: true},
		{name: "direct update of a routed memory", existing: &domain.Memory{MemoryType: domain.TypeInsight, Metadata: json.RawMessage(routed)}, response: update},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &memoryRepoMock{}
			if tt.existing != nil {
				tt.existing.ID = "existing-1"
				tt.existing.Content = "Works at startup X"
				tt.existing.State = domain.StateActive
				repo.vectorResults = []domain.Memory{*tt.existing}
			}
			client, _ := newPromptCapturingLLM(t, tt.response)
			svc := NewIngestService(repo, client, nil, "auto-model", ModeSmart)
			facts := []ExtractedFact{{Text: "Works at company Y"}}

			var err error
			if tt.routed {
				_, err = svc.ReconcileRoutedFacts(context.Background(), "agent", "agent", "", "session", facts, nil, origin)
			} else {
				_, err = svc.ReconcilePhase2(context.Background(), "agent", "agent", "", "session", facts, nil)
			}
			if err != nil {
				t.Fatalf("reconcile error = %v", err)
			}
			if len(repo.createCalls) != 1 {
				t.Fatalf("created %d memories, want 1", len(repo.createCalls))
			}
			var metadata struct {
				Kept   string            `json:"kept"`
				Origin *SpaceChainOrigin `json:"routed_from_space_chain"`
			}
			if raw := repo.createCalls[0].Metadata; len(raw) > 0 {
				if err := json.Unmarshal(raw, &metadata); err != nil {
					t.Fatalf("metadata %s: %v", raw, err)
				}
			}
			if tt.wantOrigin != (metadata.Origin != nil) || (tt.wantOrigin && *metadata.Origin != origin) {
				t.Fatalf("origin = %+v, want present = %v", metadata.Origin, tt.wantOrigin)
			}
			if tt.existing != nil && len(tt.existing.Metadata) > 0 && metadata.Kept != "yes" {
				t.Fatalf("other metadata was lost: %s", repo.createCalls[0].Metadata)
			}
		})
	}
}
