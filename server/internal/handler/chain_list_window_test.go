package handler

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/service"
)

const chainWindowRecallQuery = "q=what%20timezone%20does%20Bosn%20use"

func newChainWindowTestServer() (*Server, *testMemoryRepo) {
	now := time.Now()
	memRepo := &testMemoryRepo{keywordSearchResults: []domain.Memory{{
		ID: "m1", Content: "Bosn's timezone is Asia/Shanghai.", MemoryType: domain.TypeInsight,
		State: domain.StateActive, CreatedAt: now, UpdatedAt: now,
	}}}
	return newTestServer(memRepo, &testSessionRepo{}), memRepo
}

func TestListMemories_ChainRejectsOversizedWindowBeforeAnyRead(t *testing.T) {
	paths := map[string]string{
		"keyword":           "q=timezone&search_mode=keyword&memory_type=insight",
		"keyword all types": "q=timezone&search_mode=keyword",
		"single pool":       chainWindowRecallQuery + "&memory_type=insight",
		"default recall":    chainWindowRecallQuery,
		"scan all":          chainWindowRecallQuery + "&scanAll=true",
		"plain list":        "memory_type=insight",
	}
	// limit=10, so 99991 is the first offset past the cap.
	offsets := []int{maxChainListWindow - 9, 100_000_000_000, math.MaxInt}
	for name, query := range paths {
		for _, offset := range offsets {
			t.Run(fmt.Sprintf("%s/%d", name, offset), func(t *testing.T) {
				srv, memRepo := newChainWindowTestServer()
				rr := httptest.NewRecorder()
				srv.listMemories(rr, makeChainRequestWithNodes(t, http.MethodGet, fmt.Sprintf("/memories?%s&limit=10&offset=%d", query, offset), nil, 2))
				if rr.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400: %s", rr.Code, rr.Body.String())
				}
				if memRepo.lastKeywordLimit != 0 {
					t.Fatal("a rejected request must not read any node")
				}
			})
		}
	}
}

func TestListMemories_ChainAcceptsWindowAtTheCap(t *testing.T) {
	for _, query := range []string{"q=timezone&search_mode=keyword&memory_type=insight", chainWindowRecallQuery + "&memory_type=insight"} {
		for _, tc := range []struct{ offset, want int }{{0, 1}, {maxChainListWindow - 10, 0}} {
			srv, _ := newChainWindowTestServer()
			rr := httptest.NewRecorder()
			srv.listMemories(rr, makeChainRequest(t, http.MethodGet, fmt.Sprintf("/memories?%s&limit=10&offset=%d", query, tc.offset), nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("%s offset=%d: status = %d: %s", query, tc.offset, rr.Code, rr.Body.String())
			}
			var resp listResponse
			if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(resp.Memories) != tc.want {
				t.Fatalf("%s offset=%d: memories = %d, want %d", query, tc.offset, len(resp.Memories), tc.want)
			}
		}
	}
}

func TestListMemories_SingleSpaceLargeOffsetIsUnaffectedByChainCap(t *testing.T) {
	srv, _ := newChainWindowTestServer()
	rr := httptest.NewRecorder()
	srv.listMemories(rr, makeRequest(t, http.MethodGet, "/memories?q=timezone&search_mode=keyword&memory_type=insight&limit=10&offset=100000000000", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

// Bypasses the window check: selection must stay cheap for any budget.
func TestRecallSelectionDoesNotAllocateFromBudget(t *testing.T) {
	const hugeBudget = 1_000_000_000_000
	confidence := 90
	candidates := []service.RecallCandidate{{
		Memory:     domain.Memory{ID: "m1", Content: "Bosn's timezone is Asia/Shanghai.", Confidence: &confidence},
		SourcePool: service.RecallSourceInsight,
	}}
	profile := buildRecallQueryProfile("what timezone does Bosn use")
	selectors := map[string]func() []domain.Memory{
		"top": func() []domain.Memory {
			got, _ := selectTopRecallCandidates(profile.shape, hugeBudget, 0, false, candidates, nil)
			return got
		},
		"balanced": func() []domain.Memory {
			got, _, _ := selectBalancedRecallCandidates(profile, hugeBudget, candidates, nil)
			return got
		},
		"enumeration": func() []domain.Memory {
			got, _, _ := selectEnumerationRecallCandidates(profile, hugeBudget, candidates, nil)
			return got
		},
		"spanish overview": func() []domain.Memory {
			got, _, _ := selectSpanishOverviewCandidates(profile, hugeBudget, candidates, nil)
			return got
		},
	}
	for name, run := range selectors {
		t.Run(name, func(t *testing.T) {
			if got := run(); len(got) != 1 {
				t.Fatalf("selected = %d, want 1", len(got))
			}
		})
	}
}
