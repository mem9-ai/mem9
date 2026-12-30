package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/embed"
	"github.com/qiffang/mnemos/server/internal/llm"
	"github.com/qiffang/mnemos/server/internal/metrics"
	"github.com/qiffang/mnemos/server/internal/repository"
)

// IngestMode controls which pipeline stages run.
type IngestMode string

const (
	ModeSmart IngestMode = "smart" // Extract + Reconcile
	ModeRaw   IngestMode = "raw"   // Store as-is (no LLM)
)

const (
	maxExtractionConversationRunes = 1000000
	factTypeQueryIntent            = "query_intent"
	factTypeRawFallback            = "raw_fallback"
	factTypeTransientStatus        = "transient_status"
	factTypeEphemeralIntent        = "ephemeral_intent"
	factTypeActivityLog            = "activity_log"
	factTypeOperationalLog         = "operational_log"
	rawFallbackTag                 = "raw-fallback"
)

var formattedConversationMessageRE = regexp.MustCompile(`(?:^|\n\n)([A-Za-z][A-Za-z0-9_-]*): `)

const (
	ingestFactFilterSourceLLMFactType = "llm_fact_type"
	ingestFactFilterSourceServerGuard = "server_guard"
)

var (
	ephemeralIntentRE        = regexp.MustCompile(`(?i)^(?:(?:the\s+)?user\s+)?(?:is\s+)?(?:wants?|needs?|plans?|intends?|considering|thinking about|will|might|may|should|trying)\s+(?:to\s+)?(?:(?:eat|eating|consume|consuming|work out|working out|exercise|exercising)\b|(?:have|having)\s+(?:breakfast|lunch|dinner|a meal|a snack|protein powder|creatine)\b)`)
	shortTimeCueRE           = regexp.MustCompile(`(?i)\b(?:now|currently|today|tonight|tomorrow|yesterday|right now|this morning|this afternoon|this evening|last night|day before yesterday)\b`)
	currentTimeCueRE         = regexp.MustCompile(`(?i)\b(?:now|currently|today|right now|this morning|this afternoon|this evening)\b`)
	activityLogRE            = regexp.MustCompile(`(?i)\b(?:weight|protein powder|creatine|workout|fitness session|breakfast|lunch|dinner|meal|snack|sleep|slept|hunger|hungry|activity|cosmetic procedure|botulinum|filler)\b`)
	quantifiedHealthLogRE    = regexp.MustCompile(`(?i)\b\d+(?:\.\d+)?\s*(?:kg|lbs?|pounds?|bpm|kcal|calories?)\b`)
	explicitActivityLogRE    = regexp.MustCompile(`(?i)^(?:(?:the\s+)?user\s+)?(?:recorded|logged|weighed)\b`)
	subjectlessActivityLogRE = regexp.MustCompile(`(?i)^(?:ate|had|drank|consumed|woke up|stayed up|resting)\b`)
	subjectlessSleepLogRE    = regexp.MustCompile(`(?i)^slept\s+(?:\d+(?:\.\d+)?\s*(?:hours?|hrs?|minutes?)|well|poorly|badly)\b`)
	userActivityLogRE        = regexp.MustCompile(`(?i)^(?:the\s+)?user\b.*\b(?:ate|had|drank|consumed)\b`)
	namedCompanionRE         = regexp.MustCompile(`\bwith\s+[A-Z][\p{L}\p{M}'-]*\b`)
	activityNarrativeCueRE   = regexp.MustCompile(`(?i)\bwith\b|(?:和|跟|与).{1,40}(?:一起|见面|吃|喝)`)
	socialNarrativeCueRE     = regexp.MustCompile(`(?i)\bwith\s+(?:(?:my|his|her|their|our|your|the|a|an)\s+)?(?:friend|friends|family|partner|wife|husband|mother|father|mom|dad|colleague|coworker|team)\b|(?:和|跟|与).{1,40}(?:一起|见面|吃|喝)`)
	operationalLogRE         = regexp.MustCompile(`(?i)\b(?:temporary workspace|temporary table|temporary monitoring|planning-only turn|reported tracking event error|received service error|selected model is at capacity|(?:assistant|system) (?:eta is|eta tomorrow|is due tomorrow|requires confirmation today)|(?:import|upload) task (?:started|completed|failed|queued|running)|debug(?:ging)? (?:log|trace|session|command|output|run|task)|smoke test (?:passed|failed|completed)|functioning correctly (?:now|today))\b`)
	oneTimeIntentRE          = regexp.MustCompile(`(?i)\buser\s+wants?\s+to\s+(?:(?:restart|restore)\s+(?:a\s+)?(?:task|conversation|session|workflow|working condition)|(?:remove|pin)\s+(?:a\s+)?(?:memory|fact|insight)|send\s+(?:a\s+)?handoff|(?:record|log)\s+(?:a\s+)?(?:meal|weight|workout|sleep|activity)|(?:create|set up)\s+(?:temporary\s+)?(?:monitoring|alert|reminder))\b`)
	transientStatusRE        = regexp.MustCompile(`(?i)^(?:(?:the\s+)?user\s+)?(?:is|am|are)\s+(?:currently\s+)?(?:working out|resting|hungry|using voice input)\b|^(?:now|right now|currently)\b.*\b(?:working out|resting|hungry|using voice input)\b`)
	chineseEphemeralIntentRE = regexp.MustCompile(`^(?:用户)?(?:想|想要|准备|打算|考虑)(?:(?:去|要)?(?:重启|恢复)(?:任务|会话|工作流)|(?:记录|删除|移除|置顶)(?:记忆|事实|洞察|饮食|体重|训练|睡眠|活动)|发送(?:交接|handoff)|(?:创建|设置)(?:临时)?(?:监控|提醒)|(?:今晚|今天|现在)?(?:吃|喝|服用|健身|训练|锻炼))`)
	chineseTransientStatusRE = regexp.MustCompile(`^(?:用户)?(?:现在|当前|正在)(?:健身|锻炼|休息|挨饿|使用语音输入)`)
	chineseActivityLogRE     = regexp.MustCompile(`^(?:用户)?(?:记录了?|打卡了?|称重|记下了?)(?:体重|饮食|早餐|午餐|晚餐|训练|锻炼|睡眠|活动)`)
	chineseOperationalLogRE  = regexp.MustCompile(`(?:临时工作区|临时表|临时监控|(?:导入|上传)任务(?:已)?(?:开始|完成|失败|排队|运行中)|调试(?:日志|跟踪|会话|命令|输出|任务)|冒烟测试(?:通过|失败|完成)|模型容量已满)`)
)

// IngestRequest is the input for the ingest pipeline.
type IngestRequest struct {
	Messages           []IngestMessage     `json:"messages"`
	SessionID          string              `json:"session_id"`
	AgentID            string              `json:"agent_id"`
	AppID              string              `json:"appId,omitempty"`
	Mode               IngestMode          `json:"mode"`
	DisableSessionSave bool                `json:"disableSessionSave,omitempty"`
	Metadata           json.RawMessage     `json:"metadata,omitempty"`
	ExternalProvenance *ExternalProvenance `json:"-"`
	// RawMemoryID, if set, is the ID of the memory that raw mode stores. Ingesting
	// the same request again then stores it only once.
	RawMemoryID string `json:"-"`
}

// IngestMessage represents a single conversation message.
type IngestMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Seq     *int   `json:"seq,omitempty"`
}

// IngestResult is the output of the ingest pipeline.
type IngestResult struct {
	Status          string         `json:"status"`           // complete | partial | failed
	MemoriesChanged int            `json:"memories_changed"` // count of ADD + UPDATE actions executed
	InsightIDs      []string       `json:"insight_ids,omitempty"`
	Changes         []MemoryChange `json:"changes,omitempty"`
	Warnings        int            `json:"warnings,omitempty"` // steps that failed, each logged with its error
	Error           string         `json:"error,omitempty"`
}

// NothingApplied reports that a step failed before any memory changed, so the same
// input can be ingested again.
func (r *IngestResult) NothingApplied() bool {
	return len(r.Changes) == 0 && (r.Status == "failed" || r.Warnings > 0)
}

const (
	MemoryChangeAdd    = "add"
	MemoryChangeUpdate = "update"
	MemoryChangeDelete = "delete"
)

type MemoryChange struct {
	Type        string `json:"type"`
	MemoryID    string `json:"memory_id,omitempty"`
	OldMemoryID string `json:"old_memory_id,omitempty"`
}

// IngestService orchestrates the two-phase smart memory pipeline.
type IngestService struct {
	memories              repository.MemoryRepo
	llm                   *llm.Client
	embedder              *embed.Embedder
	autoModel             string
	mode                  IngestMode
	includeAssistantFacts bool
}

// IngestOption configures smart ingest behavior.
type IngestOption func(*IngestService)

// WithAssistantFactExtraction includes assistant turns as eligible fact sources.
// User turns remain eligible in both modes; system and tool turns never are.
func WithAssistantFactExtraction(enabled bool) IngestOption {
	return func(service *IngestService) {
		service.includeAssistantFacts = enabled
	}
}

// NewIngestService creates a new IngestService.
func NewIngestService(
	memories repository.MemoryRepo,
	llmClient *llm.Client,
	embedder *embed.Embedder,
	autoModel string,
	defaultMode IngestMode,
	options ...IngestOption,
) *IngestService {
	if defaultMode == "" {
		defaultMode = ModeSmart
	}
	service := &IngestService{
		memories:  memories,
		llm:       llmClient,
		embedder:  embedder,
		autoModel: autoModel,
		mode:      defaultMode,
	}
	for _, option := range options {
		if option != nil {
			option(service)
		}
	}
	return service
}

// Ingest runs the pipeline: extract facts from conversation, reconcile with existing memories.
func (s *IngestService) Ingest(ctx context.Context, agentName string, req IngestRequest) (*IngestResult, error) {
	slog.Info("ingest pipeline started", "agent", agentName, "agent_id", req.AgentID, "session_id", req.SessionID, "messages", len(req.Messages), "mode", req.Mode)
	if len(req.Messages) == 0 {
		return nil, &domain.ValidationError{Field: "messages", Message: "required"}
	}

	mode := req.Mode
	if mode == "" {
		mode = s.mode
	}

	// Validate mode.
	if mode != ModeSmart && mode != ModeRaw {
		return nil, &domain.ValidationError{Field: "mode", Message: fmt.Sprintf("unsupported mode %q", mode)}
	}
	// Strip plugin-injected context before any storage path.
	req.Messages = stripInjectedContext(req.Messages)

	// For raw mode or no LLM, skip smart pipeline and store conversation directly.
	if mode == ModeRaw || s.llm == nil {
		return s.ingestRaw(ctx, agentName, req)
	}

	// Format conversation for LLM.
	input := prepareExtractionInputWithPolicy(blankToolMessages(req.Messages), maxExtractionConversationRunes, s.includeAssistantFacts)
	if input.formatted == "" {
		return &IngestResult{Status: "complete"}, nil
	}

	changes, warnings, err := s.extractPreparedAndReconcile(ctx, agentName, req.AgentID, req.AppID, req.SessionID, input, req.ExternalProvenance)
	if err != nil {
		slog.Error("insight extraction failed", "err", err)
		return &IngestResult{Status: "failed", Warnings: warnings}, nil
	}
	insightIDs := insightIDsFromChanges(changes)

	status := "complete"
	if warnings > 0 && len(insightIDs) == 0 {
		status = "partial"
	}

	return &IngestResult{
		Status:          status,
		MemoriesChanged: len(insightIDs),
		InsightIDs:      insightIDs,
		Changes:         changes,
		Warnings:        warnings,
	}, nil
}

// HasLLM returns true if an LLM client is configured for smart processing.
func (s *IngestService) HasLLM() bool {
	return s.llm != nil
}

// Phase1Result holds the output of ExtractPhase1.
type Phase1Result struct {
	Facts       []ExtractedFact // atomic facts extracted from eligible source messages, each with LLM-assigned tags
	MessageTags [][]string      // per-message tags parallel to input messages; missing entries = []
}

// ExtractedFact holds a single atomic fact and the tags the LLM assigned to it.
type ExtractedFact struct {
	Text         string               `json:"text"`
	Tags         []string             `json:"tags,omitempty"`
	FactType     string               `json:"fact_type,omitempty"` // "fact" plus non-durable fallback classifications; omitted = "fact"
	RouteTargets []string             `json:"route_targets,omitempty"`
	SourceSeqs   []int                `json:"source_seqs,omitempty"`
	SourceTurns  []sourceTurnMetadata `json:"source_turns,omitempty"`
	Temporal     *TemporalMetadata    `json:"-"`
}

type RoutingTarget struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Rule string `json:"rule"`
}

// filterLongTermFacts removes extracted facts that are not suitable for long-term
// insight memory. The raw session turn can still be stored separately; this gate
// prevents transient state, one-off intent, activity logs, and operational logs
// from entering reconciliation, active insight memory, or Space Chain routing.
func filterLongTermFacts(facts []ExtractedFact) []ExtractedFact {
	out := facts[:0]
	for _, f := range facts {
		reason, source := longTermFactDropReason(f)
		if reason != "" {
			metrics.IngestFactsFilteredTotal.WithLabelValues(reason, source).Inc()
			slog.Debug("dropping non-long-term fact", "reason", reason, "source", source, "len", len(f.Text))
			continue
		}
		out = append(out, f)
	}
	return out
}

// dropQueryIntentFacts is kept for older tests and call sites. It now delegates
// to the full long-term fact gate.
func dropQueryIntentFacts(facts []ExtractedFact) []ExtractedFact {
	return filterLongTermFacts(facts)
}

func longTermFactDropReason(f ExtractedFact) (string, string) {
	switch strings.ToLower(strings.TrimSpace(f.FactType)) {
	case factTypeQueryIntent,
		factTypeTransientStatus,
		factTypeEphemeralIntent,
		factTypeActivityLog,
		factTypeOperationalLog:
		return strings.ToLower(strings.TrimSpace(f.FactType)), ingestFactFilterSourceLLMFactType
	case "", "fact", factTypeRawFallback:
		// Continue to server-side guardrails.
	default:
		// Unknown fact_type values are treated as fact for compatibility with
		// older or experimental extractors, then passed through deterministic
		// guardrails.
	}

	if reason := serverGuardDropReason(f.Text); reason != "" {
		return reason, ingestFactFilterSourceServerGuard
	}
	return "", ""
}

func serverGuardDropReason(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}

	switch {
	case oneTimeIntentRE.MatchString(text), chineseEphemeralIntentRE.MatchString(text):
		return factTypeEphemeralIntent
	case ephemeralIntentRE.MatchString(text) && shortTimeCueRE.MatchString(text) && !hasSocialNarrativeCue(text):
		return factTypeEphemeralIntent
	case currentTimeCueRE.MatchString(text) && transientStatusRE.MatchString(text), chineseTransientStatusRE.MatchString(text):
		return factTypeTransientStatus
	case isActivityLogText(text), chineseActivityLogRE.MatchString(text):
		return factTypeActivityLog
	case operationalLogRE.MatchString(text), chineseOperationalLogRE.MatchString(text):
		return factTypeOperationalLog
	default:
		return ""
	}
}

func isActivityLogText(text string) bool {
	if explicitActivityLogRE.MatchString(text) &&
		(activityLogRE.MatchString(text) || quantifiedHealthLogRE.MatchString(text)) {
		return true
	}
	if activityNarrativeCueRE.MatchString(text) {
		return false
	}
	if subjectlessSleepLogRE.MatchString(text) {
		return true
	}
	return activityLogRE.MatchString(text) &&
		(subjectlessActivityLogRE.MatchString(text) || userActivityLogRE.MatchString(text))
}

func hasSocialNarrativeCue(text string) bool {
	return namedCompanionRE.MatchString(text) || socialNarrativeCueRE.MatchString(text)
}

type preparedExtractionInput struct {
	messages              []IngestMessage
	originalIndices       []int
	formatted             string
	includeAssistantFacts bool
	visibleSourceSeqs     map[int]bool
}

func prepareExtractionInput(messages []IngestMessage, maxConversationRunes int) preparedExtractionInput {
	return prepareExtractionInputWithPolicy(messages, maxConversationRunes, false)
}

func prepareExtractionInputWithPolicy(messages []IngestMessage, maxConversationRunes int, includeAssistantFacts bool) preparedExtractionInput {
	input := preparedExtractionInput{includeAssistantFacts: includeAssistantFacts}
	for idx, msg := range messages {
		content := strings.TrimSpace(msg.Content)
		if content == "" {
			continue
		}
		input.messages = append(input.messages, IngestMessage{
			Role:    strings.TrimSpace(msg.Role),
			Content: content,
			Seq:     msg.Seq,
		})
		input.originalIndices = append(input.originalIndices, idx)
	}
	if len(input.messages) == 0 {
		return input
	}
	input.formatted, input.visibleSourceSeqs = formatExtractionConversation(input.messages, maxConversationRunes)
	return input
}

func prepareExtractionInputFromConversation(conversation string, maxConversationRunes int) preparedExtractionInput {
	return prepareExtractionInputFromConversationWithPolicy(conversation, maxConversationRunes, false)
}

func prepareExtractionInputFromConversationWithPolicy(conversation string, maxConversationRunes int, includeAssistantFacts bool) preparedExtractionInput {
	return prepareExtractionInputWithPolicy(parseConversationMessages(conversation), maxConversationRunes, includeAssistantFacts)
}

// blankToolMessages empties tool and system messages, so extraction skips them
// and the positions of the other messages stay the same. They can hold text from
// anywhere and are never a fact source, so the LLM must not see them. Use it only
// on messages whose roles the caller set: roles that parseConversationMessages
// guesses from plain text can be ordinary words such as "System:" in a note.
func blankToolMessages(messages []IngestMessage) []IngestMessage {
	out := make([]IngestMessage, len(messages))
	for i, msg := range messages {
		if isToolOrSystemRole(msg.Role) {
			msg.Content = ""
		}
		out[i] = msg
	}
	return out
}

// isToolOrSystemRole also matches spellings such as "toolResult" and
// "function_call_output". Other unknown roles stay in the conversation, because
// clients may name the user or assistant differently.
func isToolOrSystemRole(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	return role == "system" || role == "developer" ||
		strings.HasPrefix(role, "tool") || strings.HasPrefix(role, "function")
}

func factSourceRoleAllowed(role string, includeAssistantFacts bool) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "user":
		return true
	case "assistant":
		return includeAssistantFacts
	default:
		return false
	}
}

func parseConversationMessages(conversation string) []IngestMessage {
	conversation = strings.TrimSpace(conversation)
	if conversation == "" {
		return nil
	}
	matches := formattedConversationMessageRE.FindAllStringSubmatchIndex(conversation, -1)
	if len(matches) == 0 {
		return []IngestMessage{{Role: "user", Content: conversation}}
	}
	messages := make([]IngestMessage, 0, len(matches))
	for i, match := range matches {
		roleStart, roleEnd := match[2], match[3]
		contentStart := match[1]
		contentEnd := len(conversation)
		if i+1 < len(matches) {
			contentEnd = matches[i+1][0]
		}
		content := strings.TrimSpace(conversation[contentStart:contentEnd])
		if content == "" {
			continue
		}
		messages = append(messages, IngestMessage{
			Role:    strings.ToLower(conversation[roleStart:roleEnd]),
			Content: content,
		})
	}
	if len(messages) == 0 {
		return []IngestMessage{{Role: "user", Content: conversation}}
	}
	return messages
}

func finalizeExtractedFacts(input preparedExtractionInput, parsed []ExtractedFact, emptyReason string) []ExtractedFact {
	facts := filterLongTermFacts(parsed)
	if len(facts) > 0 {
		return normalizeTemporalFacts(input, annotateFactsWithSourceSeqs(input, facts))
	}
	reason := emptyReason
	if len(parsed) > 0 {
		reason = "filtered_only"
	}
	slog.Info("no facts extracted", "reason", reason)
	return nil
}

func normalizeMessageTags(tags [][]string, messageCount int) [][]string {
	out := make([][]string, messageCount)
	for i := range out {
		if i < len(tags) && tags[i] != nil {
			out[i] = tags[i]
		} else {
			out[i] = []string{}
		}
	}
	return out
}

func expandMessageTags(cleanedTags [][]string, input preparedExtractionInput, originalCount int) [][]string {
	out := make([][]string, originalCount)
	for i := range out {
		out[i] = []string{}
	}
	for cleanedIdx, originalIdx := range input.originalIndices {
		if originalIdx < 0 || originalIdx >= originalCount {
			continue
		}
		if cleanedIdx < len(cleanedTags) && cleanedTags[cleanedIdx] != nil {
			out[originalIdx] = cleanedTags[cleanedIdx]
		}
	}
	return out
}

func projectReconcileFactText(fact ExtractedFact) string {
	return ProjectTemporalFactText(fact.Text, fact.Temporal)
}

func routingPromptSection(targets []RoutingTarget) string {
	cleaned := make([]RoutingTarget, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		target.ID = strings.TrimSpace(target.ID)
		target.Name = strings.TrimSpace(target.Name)
		target.Rule = strings.TrimSpace(target.Rule)
		if target.ID == "" || target.Rule == "" {
			continue
		}
		if _, ok := seen[target.ID]; ok {
			continue
		}
		seen[target.ID] = struct{}{}
		cleaned = append(cleaned, target)
	}
	if len(cleaned) == 0 {
		return ""
	}
	targetsJSON, _ := json.MarshalIndent(cleaned, "", "  ")
	return fmt.Sprintf(`

## Rules — Space Chain routing

Some target Spaces in the current Space Chain have knowledge extraction policies.
After extracting facts, you must classify every extracted fact for routing.
For each extracted fact, evaluate every allowed target rule independently and decide whether
the fact should also be routed to zero, one, or multiple target Spaces.

Rules:
1. Only classify extracted facts. Do not create extra facts for routing.
2. A fact may match multiple target policies.
3. Use only target IDs listed in "Allowed routing targets".
4. Never route to the source Space or the first node of the Space Chain.
5. If no target policy matches, omit "route_targets" or return an empty array.
6. "route_targets" is control metadata. Do not put routing target IDs into "tags".
7. Judge routing semantically using both the extracted fact and the source message it came from.
8. Semantic matches count even when the fact was rewritten, shortened, split, or translated during extraction.
9. Treat each "rule" as a natural-language judgement prompt, not as a tag or exact keyword list.
10. Entity names, product names, project names, organization names, and acronyms mentioned in a rule are strong routing signals.
11. A short rule such as "和mem9有关" means route facts about, mentioning, or clearly related to mem9.
12. A short rule such as "和PingCAP有关" means route facts about, mentioning, or clearly related to PingCAP.
13. If a fact explicitly mentions a name or acronym from a rule, route it unless another part of the rule excludes it.
14. If unsure, do not route.
15. Preserve the original fact text and language.

Allowed routing targets:
%s

When routing applies, include "route_targets" on the fact object:
{"text": "fact one", "tags": ["tag1"], "fact_type": "fact", "route_targets": ["target_space_id"]}

This extends the surrounding output schema only by adding optional "route_targets" to fact objects.
If the surrounding output schema includes "message_tags", keep returning it unchanged.`, string(targetsJSON))
}

func factExtractionSourceRule(includeAssistantFacts bool) string {
	if !includeAssistantFacts {
		return "1. Extract facts ONLY from the user's messages. Ignore assistant, system, and tool messages entirely."
	}
	return `1. Extract durable facts from both user and assistant messages. Ignore system and tool messages entirely.
   Assistant messages are eligible only for concrete, durable assertions about the user's world,
   ongoing projects, systems, decisions, or confirmed outcomes.
   Do not extract assistant speculation, proposals, generic advice, questions, acknowledgements,
   or self-referential chatter. Never infer personal facts about the user from an assistant statement alone.`
}

func normalizeReconciledTemporalContent(content string, facts []ExtractedFact) (string, *TemporalMetadata) {
	return normalizeReconciledTemporalContentAt(content, facts, time.Now())
}

// ExtractPhase1 runs fact extraction and per-message tagging in a single LLM call.
// Returns an empty Phase1Result (no error) when LLM is nil or messages are empty.
func (s *IngestService) ExtractPhase1(ctx context.Context, messages []IngestMessage) (*Phase1Result, error) {
	return s.ExtractPhase1WithRouting(ctx, messages, nil)
}

func (s *IngestService) ExtractPhase1WithRouting(ctx context.Context, messages []IngestMessage, routingTargets []RoutingTarget) (*Phase1Result, error) {
	if s.llm == nil || len(messages) == 0 {
		return &Phase1Result{}, nil
	}

	input := prepareExtractionInputWithPolicy(blankToolMessages(messages), maxExtractionConversationRunes, s.includeAssistantFacts)
	if input.formatted == "" {
		return &Phase1Result{}, nil
	}

	facts, messageTags, err := s.extractPreparedFactsAndTagsWithRouting(ctx, input, len(input.messages), routingTargets)
	if err != nil {
		return nil, err
	}
	return &Phase1Result{
		Facts:       facts,
		MessageTags: expandMessageTags(messageTags, input, len(messages)),
	}, nil
}

// ReconcilePhase2 runs reconciliation of extracted facts against existing memories.
// Equivalent to the existing reconcile() pipeline, now exported for use by the handler.
func (s *IngestService) ReconcilePhase2(ctx context.Context, agentName, agentID, appID, sessionID string, facts []ExtractedFact, externalProvenance *ExternalProvenance) (*IngestResult, error) {
	return s.reconcilePhase2(ctx, agentName, agentID, appID, sessionID, facts, factProvenance{external: externalProvenance})
}

// ReconcileRoutedFacts is ReconcilePhase2 for facts that a Space Chain routed
// into this Space. The memories it writes record the origin in their metadata.
func (s *IngestService) ReconcileRoutedFacts(ctx context.Context, agentName, agentID, appID, sessionID string, facts []ExtractedFact, externalProvenance *ExternalProvenance, origin SpaceChainOrigin) (*IngestResult, error) {
	return s.reconcilePhase2(ctx, agentName, agentID, appID, sessionID, facts, factProvenance{external: externalProvenance, spaceChain: &origin})
}

func (s *IngestService) reconcilePhase2(ctx context.Context, agentName, agentID, appID, sessionID string, facts []ExtractedFact, provenance factProvenance) (*IngestResult, error) {
	facts = filterLongTermFacts(facts)
	if len(facts) == 0 {
		return &IngestResult{Status: "complete"}, nil
	}
	const maxFacts = 50
	if len(facts) > maxFacts {
		slog.Warn("ReconcilePhase2: truncating facts", "count", len(facts), "max", maxFacts)
		facts = facts[:maxFacts]
	}
	changes, warnings, err := s.reconcile(ctx, agentName, agentID, appID, sessionID, facts, provenance)
	if err != nil {
		slog.Error("ReconcilePhase2: reconciliation failed", "err", err)
		return &IngestResult{Status: "failed", Warnings: warnings}, nil
	}
	insightIDs := insightIDsFromChanges(changes)
	status := "complete"
	if warnings > 0 && len(insightIDs) == 0 {
		status = "partial"
	}
	return &IngestResult{
		Status:          status,
		MemoriesChanged: len(insightIDs),
		InsightIDs:      insightIDs,
		Changes:         changes,
		Warnings:        warnings,
	}, nil
}

// ReconcileContent runs the full ingest pipeline (extract facts + reconcile)
// for raw content strings (as opposed to conversation messages).
// Each content string is wrapped as a single user message for fact extraction.
func (s *IngestService) ReconcileContent(ctx context.Context, agentName, agentID, appID, sessionID string, contents []string) (*IngestResult, error) {
	if len(contents) == 0 {
		return nil, &domain.ValidationError{Field: "content", Message: "required"}
	}

	slog.Info("reconcile content pipeline started", "agent", agentName, "agent_id", agentID, "contents", len(contents))

	// Reconciliation requires LLM; do not silently degrade to raw writes.
	if s.llm == nil {
		return nil, &domain.ValidationError{Field: "llm", Message: "LLM is required for reconciliation"}
	}

	var allFacts []ExtractedFact
	var totalWarnings int
	var failures int

	for _, content := range contents {
		content = strings.TrimSpace(content)
		if content == "" {
			continue
		}

		// Cap content size to avoid blowing LLM token limits.
		const maxContentRunes = 32000
		formatted := truncateRunes(content, maxContentRunes)

		// Wrap as a single user message for fact extraction.
		conversation := "User: " + formatted

		facts, err := s.extractFacts(ctx, conversation)
		if err != nil {
			slog.Error("reconcile content: fact extraction failed", "err", err)
			totalWarnings++
			failures++
			continue
		}
		allFacts = append(allFacts, facts...)
	}

	if len(allFacts) == 0 {
		status := "complete"
		if failures > 0 {
			status = "failed"
		}
		return &IngestResult{
			Status:          status,
			MemoriesChanged: 0,
			Warnings:        totalWarnings,
		}, nil
	}

	changes, warnings, err := s.reconcile(ctx, agentName, agentID, appID, sessionID, allFacts, factProvenance{})
	totalWarnings += warnings
	if err != nil {
		slog.Error("reconcile content: batched reconciliation failed", "err", err)
		return &IngestResult{
			Status:          "failed",
			MemoriesChanged: 0,
			Warnings:        totalWarnings + 1,
		}, nil
	}
	insightIDs := insightIDsFromChanges(changes)

	status := "complete"
	if failures > 0 && len(insightIDs) == 0 {
		status = "failed"
	} else if totalWarnings > 0 || failures > 0 {
		status = "partial"
	}

	return &IngestResult{
		Status:          status,
		MemoriesChanged: len(insightIDs),
		InsightIDs:      insightIDs,
		Changes:         changes,
		Warnings:        totalWarnings,
	}, nil
}

func (s *IngestService) ExtractContentWithRouting(ctx context.Context, content string, routingTargets []RoutingTarget) ([]ExtractedFact, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, nil
	}
	const maxContentRunes = 32000
	formatted := truncateRunes(content, maxContentRunes)
	return s.extractFactsWithRouting(ctx, "User: "+formatted, routingTargets)
}

// ingestRaw stores messages as a single raw memory (legacy behavior).
func (s *IngestService) ingestRaw(ctx context.Context, agentName string, req IngestRequest) (*IngestResult, error) {
	content := strings.TrimSpace(formatConversation(req.Messages))
	if content == "" {
		return &IngestResult{Status: "complete"}, nil
	}

	// Cap content size to avoid exceeding DB column limits.
	const maxRawContentRunes = 200000
	content = truncateRunes(content, maxRawContentRunes)

	var embedding []float32
	if s.autoModel == "" && s.embedder != nil {
		var err error
		embedding, err = s.embedder.Embed(ctx, content)
		if err != nil {
			return nil, fmt.Errorf("embed for raw ingest: %w", err)
		}
	}

	id := req.RawMemoryID
	if id == "" {
		id = uuid.New().String()
	}
	now := time.Now()
	m := &domain.Memory{
		ID:         id,
		Content:    content,
		MemoryType: domain.TypeInsight,
		Source:     agentName,
		AgentID:    req.AgentID,
		AppID:      req.AppID,
		SessionID:  req.SessionID,
		Embedding:  embedding,
		Metadata:   SetExternalProvenanceMetadata(req.Metadata, req.ExternalProvenance),
		State:      domain.StateActive,
		Version:    1,
		UpdatedBy:  agentName,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	writeStart := time.Now()
	err := s.memories.Create(ctx, m)
	metrics.MemoryWriteDuration.WithLabelValues("create", metricStatus(err)).Observe(time.Since(writeStart).Seconds())
	if req.RawMemoryID != "" && errors.Is(err, domain.ErrDuplicateKey) {
		err = nil // An earlier attempt was stored although its answer was lost.
	}
	if err != nil {
		return nil, fmt.Errorf("create raw memory: %w", err)
	}
	return &IngestResult{
		Status:          "complete",
		MemoriesChanged: 1,
		InsightIDs:      []string{m.ID},
		Changes:         []MemoryChange{{Type: MemoryChangeAdd, MemoryID: m.ID}},
	}, nil
}

// extractAndReconcile runs Phase 1a (extraction) + Phase 2 (reconciliation).
func (s *IngestService) extractAndReconcile(ctx context.Context, agentName, agentID, appID, sessionID, conversation string, externalProvenance *ExternalProvenance) ([]MemoryChange, int, error) {
	input := prepareExtractionInputFromConversationWithPolicy(conversation, maxExtractionConversationRunes, s.includeAssistantFacts)
	return s.extractPreparedAndReconcile(ctx, agentName, agentID, appID, sessionID, input, externalProvenance)
}

func (s *IngestService) extractPreparedAndReconcile(ctx context.Context, agentName, agentID, appID, sessionID string, input preparedExtractionInput, externalProvenance *ExternalProvenance) ([]MemoryChange, int, error) {
	const maxFacts = 50 // Cap extracted facts to bound reconciliation prompt size

	// Phase 1a: Extract facts only — no message_tags needed here (smart-ingest / raw-ingest path).
	// Use extractFacts instead of extractFactsAndTags to avoid wasting tokens on tag generation.
	facts, err := s.extractPreparedFactsWithRouting(ctx, input, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("extract facts: %w", err)
	}
	if len(facts) == 0 {
		return nil, 0, nil
	}

	// Cap facts to prevent LLM context overflow.
	if len(facts) > maxFacts {
		slog.Warn("extractAndReconcile: truncating extracted facts", "count", len(facts), "max", maxFacts)
		facts = facts[:maxFacts]
	}

	// Phase 2: Reconcile each fact against existing memories.
	return s.reconcile(ctx, agentName, agentID, appID, sessionID, facts, factProvenance{external: externalProvenance})
}

// normalizeParsedFacts converts []ExtractedFact from a successful parse into a
// clean slice, and falls back to progressively looser formats when the primary
// parse succeeded structurally but produced no facts:
//
//  1. Legacy string-array: {"facts":["text"]} — json.Unmarshal silently
//     produces Facts:nil on a type mismatch inside a slice element.
//  2. Flattened-fact: {"facts":":[{","text":"...","tags":[...]} — a recurring
//     model glitch where the array opening bleeds into the key's string value
//     and the intended fact fields are emitted as top-level keys instead.
func normalizeParsedFacts(raw string, parsed []ExtractedFact) []ExtractedFact {
	var out []ExtractedFact
	for _, f := range parsed {
		f.Text = strings.TrimSpace(f.Text)
		if f.Text != "" {
			out = append(out, f)
		}
	}
	if len(parsed) > 0 && len(out) == 0 {
		slog.Warn("normalizeParsedFacts: all parsed facts had empty text, trying legacy fallback",
			"parsed_count", len(parsed))
	}
	if len(out) > 0 {
		return out
	}

	cleaned := llm.StripMarkdownFences(raw)

	// Fallback 1: legacy string-array {"facts":["text1","text2"]}.
	type legacyResponse struct {
		Facts []string `json:"facts"`
	}
	var legacy legacyResponse
	if err := json.Unmarshal([]byte(cleaned), &legacy); err == nil {
		for _, t := range legacy.Facts {
			t = strings.TrimSpace(t)
			if t != "" {
				out = append(out, ExtractedFact{Text: t})
			}
		}
		if len(legacy.Facts) > 0 && len(out) == 0 {
			slog.Warn("normalizeParsedFacts: legacy facts array had entries but all were empty after trim",
				"legacy_count", len(legacy.Facts))
		}
	}
	if len(out) > 0 {
		return out
	}

	// Fallback 2: flattened-fact corruption pattern.
	// The model emits {"facts":":[{","text":"...","tags":[...]} — "facts" is a
	// garbage string, but the actual fact fields are top-level keys.  Recover
	// the fact when a top-level "text" field is present.
	type flattenedFact struct {
		Facts        interface{} `json:"facts"`
		Text         string      `json:"text"`
		Tags         []string    `json:"tags"`
		FactType     string      `json:"fact_type,omitempty"`
		RouteTargets []string    `json:"route_targets,omitempty"`
	}
	var flat flattenedFact
	if err := json.Unmarshal([]byte(cleaned), &flat); err == nil {
		if t := strings.TrimSpace(flat.Text); t != "" {
			slog.Warn("normalizeParsedFacts: recovered fact from flattened-fact corruption", "text", t)
			out = append(out, ExtractedFact{Text: t, Tags: flat.Tags, FactType: flat.FactType, RouteTargets: flat.RouteTargets})
		}
	}
	return out
}

// extractFacts calls the LLM to extract atomic facts only, without per-message tag generation.
// Used by extractAndReconcile (ReconcileContent path) where message_tags are not needed.
func (s *IngestService) extractFacts(ctx context.Context, conversation string) ([]ExtractedFact, error) {
	return s.extractFactsWithRouting(ctx, conversation, nil)
}

func (s *IngestService) extractFactsWithRouting(ctx context.Context, conversation string, routingTargets []RoutingTarget) ([]ExtractedFact, error) {
	if s.llm == nil || conversation == "" {
		return nil, nil
	}
	input := prepareExtractionInputFromConversationWithPolicy(conversation, maxExtractionConversationRunes, s.includeAssistantFacts)
	return s.extractPreparedFactsWithRouting(ctx, input, routingTargets)
}

func (s *IngestService) extractPreparedFactsWithRouting(ctx context.Context, input preparedExtractionInput, routingTargets []RoutingTarget) ([]ExtractedFact, error) {
	if s.llm == nil || input.formatted == "" {
		return nil, nil
	}

	systemPrompt := `You are an information extraction engine. Your task is to identify distinct,
atomic facts from a conversation.

## Rules

` + factExtractionSourceRule(s.includeAssistantFacts) + `
2. Each fact must be a single, self-contained statement (one idea per fact).
   Exception: when facts are semantically dependent (cause-effect, event-reason,
   condition-outcome, temporal dependency), keep them as ONE fact preserving the
   full relationship. Do not split dependent facts into separate entries.
   Dependency markers: because, since, so that, in order to, unless, if…then,
   因为, 所以, 为了, 由于, 导致, 如果, 虽然, 先…再…
   - Good: "Joel went to rehearsal today because he has a bar performance on Sunday"
   - Bad: "Joel went to rehearsal" + "Joel has a bar performance on Sunday"
   - Good: "小强今天去彩排，因为他周日要去酒吧表演"
   - Bad: "小强今天去彩排" + "小强周日要去酒吧表演"
3. Prefer specific details over vague summaries.
   - Good: "Uses Go 1.22 for backend services"
   - Bad: "Knows some programming languages"
4. Preserve the original language of the source message.
5. Omit pure greetings, filler, and debugging chatter with no lasting value.
6. Do NOT extract search queries or lookup questions as facts.
   If the user is asking the assistant to find, explain, or look something up
   ("who is X", "how do I Y", "what does Z mean", "X是谁", "如何做Y", "Z是什么意思"), omit it from the facts array entirely.
   Only store what an eligible source message STATED about the user, their work, or their world.
   Heuristic: the user's question itself is query_intent. Evaluate an eligible assistant answer
   independently under Rule 1 instead of turning the question into a fact.
   If it reveals something stable about the user independently, it is a fact.
   Examples to skip (query_intent):
     - "User asked about the history of the Ming dynasty"
     - "User searched for how to configure nginx"
     - "用户在问明朝历史"
     - "用户询问如何配置 nginx"
   Examples to keep (fact):
     - "Uses nginx as the production reverse proxy"
     - "Working on a project that requires SQL window functions"
     - "使用 nginx 作为生产反向代理"
     - "正在做一个需要 SQL 窗口函数的项目"
7. Extract long-term memory facts only. Keep stable personal information, preferences,
   habits, identities, relationships, long-term goals, long-running projects, durable
   configuration, architecture, source-of-truth facts, and meaningful dated narrative
   events involving people, places, relationships, projects, or commitments.
8. Omit short-lived or one-off information from the facts array. Use these categories
   only as an internal decision checklist; never emit them as facts:
   - transient_status: the user's current/temporary state or environment such as
     "is working out now", hunger, voice-input status, today's weather, or "currently
     doing X" when it has no durable value.
   - ephemeral_intent: a one-off user request to the assistant, such as restarting a
     task, recording a meal, consuming something tonight, sending a handoff, checking
     whether a service works, or setting up temporary monitoring.
   - activity_log: explicit self-tracking/check-in records for the user, such as a
     single health, diet, workout, sleep, weight, supplement, or medical-aesthetic log.
   - operational_log: assistant/system runtime/task/debug/import/cron/status/error/ETA/
     temporary-workspace logs.
   These items are not long-term insight memories and must not appear in the output.
   Do NOT classify ordinary narrative events or future plans as non-long-term solely
   because they contain today/yesterday/tomorrow, ate/had/went, or plans/will. If the
   statement describes a person, place, relationship, project, trip, event, or commitment
   that may be useful later, keep it as fact.
9. Keep concrete concerns, risks, and worries stated in eligible messages about ongoing work,
   systems, platforms, or operations when they describe a durable condition rather than a one-off log line.
   Examples to keep:
      - "小红书账号最近数据不好，担心可能被封号"
     - "The API keeps returning 500s, something might be broken upstream"
     - "I think the deployment pipeline is getting flaky"
   Examples to skip:
     - "Hmm let me think"
     - "OK sounds good"
10. Always include temporal context when mentioned. Preserve dates, times, and temporal markers faithfully.
   If a fact already contains an explicit date, month, year, or anchored period
   ("2023年4月22日", "April 2023", "the week before 6 March 2023"), keep it natural
   and do not rewrite it.
   If a fact uses relative time language ("today", "yesterday", "next month", "明天", "下个月"),
   keep the original natural wording and relation. Do NOT append inline annotations,
   bracketed markers, or parenthetical date expansions.
   Do NOT resolve relative time expressions using today's date.
   When a relative time expression depends on another date already present in the same
   sentence or message header, preserve that relationship naturally instead of inventing
   extra detail. Post-processing will normalize those cases later.
11. Extract relationships between people explicitly.
12. Use specific names instead of pronouns when the referent is clear. Do not guess unclear references.
   Replace pronouns (he, she, they, it, 他, 她, 他们) with the actual entity name so each
   fact is self-contained and retrievable without needing context from other facts.
   - Good: "Alice moved to Tokyo last year"
   - Bad: "She moved to Tokyo last year"
   - Good: "小强今天去彩排了"
   - Bad: "他今天去彩排了"
13. Prefer returning a faithful, minimally rewritten fact over returning an empty array
   when an eligible source message stated durable information.
14. Return an empty facts array when eligible source messages contain no retrievable durable
   information, such as pure greetings, acknowledgements, filler, short-lived state, or one-off logs.
15. Assign 1-3 short lowercase tags to each extracted fact describing its topic or
   category. Examples: "tech", "personal", "preference", "work", "location", "habit",
   "relationship", "event", "timeline".
   Use hyphens for multi-word tags: "programming-language", "work-tool".
   If no meaningful tags apply, omit the "tags" field for that fact.

## Examples to keep

- "Prefers oat milk in coffee"
- "Usually sleeps more than 7 hours"
- "Default protein serving is 24g"
- "Uses Feishu for calendar scheduling"
- "Mem9 source of truth is the Go API"
- "Melanie went camping in the mountains last week"
- "James plans to call Samantha next month"

## Examples to omit from facts

- "User wants to restart a task and restore it to normal working condition"
- "Is working out now"
- "Considering consuming protein powder tonight (2026-06-14)"
- "Recorded weight is 79.7kg"
- "Temporary workspace is /home/ec2-user/clawd-workspace/"

## Output Format

Return ONLY valid JSON. No markdown fences, no explanation.

The "facts" array must contain durable facts only. Return {"facts": []} when every
candidate is a query, transient status, one-off intent, activity log, or operational log.

{"facts": [{"text": "fact one", "tags": ["tag1", "tag2"], "fact_type": "fact"}]}`
	systemPrompt += extractionSourcePrompt(input) + routingPromptSection(routingTargets)

	userPrompt := fmt.Sprintf("Extract facts.\n\n%s", input.formatted)

	type extractResponse struct {
		Facts []ExtractedFact `json:"facts"`
	}

	scope := llm.CallScope{Step: "extraction"}
	raw, err := s.llm.CompleteJSONWithScope(ctx, systemPrompt, userPrompt, scope)
	if err != nil {
		slog.Warn("extraction LLM call failed", "err", err)
		return nil, fmt.Errorf("extraction llm call: %w", err)
	}

	parsed, err := llm.ParseJSON[extractResponse](raw)
	lastRaw := raw
	if err != nil {
		metrics.LLMRetryTotal.WithLabelValues("extraction", "json_parse_retry").Inc()
		raw2, retryErr := s.llm.CompleteJSONWithScope(ctx, systemPrompt,
			"Your previous response was invalid JSON:\n"+raw+"\n\nFix it and return ONLY the corrected JSON object.\n\n"+userPrompt,
			scope)
		if retryErr != nil {
			slog.Warn("extraction retry failed", "err", retryErr)
			return nil, fmt.Errorf("extraction retry: %w", retryErr)
		}
		parsed, err = llm.ParseJSON[extractResponse](raw2)
		if err != nil {
			if recovered := normalizeParsedFacts(raw2, nil); len(recovered) > 0 {
				facts := finalizeExtractedFacts(input, recovered, "empty_after_extraction")
				slog.Info("facts extracted", "facts", len(facts))
				return facts, nil
			}
			if s.llm.DebugLLM() {
				slog.Warn("json parse llm resp failed", "len", len(raw2), "raw", raw2, "err", err)
			} else {
				slog.Warn("json parse llm resp failed", "len", len(raw2), "err", err)
			}
			return nil, fmt.Errorf("extraction response parse: %w", err)
		}
		lastRaw = raw2
	}

	facts := finalizeExtractedFacts(input, normalizeParsedFacts(lastRaw, parsed.Facts), "empty_after_extraction")
	slog.Info("facts extracted", "facts", len(facts))
	return facts, nil
}

// extractFactsAndTags calls the LLM to extract atomic facts and per-message tags
// from the conversation in a single call.
func (s *IngestService) extractFactsAndTags(ctx context.Context, conversation string, messageCount int) ([]ExtractedFact, [][]string, error) {
	return s.extractFactsAndTagsWithRouting(ctx, conversation, messageCount, nil)
}

func (s *IngestService) extractFactsAndTagsWithRouting(ctx context.Context, conversation string, messageCount int, routingTargets []RoutingTarget) ([]ExtractedFact, [][]string, error) {
	input := prepareExtractionInputFromConversationWithPolicy(conversation, maxExtractionConversationRunes, s.includeAssistantFacts)
	return s.extractPreparedFactsAndTagsWithRouting(ctx, input, messageCount, routingTargets)
}

func (s *IngestService) extractPreparedFactsAndTagsWithRouting(ctx context.Context, input preparedExtractionInput, messageCount int, routingTargets []RoutingTarget) ([]ExtractedFact, [][]string, error) {
	if s.llm == nil || input.formatted == "" {
		return nil, normalizeMessageTags(nil, messageCount), nil
	}

	systemPrompt := `You are an information extraction engine. Your task is to identify distinct,
atomic facts from a conversation AND assign short descriptive tags to each message.

## Rules — facts

` + factExtractionSourceRule(s.includeAssistantFacts) + `
2. Each fact must be a single, self-contained statement (one idea per fact).
   Exception: when facts are semantically dependent (cause-effect, event-reason,
   condition-outcome, temporal dependency), keep them as ONE fact preserving the
   full relationship. Do not split dependent facts into separate entries.
   Dependency markers: because, since, so that, in order to, unless, if…then,
   因为, 所以, 为了, 由于, 导致, 如果, 虽然, 先…再…
   - Good: "Joel went to rehearsal today because he has a bar performance on Sunday"
   - Bad: "Joel went to rehearsal" + "Joel has a bar performance on Sunday"
   - Good: "小强今天去彩排，因为他周日要去酒吧表演"
   - Bad: "小强今天去彩排" + "小强周日要去酒吧表演"
3. Prefer specific details over vague summaries.
   - Good: "Uses Go 1.22 for backend services"
   - Bad: "Knows some programming languages"
4. Preserve the original language of the source message.
5. Omit pure greetings, filler, and debugging chatter with no lasting value.
6. Do NOT extract search queries or lookup questions as facts.
   If the user is asking the assistant to find, explain, or look something up
   ("who is X", "how do I Y", "what does Z mean", "X是谁", "如何做Y", "Z是什么意思"), omit it from the facts array entirely.
   Only store what an eligible source message STATED about the user, their work, or their world.
   Heuristic: the user's question itself is query_intent. Evaluate an eligible assistant answer
   independently under Rule 1 instead of turning the question into a fact.
   If it reveals something stable about the user independently, it is a fact.
   Examples to skip (query_intent):
     - "User asked about the history of the Ming dynasty"
     - "User searched for how to configure nginx"
     - "用户在问明朝历史"
     - "用户询问如何配置 nginx"
   Examples to keep (fact):
     - "Uses nginx as the production reverse proxy"
     - "Working on a project that requires SQL window functions"
     - "使用 nginx 作为生产反向代理"
     - "正在做一个需要 SQL 窗口函数的项目"
7. Extract long-term memory facts only. Keep stable personal information, preferences,
   habits, identities, relationships, long-term goals, long-running projects, durable
   configuration, architecture, source-of-truth facts, and meaningful dated narrative
   events involving people, places, relationships, projects, or commitments.
8. Omit short-lived or one-off information from the facts array. Use these categories
   only as an internal decision checklist; never emit them as facts:
   - transient_status: the user's current/temporary state or environment such as
     "is working out now", hunger, voice-input status, today's weather, or "currently
     doing X" when it has no durable value.
   - ephemeral_intent: a one-off user request to the assistant, such as restarting a
     task, recording a meal, consuming something tonight, sending a handoff, checking
     whether a service works, or setting up temporary monitoring.
   - activity_log: explicit self-tracking/check-in records for the user, such as a
     single health, diet, workout, sleep, weight, supplement, or medical-aesthetic log.
   - operational_log: assistant/system runtime/task/debug/import/cron/status/error/ETA/
     temporary-workspace logs.
   These items are not long-term insight memories and must not appear in the output.
   Do NOT classify ordinary narrative events or future plans as non-long-term solely
   because they contain today/yesterday/tomorrow, ate/had/went, or plans/will. If the
   statement describes a person, place, relationship, project, trip, event, or commitment
   that may be useful later, keep it as fact.
9. Keep concrete concerns, risks, and worries stated in eligible messages about ongoing work,
   systems, platforms, or operations when they describe a durable condition rather than a one-off log line.
   Examples to keep:
     - "小红书账号最近数据不好，担心可能被封号"
     - "The API keeps returning 500s, something might be broken upstream"
     - "I think the deployment pipeline is getting flaky"
   Examples to skip:
     - "Hmm let me think"
     - "OK sounds good"
10. Always include temporal context when mentioned. Preserve dates, times, and temporal markers faithfully.
   If a fact already contains an explicit date, month, year, or anchored period
   ("2023年4月22日", "April 2023", "the week before 6 March 2023"), keep it natural
   and do not rewrite it.
   If a fact uses relative time language ("today", "yesterday", "next month", "明天", "下个月"),
   keep the original natural wording and relation. Do NOT append inline annotations,
   bracketed markers, or parenthetical date expansions.
   Do NOT resolve relative time expressions using today's date.
   When a relative time expression depends on another date already present in the same
   sentence or message header, preserve that relationship naturally instead of inventing
   extra detail. Post-processing will normalize those cases later.
11. Extract relationships between people explicitly.
12. Use specific names instead of pronouns when the referent is clear. Do not guess unclear references.
   Replace pronouns (he, she, they, it, 他, 她, 他们) with the actual entity name so each
   fact is self-contained and retrievable without needing context from other facts.
   - Good: "Alice moved to Tokyo last year"
   - Bad: "She moved to Tokyo last year"
   - Good: "小强今天去彩排了"
   - Bad: "他今天去彩排了"
13. Prefer returning a faithful, minimally rewritten fact over returning an empty array
   when an eligible source message stated durable information.
14. Return an empty facts array when eligible source messages contain no retrievable durable
   information, such as pure greetings, acknowledgements, filler, short-lived state, or one-off logs.
15. Assign 1-3 short lowercase tags to each extracted fact describing its topic or
   category. Examples: "tech", "personal", "preference", "work", "location", "habit",
   "relationship", "event", "timeline".
   Use hyphens for multi-word tags. If no meaningful tags apply, omit the "tags" field.

## Rules — message_tags

1. Assign 1-3 short lowercase tags to EVERY message (user, assistant, tool, system).
2. Tags describe the message topic or type. Use your own judgment — there is no fixed vocabulary.
   Examples: "tech", "work", "personal", "preference", "location", "question",
   "answer", "tool-call", "tool-result", "error", "code", "debug"
3. Tags must be lowercase. Use hyphens for multi-word tags: "tool-call", "tool-result".
4. Return exactly one array entry per message, in the same order as the input conversation.
   If a message has no meaningful tags, return an empty array [] for it.

## Examples

Input:
User: Hi, how are you?
Assistant: I'm doing well, thank you! How can I help?
Output: {"facts": [], "message_tags": [[], []]}

Input:
User: My name is Ming Zhang, I am a backend engineer, mainly using Go and Python.
Assistant: Hi Ming Zhang!
Output: {"facts": [{"text": "Name is Ming Zhang", "tags": ["personal"]}, {"text": "Is a backend engineer", "tags": ["work"]}, {"text": "Mainly uses Go and Python", "tags": ["tech"]}], "message_tags": [["personal", "work", "tech"], ["answer"]]}

Input:
User: I'm debugging a memory leak in our Go service.
Assistant: Let's look at the heap profile. Can you share the pprof output?
User: Here it is: [pprof data...]
Output: {"facts": [{"text": "Debugging a memory leak in a Go service", "tags": ["tech", "debug"]}], "message_tags": [["tech", "debug", "go"], ["tech", "question", "debug"], ["tech", "tool-result", "code"]]}

Input:
User: I'm working remotely this week.
Assistant: Noted.
Output: {"facts": [], "message_tags": [["work", "timeline"], ["answer"]]}

Input:
User: Melanie went camping in the mountains last week, and James plans to call Samantha next month.
Assistant: Sounds good.
Output: {"facts": [{"text": "Melanie went camping in the mountains last week", "tags": ["event", "timeline"], "fact_type": "fact"}, {"text": "James plans to call Samantha next month", "tags": ["event", "timeline"], "fact_type": "fact"}], "message_tags": [["event", "timeline"], ["answer"]]}

Input:
User: I usually sleep more than 7 hours and my default protein serving is 24g.
Assistant: Noted.
Output: {"facts": [{"text": "Usually sleeps more than 7 hours", "tags": ["personal", "habit"], "fact_type": "fact"}, {"text": "Default protein serving is 24g", "tags": ["diet"], "fact_type": "fact"}], "message_tags": [["personal", "habit", "diet"], ["answer"]]}

Input:
User: Is working out now. Considering consuming protein powder tonight (2026-06-14).
Assistant: Got it.
Output: {"facts": [], "message_tags": [["fitness", "diet", "timeline"], ["answer"]]}

## Output Format

Return ONLY valid JSON. No markdown fences, no explanation.

The "facts" array must contain durable facts only. Return an empty array when all
eligible source content is non-durable, while still returning message_tags for every message.

{"facts": [{"text": "fact one", "tags": ["tag1", "tag2"], "fact_type": "fact"}], "message_tags": [["tag1", "tag2"], ["tag3"]]}`
	systemPrompt += extractionSourcePrompt(input) + routingPromptSection(routingTargets)

	userPrompt := fmt.Sprintf("Extract facts and assign message tags.\n\n%s", input.formatted)

	type extractResponse struct {
		Facts       []ExtractedFact `json:"facts"`
		MessageTags [][]string      `json:"message_tags"`
	}

	scope := llm.CallScope{Step: "extraction_and_classification"}
	raw, err := s.llm.CompleteJSONWithScope(ctx, systemPrompt, userPrompt, scope)
	if err != nil {
		slog.Warn("extraction LLM call failed", "err", err)
		return nil, normalizeMessageTags(nil, messageCount), fmt.Errorf("extraction llm call: %w", err)
	}

	parsed, err := llm.ParseJSON[extractResponse](raw)
	lastRaw := raw
	if err != nil {
		metrics.LLMRetryTotal.WithLabelValues("extraction_and_classification", "json_parse_retry").Inc()
		raw2, retryErr := s.llm.CompleteJSONWithScope(ctx, systemPrompt,
			"Your previous response was invalid JSON:\n"+raw+"\n\nFix it and return ONLY the corrected JSON object.\n\n"+userPrompt,
			scope)
		if retryErr != nil {
			slog.Warn("extraction retry failed", "err", retryErr)
			return nil, normalizeMessageTags(nil, messageCount), fmt.Errorf("extraction retry: %w", retryErr)
		}
		parsed, err = llm.ParseJSON[extractResponse](raw2)
		if err != nil {
			type legacyFull struct {
				MessageTags [][]string `json:"message_tags"`
			}
			var leg legacyFull
			if legErr := json.Unmarshal([]byte(llm.StripMarkdownFences(raw2)), &leg); legErr != nil {
				slog.Debug("extractFactsAndTags: legacy message_tags decode failed, returning empty", "err", legErr)
			}
			messageTags := normalizeMessageTags(leg.MessageTags, messageCount)
			if recovered := normalizeParsedFacts(raw2, nil); len(recovered) > 0 {
				facts := finalizeExtractedFacts(input, recovered, "empty_after_extraction")
				slog.Info("facts and tags extracted", "facts", len(facts), "tagged_messages", messageCount)
				return facts, messageTags, nil
			}
			if s.llm.DebugLLM() {
				slog.Warn("json parse llm resp failed", "len", len(raw2), "raw", raw2, "err", err)
			} else {
				slog.Warn("json parse llm resp failed", "len", len(raw2), "err", err)
			}
			return nil, messageTags, fmt.Errorf("extraction response parse: %w", err)
		}
		lastRaw = raw2
	}

	facts := finalizeExtractedFacts(input, normalizeParsedFacts(lastRaw, parsed.Facts), "empty_after_extraction")

	// Normalise message_tags to exactly messageCount entries.
	messageTags := normalizeMessageTags(parsed.MessageTags, messageCount)

	slog.Info("facts and tags extracted", "facts", len(facts), "tagged_messages", messageCount)
	return facts, messageTags, nil
}

// reconcile searches relevant memories for each fact, deduplicates, then sends
// all facts and all retrieved memories to the LLM in a single call for batch
// decision-making. This gives the LLM a complete view of both the new facts and
// the existing knowledge base, enabling better ADD/UPDATE/DELETE/NOOP decisions.
func (s *IngestService) reconcile(ctx context.Context, agentName, agentID, appID, sessionID string, facts []ExtractedFact, provenance factProvenance) ([]MemoryChange, int, error) {
	start := time.Now()
	var (
		applyActionsDuration   time.Duration
		existingMemoriesCount  int
		gatherExistingDuration time.Duration
		reconcileLLMDuration   time.Duration
		status                 = "ok"
		warnings               int
	)
	defer func() {
		slog.Info("reconcile timings",
			"agent_id", agentID,
			"session_id", sessionID,
			"app_id", appID,
			"facts", len(facts),
			"existing", existingMemoriesCount,
			"status", status,
			"warnings", warnings,
			"gather_existing_ms", gatherExistingDuration.Milliseconds(),
			"reconcile_llm_ms", reconcileLLMDuration.Milliseconds(),
			"apply_actions_ms", applyActionsDuration.Milliseconds(),
			"total_ms", time.Since(start).Milliseconds(),
		)
	}()

	// Shadow mode: record cosine similarity of the nearest existing memory to each
	// extracted fact. Facts always pass through unchanged — suppression is deferred
	// until the score distribution is analyzed from prod metrics.
	// Once a threshold is validated, add: if score >= threshold { drop or annotate }
	for i := range facts {
		appFilter := domain.MemoryFilter{AppID: &appID}
		if id, score, err := s.memories.NearDupSearch(ctx, projectReconcileFactText(facts[i]), appFilter); err == nil && id != "" {
			metrics.NearDupCosineScore.Observe(score)
		}
	}

	texts := make([]string, len(facts))
	for i, f := range facts {
		texts[i] = projectReconcileFactText(f)
	}

	// Step 1: For each fact, search for relevant existing memories and collect them.
	gatherExistingStart := time.Now()
	existingMemories, gatherErr := s.gatherExistingMemories(ctx, agentID, appID, texts)
	gatherExistingDuration = time.Since(gatherExistingStart)
	if gatherErr != nil {
		status = "gather_error"
		return nil, 0, fmt.Errorf("gather existing memories: %w", gatherErr)
	}
	existingMemoriesCount = len(existingMemories)
	slog.Info("gathered existing memories for reconciliation", "facts", len(facts), "existing", len(existingMemories))

	if len(existingMemories) == 0 {
		applyActionsStart := time.Now()
		changes, warningCount, err := s.addAllFacts(ctx, agentName, agentID, appID, sessionID, facts, provenance)
		applyActionsDuration = time.Since(applyActionsStart)
		warnings = warningCount
		if err != nil {
			status = "add_all_error"
			return nil, warningCount, err
		}
		status = "add_all"
		return changes, warningCount, nil
	}

	// Step 2: Map real UUIDs to integer IDs to prevent LLM hallucination.
	// Include relative age so the LLM can resolve temporal conflicts
	// (e.g., "Lives in Beijing" from 1 year ago vs new fact "Lives in Shanghai").
	type memoryRef struct {
		IntID int    `json:"id"`
		Text  string `json:"text"`
		Age   string `json:"age,omitempty"`
	}
	refs := make([]memoryRef, len(existingMemories))
	idMap := make(map[int]string, len(existingMemories))
	for i, m := range existingMemories {
		ref := memoryRef{IntID: i, Text: TemporalRecallProjection(m.Content, m.Metadata)}
		if !m.UpdatedAt.IsZero() {
			ref.Age = relativeAge(m.UpdatedAt)
		}
		refs[i] = ref
		idMap[i] = m.ID
	}

	refsJSON, _ := json.Marshal(refs)
	factsJSON, _ := json.Marshal(texts)

	// Step 3: Single LLM call with all facts + all existing memories.
	systemPrompt := `You are a memory management engine. You manage a knowledge base by comparing newly extracted facts against existing memories and deciding the correct action for each fact.

## Actions

- **ADD**: New info not in any existing memory. Also use ADD for a different attribute of the same entity.
- **UPDATE**: Replaces the same attribute/slot of the same entity only. Keep the same ID.
- **DELETE**: Explicitly contradicts an existing memory. Do NOT delete just because the new fact is less specific or incomplete.
- **NOOP**: Already captured by an existing memory. No action needed.

	## Rules

1. Reference existing memories by their integer ID ONLY (0, 1, 2...). Never invent IDs.
2. Return ONLY entries that require a state change: ADD, UPDATE, or DELETE.
3. Omit unchanged memories from the response instead of returning NOOP entries.
4. If every new fact is already covered by existing memory, return {"memory": []}.
5. For UPDATE, always include the original text in "old_memory".
6. For ADD, the "id" field is ignored by the system — set it to "new" or omit it.
7. UPDATE only when the fact targets the same entity AND the same attribute slot. A new attribute of the same entity → ADD, not UPDATE.
8. When the fact covers a topic not in any existing memory, use ADD.
9. Preserve the language of the original facts. Do not translate.
10. Each existing memory has an "age" field showing when it was last updated. Use age as a tiebreaker: when a new fact conflicts with an existing memory on the same topic and there is no other signal, older memories are more likely outdated. Age alone is NOT sufficient reason to UPDATE or DELETE — the content must also conflict or supersede the existing memory.
11. Some facts or memories may include a read-only suffix like "[time: 2026-04-11]". That suffix is derived temporal context for matching only. Use it when comparing memories, but do NOT copy the suffix into ADD or UPDATE text.

## Tags

Assign 1-3 short lowercase tags to each ADD or UPDATE entry.
Tags describe the topic or category of the memory.
Examples: "tech", "personal", "preference", "work", "location", "habit"
Use hyphens for multi-word tags: "programming-language", "work-tool".
Omit the "tags" field entirely for DELETE entries.

## Examples

Example 1 — ADD new information:
  Existing memories: [{"id": 0, "text": "Is a software engineer", "age": "2 months ago"}]
  New facts: ["Name is John"]
  Result: {"memory": [{"id": "new", "text": "Name is John", "event": "ADD", "tags": ["personal"]}]}

Example 2 — ADD different attribute of same entity (not UPDATE):
  Existing memories: [{"id": 0, "text": "Sarah is my sister", "age": "3 weeks ago"}, {"id": 1, "text": "Is a software engineer", "age": "2 months ago"}]
  New facts: ["Sarah lives in Osaka"]
  Result: {"memory": [{"id": "new", "text": "Sarah lives in Osaka", "event": "ADD", "tags": ["personal", "location"]}]}

Example 3 — DELETE contradicted information:
  Existing memories: [{"id": 0, "text": "Name is John", "age": "5 months ago"}, {"id": 1, "text": "Loves cheese pizza", "age": "3 months ago"}]
  New facts: ["Dislikes cheese pizza"]
  Result: {"memory": [{"id": "1", "text": "Loves cheese pizza", "event": "DELETE"}, {"id": "new", "text": "Dislikes cheese pizza", "event": "ADD", "tags": ["personal", "preference"]}]}

Example 4 — NOOP for equivalent information:
  Existing memories: [{"id": 0, "text": "Name is John", "age": "5 months ago"}, {"id": 1, "text": "Loves cheese pizza", "age": "3 months ago"}]
  New facts: ["Name is John"]
  Result: {"memory": []}

Example 5 — Age as tiebreaker for ambiguous conflicts:
  Existing memories: [{"id": 0, "text": "Prefers vim", "age": "1 year ago"}, {"id": 1, "text": "Works at startup X", "age": "8 months ago"}]
  New facts: ["Prefers VS Code", "Works at company Y"]
  Result: {"memory": [{"id": "0", "text": "Prefers VS Code", "event": "UPDATE", "old_memory": "Prefers vim", "tags": ["tech", "preference"]}, {"id": "1", "text": "Works at company Y", "event": "UPDATE", "old_memory": "Works at startup X", "tags": ["work"]}]}

Example 6 — Age does NOT trigger UPDATE without content conflict:
  Existing memories: [{"id": 0, "text": "Likes coffee", "age": "2 years ago"}]
  New facts: ["Enjoys coffee"]
  Result: {"memory": [{"id": "0", "text": "Likes coffee", "event": "NOOP"}]}

## Output Format

Return ONLY valid JSON. No markdown fences.

{
  "memory": [
    {"id": "1",   "text": "updated text",   "event": "UPDATE", "old_memory": "original text", "tags": ["work"]},
    {"id": "2",   "text": "...",            "event": "DELETE"},
    {"id": "new", "text": "brand new fact", "event": "ADD",    "tags": ["tech"]}
  ]
}`

	userPrompt := fmt.Sprintf(`Current memory contents:

%s

New facts extracted from recent conversation:

%s

Analyze the new facts and determine whether each should be added, updated, or deleted in memory. Return only the changes that should be applied, and omit unchanged memories.`, string(refsJSON), string(factsJSON))

	reconcileLLMStart := time.Now()
	scope := llm.CallScope{Step: "reconciliation"}
	raw, err := s.llm.CompleteJSONWithScope(ctx, systemPrompt, userPrompt, scope)
	reconcileLLMDuration += time.Since(reconcileLLMStart)
	if err != nil {
		status = "reconcile_llm_warning"
		warnings = 1
		slog.Warn("reconciliation LLM call failed, skipping to avoid duplicates", "err", err)
		return nil, 1, nil // warnings=1 signals that facts were extracted but reconciliation was skipped
	}

	type reconcileEvent struct {
		ID        string   `json:"id"`
		Text      string   `json:"text"`
		Event     string   `json:"event"`
		OldMemory string   `json:"old_memory,omitempty"`
		Tags      []string `json:"tags,omitempty"`
	}
	type reconcileResponse struct {
		Memory []reconcileEvent `json:"memory"`
	}

	parsed, err := llm.ParseJSON[reconcileResponse](raw)
	if err != nil {
		// Retry once.
		reconcileRetryStart := time.Now()
		metrics.LLMRetryTotal.WithLabelValues("reconciliation", "json_parse_retry").Inc()
		raw2, retryErr := s.llm.CompleteJSONWithScope(ctx, systemPrompt,
			"Your previous response was not valid JSON. Return ONLY the JSON object.\n\n"+userPrompt,
			scope)
		reconcileLLMDuration += time.Since(reconcileRetryStart)
		if retryErr != nil {
			status = "reconcile_llm_retry_warning"
			warnings = 1
			slog.Warn("reconciliation retry failed, skipping to avoid duplicates", "err", retryErr)
			return nil, 1, nil // warnings=1 signals that facts were extracted but reconciliation was skipped
		}
		parsed, err = llm.ParseJSON[reconcileResponse](raw2)
		if err != nil {
			status = "reconcile_parse_warning"
			warnings = 1
			if s.llm.DebugLLM() {
				slog.Warn("reconciliation JSON parse failed after retry, skipping to avoid duplicates", "raw", raw2, "err", err)
			} else {
				slog.Warn("reconciliation JSON parse failed after retry, skipping to avoid duplicates", "err", err)
			}
			return nil, 1, nil // warnings=1 signals that facts were extracted but reconciliation was skipped
		}
	}

	// Step 4: Execute each action.
	applyActionsStart := time.Now()
	var changes []MemoryChange

	for _, event := range parsed.Memory {
		switch strings.ToUpper(event.Event) {
		case "ADD":
			normalizedText, temporal := normalizeReconciledTemporalContent(event.Text, facts)
			if normalizedText == "" {
				continue
			}
			sourceSeqs := sourceSeqsForReconcileText(event.Text, facts)
			sourceTurns := sourceTurnsForReconcileText(event.Text, facts)
			newID, addErr := s.addInsight(
				ctx,
				agentName,
				agentID,
				appID,
				sessionID,
				normalizedText,
				event.Tags,
				provenance.apply(SetSourceProvenanceMetadata(MergeTemporalMetadata(nil, temporal), sourceSeqs, sourceTurns)),
			)
			if addErr != nil {
				slog.Warn("failed to add insight", "err", addErr)
				warnings++
				continue
			}
			changes = append(changes, MemoryChange{Type: MemoryChangeAdd, MemoryID: newID})

		case "UPDATE":
			intID := parseIntID(event.ID)
			if intID < 0 || intID >= len(existingMemories) {
				slog.Warn("skipping UPDATE with out-of-range ID", "id", event.ID)
				continue
			}
			realID, ok := idMap[intID]
			if !ok {
				slog.Warn("skipping UPDATE with invalid ID or empty text", "id", event.ID)
				continue
			}
			normalizedText, temporal := normalizeReconciledTemporalContent(event.Text, facts)
			if normalizedText == "" {
				slog.Warn("skipping UPDATE with invalid ID or empty text", "id", event.ID)
				continue
			}
			effectiveTags := event.Tags
			if effectiveTags == nil {
				effectiveTags = existingMemories[intID].Tags
			}
			sourceSeqs := sourceSeqsForReconcileText(event.Text, facts)
			sourceTurns := sourceTurnsForReconcileText(event.Text, facts)
			metadata := provenance.apply(SetSourceProvenanceMetadata(MergeTemporalMetadata(existingMemories[intID].Metadata, temporal), sourceSeqs, sourceTurns))
			if existingMemories[intID].MemoryType == domain.TypePinned {
				slog.Warn("skipping UPDATE for pinned memory — treating as ADD", "id", realID)
				newID, addErr := s.addInsight(ctx, agentName, agentID, appID, sessionID, normalizedText, effectiveTags, metadata)
				if addErr != nil {
					slog.Warn("failed to add insight (pinned fallback)", "err", addErr)
					warnings++
					continue
				}
				changes = append(changes, MemoryChange{Type: MemoryChangeAdd, MemoryID: newID})
				continue
			}
			newID, updateErr := s.updateInsight(ctx, agentName, agentID, appID, sessionID, realID, normalizedText, effectiveTags, metadata)
			if updateErr != nil {
				slog.Warn("failed to update insight", "err", updateErr, "id", event.ID)
				warnings++
				continue
			}
			changes = append(changes, MemoryChange{Type: MemoryChangeUpdate, MemoryID: newID, OldMemoryID: realID})

		case "DELETE":
			intID := parseIntID(event.ID)
			if intID < 0 || intID >= len(existingMemories) {
				slog.Warn("skipping DELETE with out-of-range ID", "id", event.ID)
				continue
			}
			realID, ok := idMap[intID]
			if !ok {
				slog.Warn("skipping DELETE with invalid ID", "id", event.ID)
				continue
			}
			// Guard: never auto-delete pinned memories.
			if existingMemories[intID].MemoryType == domain.TypePinned {
				slog.Warn("skipping DELETE for pinned memory", "id", realID)
				continue
			}
			if delErr := s.memories.SetState(ctx, realID, domain.StateDeleted); delErr != nil {
				if !errors.Is(delErr, domain.ErrNotFound) {
					slog.Warn("failed to delete memory", "err", delErr, "id", event.ID)
					warnings++
				}
			} else {
				changes = append(changes, MemoryChange{Type: MemoryChangeDelete, MemoryID: realID})
			}

		case "NOOP", "NONE":
			// No action needed.

		default:
			slog.Warn("unknown reconciliation event", "event", event.Event, "id", event.ID)
		}
	}
	applyActionsDuration = time.Since(applyActionsStart)

	return changes, warnings, nil
}

const gatherExistingMemoriesConcurrency = 4

type existingMemoryCandidate struct {
	applyThreshold bool
	memory         domain.Memory
}

type factSearchResult struct {
	attempts   int
	candidates []existingMemoryCandidate
	fatalErr   error
	successes  int
}

// gatherExistingMemories searches relevant memories for each fact, deduplicates
// by ID, and returns a single flat list. Individual per-fact search failures are
// logged and skipped (partial recall is acceptable for the LLM reconciler).
// However, if every single search attempt fails (total outage), an error is
// returned to prevent silent duplicate writes via addAllFacts.
func (s *IngestService) gatherExistingMemories(ctx context.Context, agentID, appID string, facts []string) ([]domain.Memory, error) {
	const perFactLimit = 5
	const contentMaxLen = 150
	const maxExistingMemories = 60
	const minSimilarityScore = 0.3 // Skip vector results with score below this threshold

	filter := domain.MemoryFilter{
		State:      "active",
		MemoryType: "insight,pinned",
		AgentID:    agentID,
		AppID:      &appID,
	}
	ftsAvailable := s.memories.FTSAvailable()

	seen := make(map[string]struct{})
	var result []domain.Memory

	addUnseen := func(candidates []existingMemoryCandidate) {
		for _, candidate := range candidates {
			m := candidate.memory
			if _, ok := seen[m.ID]; ok {
				continue
			}
			// Skip low-similarity vector results to avoid polluting LLM context.
			if candidate.applyThreshold && m.Score != nil && *m.Score < minSimilarityScore {
				continue
			}
			seen[m.ID] = struct{}{}
			m.Content = truncateRunes(m.Content, contentMaxLen)
			result = append(result, m)
		}
	}

	searchResults := make([]factSearchResult, len(facts))
	workerCount := gatherExistingMemoriesConcurrency
	if workerCount > len(facts) {
		workerCount = len(facts)
	}
	if workerCount < 1 {
		workerCount = 1
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				searchResults[idx] = s.searchExistingMemoriesForFact(ctx, facts[idx], filter, ftsAvailable, perFactLimit)
			}
		}()
	}
	for idx := range facts {
		jobs <- idx
	}
	close(jobs)
	wg.Wait()

	var searchAttempts, searchSuccesses int
	for _, searchResult := range searchResults {
		if searchResult.fatalErr != nil {
			return nil, fmt.Errorf("existing memory FTS search incomplete: %w", searchResult.fatalErr)
		}
		searchAttempts += searchResult.attempts
		searchSuccesses += searchResult.successes
		addUnseen(searchResult.candidates)
	}

	// If every single search attempt failed, we have a total outage.
	// Return an error to prevent silent duplicate writes via addAllFacts.
	if searchAttempts > 0 && searchSuccesses == 0 {
		return nil, fmt.Errorf("all %d search attempts failed: search backends may be unavailable", searchAttempts)
	}

	if len(result) > maxExistingMemories {
		slog.Info("gatherExistingMemories: truncating results", "count", len(result), "max", maxExistingMemories)
		result = result[:maxExistingMemories]
	}
	return result, nil
}

func (s *IngestService) searchExistingMemoriesForFact(
	ctx context.Context,
	fact string,
	filter domain.MemoryFilter,
	ftsAvailable bool,
	perFactLimit int,
) factSearchResult {
	addMatches := func(result *factSearchResult, matches []domain.Memory, applyThreshold bool) {
		for _, match := range matches {
			result.candidates = append(result.candidates, existingMemoryCandidate{
				applyThreshold: applyThreshold,
				memory:         match,
			})
		}
	}

	if s.embedder == nil && s.autoModel == "" {
		var (
			kwErr     error
			kwMatches []domain.Memory
			result    factSearchResult
		)
		result.attempts++
		if ftsAvailable {
			kwMatches, kwErr = s.memories.FTSSearch(ctx, fact, filter, perFactLimit)
		} else {
			kwMatches, kwErr = s.memories.KeywordSearch(ctx, fact, filter, perFactLimit)
		}
		if kwErr != nil {
			if errors.Is(kwErr, domain.ErrFTSSearchTruncated) {
				result.fatalErr = kwErr
			}
			slog.Warn("gatherExistingMemories: keyword/FTS search failed for fact, skipping", "fact_len", len(fact), "err", kwErr)
			return result
		}
		result.successes++
		addMatches(&result, kwMatches, false)
		return result
	}

	result := factSearchResult{}

	// Leg 1: Vector search.
	var (
		vecLegOK   bool
		vecMatches []domain.Memory
	)
	if s.autoModel != "" {
		result.attempts++
		var vecErr error
		vecMatches, vecErr = s.memories.AutoVectorSearch(ctx, fact, filter, perFactLimit)
		if vecErr != nil {
			slog.Warn("gatherExistingMemories: auto vector search failed for fact, continuing with keyword leg", "fact_len", len(fact), "err", vecErr)
		} else {
			result.successes++
			vecLegOK = true
		}
	} else {
		result.attempts++
		vec, embedErr := s.embedder.Embed(ctx, fact)
		if embedErr != nil {
			slog.Warn("gatherExistingMemories: embed failed for fact, continuing with keyword leg", "fact_len", len(fact), "err", embedErr)
		} else {
			var vecErr error
			vecMatches, vecErr = s.memories.VectorSearch(ctx, vec, filter, perFactLimit)
			if vecErr != nil {
				slog.Warn("gatherExistingMemories: vector search failed for fact, continuing with keyword leg", "fact_len", len(fact), "err", vecErr)
			} else {
				result.successes++
				vecLegOK = true
			}
		}
	}
	addMatches(&result, vecMatches, true)

	// Leg 2: FTS / keyword search — catches exact terms that vector search may miss.
	result.attempts++
	var (
		kwErr     error
		kwMatches []domain.Memory
	)
	if ftsAvailable {
		kwMatches, kwErr = s.memories.FTSSearch(ctx, fact, filter, perFactLimit)
	} else {
		kwMatches, kwErr = s.memories.KeywordSearch(ctx, fact, filter, perFactLimit)
	}
	if kwErr != nil {
		if errors.Is(kwErr, domain.ErrFTSSearchTruncated) {
			result.fatalErr = kwErr
		}
		slog.Warn("gatherExistingMemories: keyword/FTS search failed for fact, skipping", "fact_len", len(fact), "err", kwErr)
	} else {
		result.successes++
		addMatches(&result, kwMatches, false)
	}

	// If neither leg succeeded for this fact, log it clearly.
	if !vecLegOK && kwErr != nil {
		slog.Error("gatherExistingMemories: both search legs failed for fact", "fact_len", len(fact), "err", kwErr)
	}

	return result
}

// addAllFacts adds all facts as new insights when no existing memories are
// found (i.e., all facts are guaranteed new). Called only when gatherExistingMemories returns empty.
func (s *IngestService) addAllFacts(ctx context.Context, agentName, agentID, appID, sessionID string, facts []ExtractedFact, provenance factProvenance) ([]MemoryChange, int, error) {
	var changes []MemoryChange
	var warnings int
	for _, fact := range facts {
		id, err := s.addInsight(ctx, agentName, agentID, appID, sessionID, fact.Text, fact.Tags, provenance.apply(metadataForExtractedFact(fact)))
		if err != nil {
			slog.Warn("failed to add fact", "err", err, "fact_len", len(fact.Text))
			warnings++
			continue
		}
		changes = append(changes, MemoryChange{Type: MemoryChangeAdd, MemoryID: id})
	}
	return changes, warnings, nil
}

func insightIDsFromChanges(changes []MemoryChange) []string {
	ids := make([]string, 0, len(changes))
	for _, change := range changes {
		if change.MemoryID == "" {
			continue
		}
		if change.Type == MemoryChangeAdd || change.Type == MemoryChangeUpdate {
			ids = append(ids, change.MemoryID)
		}
	}
	return ids
}

// addInsight creates a new insight memory with the given content and tags.
func (s *IngestService) addInsight(ctx context.Context, agentName, agentID, appID, sessionID, content string, tags []string, metadata json.RawMessage) (string, error) {
	if len(tags) > maxTags {
		tags = tags[:maxTags]
	}

	var embedding []float32
	if s.autoModel == "" && s.embedder != nil {
		var err error
		embedding, err = s.embedder.Embed(ctx, content)
		if err != nil {
			return "", fmt.Errorf("embed insight: %w", err)
		}
	}

	now := time.Now()
	m := &domain.Memory{
		ID:         uuid.New().String(),
		Content:    content,
		MemoryType: domain.TypeInsight,
		Source:     agentName,
		AgentID:    agentID,
		AppID:      appID,
		SessionID:  sessionID,
		Embedding:  embedding,
		Tags:       tags,
		Metadata:   metadata,
		State:      domain.StateActive,
		Version:    1,
		UpdatedBy:  agentName,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	writeStart := time.Now()
	err := s.memories.Create(ctx, m)
	metrics.MemoryWriteDuration.WithLabelValues("create", metricStatus(err)).Observe(time.Since(writeStart).Seconds())
	if err != nil {
		return "", fmt.Errorf("create insight: %w", err)
	}
	return m.ID, nil
}

// updateInsight archives the old memory and creates a new one atomically (append-new + archive-old model).
func (s *IngestService) updateInsight(ctx context.Context, agentName, agentID, appID, sessionID, oldID, newContent string, tags []string, metadata json.RawMessage) (string, error) {
	if len(tags) > maxTags {
		tags = tags[:maxTags]
	}

	newID := uuid.New().String()

	var embedding []float32
	if s.autoModel == "" && s.embedder != nil {
		var err error
		embedding, err = s.embedder.Embed(ctx, newContent)
		if err != nil {
			return "", fmt.Errorf("embed updated insight: %w", err)
		}
	}

	now := time.Now()
	// Create new memory object.
	m := &domain.Memory{
		ID:         newID,
		Content:    newContent,
		MemoryType: domain.TypeInsight,
		Source:     agentName,
		AgentID:    agentID,
		AppID:      appID,
		SessionID:  sessionID,
		Embedding:  embedding,
		Tags:       tags,
		Metadata:   metadata,
		State:      domain.StateActive,
		Version:    1,
		UpdatedBy:  agentName,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	writeStart := time.Now()
	err := s.memories.ArchiveAndCreate(ctx, oldID, newID, m)
	metrics.MemoryWriteDuration.WithLabelValues("archive_and_create", metricStatus(err)).Observe(time.Since(writeStart).Seconds())
	if err != nil {
		return "", fmt.Errorf("archive and create for %s: %w", oldID, err)
	}
	return newID, nil
}

// StripInjectedContext removes <relevant-memories>...</relevant-memories> tags from messages.
func StripInjectedContext(messages []IngestMessage) []IngestMessage {
	return stripInjectedContext(messages)
}

func stripInjectedContext(messages []IngestMessage) []IngestMessage {
	result := make([]IngestMessage, 0, len(messages))
	for _, msg := range messages {
		cleaned := stripMemoryTags(msg.Content)
		cleaned = strings.TrimSpace(cleaned)
		if cleaned != "" {
			result = append(result, IngestMessage{Role: msg.Role, Content: cleaned, Seq: msg.Seq})
		}
	}
	return result
}

// stripMemoryTags removes <relevant-memories>...</relevant-memories> from text.
func stripMemoryTags(s string) string {
	for {
		start := strings.Index(s, "<relevant-memories>")
		if start == -1 {
			break
		}
		end := strings.Index(s, "</relevant-memories>")
		if end == -1 {
			// Malformed tag, remove from start to end.
			s = s[:start]
			break
		}
		s = s[:start] + s[end+len("</relevant-memories>"):]
	}
	return s
}

// formatConversation formats messages into a conversation string for LLM.
func formatConversation(messages []IngestMessage) string {
	var sb strings.Builder
	for _, msg := range messages {
		role := msg.Role
		if r, _ := utf8.DecodeRuneInString(role); r != utf8.RuneError {
			role = strings.ToUpper(string(r)) + role[utf8.RuneLen(r):]
		}
		sb.WriteString(role)
		sb.WriteString(": ")
		sb.WriteString(msg.Content)
		sb.WriteString("\n\n")
	}
	return strings.TrimSpace(sb.String())
}

// parseIntID parses a string integer ID, returning -1 on failure.
func parseIntID(s string) int {
	id, err := strconv.Atoi(s)
	if err != nil {
		return -1
	}
	return id
}

// truncateRunes truncates s to at most maxRunes characters (not bytes),
// appending "..." if truncation occurred. Safe for multi-byte UTF-8.
func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func metricStatus(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}
