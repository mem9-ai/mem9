package handler

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-sql-driver/mysql"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/service"
)

const (
	defaultPinnedCandidateLimit  = 5
	defaultInsightCandidateLimit = 10
	defaultSessionCandidateLimit = 10
	defaultPinnedKeepMax         = 2
	defaultPinnedMinConfidence   = 70
	defaultMixedMinConfidence    = 65
	enumerationMinConfidence     = 55
	enumerationMaxBudget         = 20
	enumerationBudgetMultiplier  = 2
	enumerationCandidateLimit    = 24
	enumerationFetchMultiplier   = 4
	enumerationSecondHopTopN     = 5
	enumerationPinnedKeepMax     = 1
	enumerationAdjacentTurnTopN  = 12
	richTopFetchMultiplier       = 4
	richTopSecondHopTopN         = 5
	sessionAdjacentTurnTopN      = 4
	sessionAdjacentTurnRadius    = 1
	balancedSelectionRounds      = 2
	defaultConfidenceGapStop     = 18
	recallRRFMaxScore            = 2.0 / 61.0
)

var (
	answerAcronymRe              = regexp.MustCompile(`\b[A-Z]{2,}(?:[+-][A-Z0-9]+)*\b`)
	answerNumberRe               = regexp.MustCompile(`\b\d+\b`)
	answerYearRe                 = regexp.MustCompile(`\b(?:19|20)\d{2}\b`)
	answerMonthNameRe            = regexp.MustCompile(`\b(?:january|february|march|april|may|june|july|august|september|october|november|december)\b`)
	answerWeekdayNameRe          = regexp.MustCompile(`\b(?:monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b`)
	answerSeasonNameRe           = regexp.MustCompile(`\b(?:spring|summer|fall|autumn|winter)\b`)
	answerTitleCaseRe            = regexp.MustCompile(`\b[A-Z][a-z]+(?:['-][A-Za-z]+)*(?:\s+[A-Z][a-z]+(?:['-][A-Za-z]+)*)*\b`)
	answerLocationCueRe          = regexp.MustCompile(`\b(?:in|at|from|to|near|around|outside|inside)\s+[A-Z][A-Za-z]+(?:\s+[A-Z][A-Za-z]+){0,2}\b`)
	answerCountWordRe            = regexp.MustCompile(`\b(?:one|two|three|four|five|six|seven|eight|nine|ten|couple|few|several)\b`)
	answerQuotedOrCJKQuotedRe    = regexp.MustCompile(`"[^"]+"|“[^”]+”|「[^」]+」|『[^』]+』|《[^》]+》`)
	answerCNCountRe              = regexp.MustCompile(`[零一二三四五六七八九十百千万两\d]+`)
	answerCNTimeRe               = regexp.MustCompile(`\d{4}年|\d{1,2}月|\d{1,2}[日号]|\d{1,2}点`)
	answerCNLocationSuffixRe     = regexp.MustCompile(`(?:在|位于|来自|住在)[^，。；,.!?]{1,24}(?:市|省|区|县|州|国|路|街|镇|村|湾|岛)`)
	answerCNLocationVerbRe       = regexp.MustCompile(`(?:在|位于|来自|住在)[^，。；,.!?]{1,12}(?:办公|工作|居住|生活|定居|出生|上班|读书|学习)`)
	answerCNLocationDirectRe     = regexp.MustCompile(`^(?:位于|来自|住在|在)[\p{Han}A-Za-z0-9·]{1,12}$`)
	answerCNCountWordRe          = regexp.MustCompile(`(?:一次|两次|三次|四次|五次|几次|多少次|多个|几个|若干)`)
	answerCNListCueRe            = regexp.MustCompile(`[\p{Han}\dA-Za-z](?:和|及|以及)[\p{Han}\dA-Za-z]`)
	answerStandaloneCJKNameRe    = regexp.MustCompile(`^[\p{Han}·]{2,12}$`)
	answerRelativeTimeRe         = regexp.MustCompile(`(?i)\b(?:yesterday|today|tomorrow|last\s+(?:night|week|weekend|month|year|summer|winter|spring|fall|autumn|friday|saturday|sunday|monday|tuesday|wednesday|thursday)|next\s+(?:week|weekend|month|year|summer|winter|spring|fall|autumn|friday|saturday|sunday|monday|tuesday|wednesday|thursday)|this\s+(?:week|weekend|month|year|summer|winter|spring|fall|autumn)|\d+\s+(?:day|days|week|weeks|month|months|year|years)\s+ago|in\s+\d+\s+(?:day|days|week|weeks|month|months|year|years)|the\s+(?:past\s+)?(?:week|weekend))\b`)
	answerCNRelativeTimeRe       = regexp.MustCompile(`(?:昨天|今天|明天|前天|后天|上周|下周|本周|这周|上个月|下个月|这个月|本月|去年|今年|明年|上周[一二三四五六日天]|下周[一二三四五六日天]|周末|上个周末|下个周末|春天|夏天|秋天|冬天)`)
	answerAnchoredPeriodRe       = regexp.MustCompile(`(?i)\b(?:the\s+)?(?:week|weekend|month|year|summer|winter|spring|fall|autumn)\s+(?:before|after)\b`)
	answerFutureCueRe            = regexp.MustCompile(`(?i)\b(?:will|planning|plan|plans|planned|thinking about|going to|gonna|scheduled|upcoming|next\s+(?:week|weekend|month|year|summer|winter|spring|fall|autumn))\b|(?:计划|打算|准备|将要|将会|下周|下个月|明年)`)
	answerPastCueRe              = regexp.MustCompile(`(?i)\b(?:went|had|did|got|was|were|happened|previously|earlier|ago|last\s+(?:week|weekend|month|year|summer|winter|spring|fall|autumn|friday|saturday|sunday|monday|tuesday|wednesday|thursday))\b|(?:之前|以前|当时|去了|发生了|上周|上个月|去年|昨天|前天)`)
	answerGenericFrequencyRe     = regexp.MustCompile(`(?i)\b(?:usually|often|generally|typically|normally|once or twice a year|twice a year|every year|each year)\b`)
	answerDurationUnitRe         = regexp.MustCompile(`(?i)\b(?:minute|minutes|hour|hours|day|days|week|weeks|month|months|year|years)\b|(?:分钟|小时|天|周|星期|个月|月|年)`)
	answerDurationPhraseRe       = regexp.MustCompile(`(?i)\b(?:for\s+)?(?:about|around|approximately|roughly|almost|nearly|over|under|more than|less than|at least)?\s*(?:\d+|a|an|one|two|three|four|five|six|seven|eight|nine|ten|couple|few|several)\s+(?:minute|minutes|hour|hours|day|days|week|weeks|month|months|year|years)\b|(?:[零一二三四五六七八九十百千万两\d]+(?:分钟|小时|天|周|星期|个月|月|年))`)
	answerSinceCueRe             = regexp.MustCompile(`(?i)\b(?:since|starting|started|began|beginning|from\s+\w+\s+\d{4})\b|(?:自从|从.*开始)`)
	answerExplicitFrequencyRe    = regexp.MustCompile(`(?i)\b(?:once|twice|thrice|\d+\s+times|one time|two times|three times|multiple times|several times|every day|every week|every month|every year|daily|weekly|monthly|yearly|once a day|twice a day|multiple times a day|once or twice a year|twice a year|on weekends|every weekend|rarely|seldom)\b|(?:每天|每周|每月|每年|一次|两次|三次|多次|经常)`)
	answerNegationRe             = regexp.MustCompile(`(?i)\b(?:did not|didn't|never|no longer|not\b)\b|(?:没有|没|未)`)
	recallLeadingBracketRunRe    = regexp.MustCompile(`^(?:\[[^\]\n]{0,160}\]\s*)+`)
	recallSpeakerTagRe           = regexp.MustCompile(`(?i)\[speaker:([^\]]+)\]`)
	recallImageCaptionTagRe      = regexp.MustCompile(`(?is)\[image-caption:[^\]]+\]`)
	recallTemporalTokenRe        = regexp.MustCompile(`\b(?:19|20)\d{2}\b|\b(?:january|february|march|april|may|june|july|august|september|october|november|december|monday|tuesday|wednesday|thursday|friday|saturday|sunday|spring|summer|fall|autumn|winter)\b|(?:\d{4}年|\d{1,2}月|昨天|今天|明天|上周|下周|去年|今年|明年|春天|夏天|秋天|冬天)`)
	recallEnumerationPluralRe    = regexp.MustCompile(`\b(?:activities|books|events|items|pets|names|artists|bands|places|countries|movies|songs|games|restaurants|authors|albums|hobbies|shows|concerts|goals|projects|fields|ways|instruments|dishes|recipes)\b`)
	recallEnumerationTypeCueRe   = regexp.MustCompile(`\bwhat\s+(?:type|types|kind|kinds)\s+of\b`)
	recallEnumerationBothCueRe   = regexp.MustCompile(`\b(?:what|which)\b.*\bboth\b`)
	recallEnumerationDoneCueRe   = regexp.MustCompile(`\bwhat\s+(?:has|have)\s+.+\s+done\b`)
	recallEnumerationWaysCueRe   = regexp.MustCompile(`(?i)\b(?:in what ways|what ways)\b`)
	recallSpeakerUtteranceRe     = regexp.MustCompile(`(?i)^what did\s+([a-z][a-z'-]*)\s+say\b`)
	recallSubjectAuxSpeakerRe    = regexp.MustCompile(`(?i)\b(?:did|does|do|was|were|is|are|has|have|had|will|would|can|could|should)\s+([a-z][a-z'-]*)\b`)
	recallSubjectAuxMultiRe      = regexp.MustCompile(`(?i)\b(?:did|does|do|was|were|is|are|has|have|had|will|would|can|could|should)\s+(?:both\s+)?[a-z][a-z'-]*(?:\s+and\s+[a-z][a-z'-]*)+\b`)
	recallSelfFactQuestionRe     = regexp.MustCompile(`(?i)(?:\bidentity\b|\brelationship status\b|\bsingle\b|\bmarried\b|\bengaged\b)`)
	recallVisualQuestionRe       = regexp.MustCompile(`(?i)\b(?:photo|picture|painting|drawing|poster|sign|bowl|pot|mug|flowers?|tattoo|desk|bookcase|console|landscape|scene)\b`)
	recallQuotedTextArtifactRe   = regexp.MustCompile(`(?i)\b(?:sign|poster|posters|note|notes|letter|letters|message|messages|text|caption)\b`)
	recallTextActionRe           = regexp.MustCompile(`(?i)\b(?:say|says|said|read|reads|written|write|writes)\b`)
	recallCoverageEnglishTokenRe = regexp.MustCompile(`\b[a-z][a-z0-9'-]{3,}\b`)
	recallCoverageCJKTokenRe     = regexp.MustCompile(`[\p{Han}]{2,6}`)
	recallCoverageSpaceRe        = regexp.MustCompile(`\s+`)
	recallInferenceStatusRe      = regexp.MustCompile(`(?i)\btidb cloud inference:\s*(?:status code|status|http status|http)\s*:?\s*([1-5][0-9]{2})\b`)
)

type recallTemporalIntent int

const (
	recallTemporalIntentAny recallTemporalIntent = iota
	recallTemporalIntentPast
	recallTemporalIntentFuture
)

type recallQueryProfile struct {
	shape            recallQueryShape
	lower            string
	temporalIntent   recallTemporalIntent
	temporalTokens   []string
	targetSpeaker    string
	subjectSpeaker   string
	focusTokens      []string
	repeatCountQuery bool
	durationQuery    bool
	frequencyQuery   bool
	selfFactQuestion bool
	visualQuestion   bool
	quotedQuestion   bool
}

type recallQueryShape int

const (
	recallQueryShapeGeneral recallQueryShape = iota
	recallQueryShapeEntity
	recallQueryShapeCount
	recallQueryShapeTime
	recallQueryShapeLocation
	recallQueryShapeEnumeration
	recallQueryShapeExact
)

type recallSelectionStats struct {
	mode                   string
	insightSelected        int
	sessionSelected        int
	coverageTokenCount     int
	coverageFirstPassCount int
	backfillCount          int
}

type recallBranchResult struct {
	name     string
	duration time.Duration
	err      error
}

type recallErrorClassification struct {
	class          string
	source         string
	retryable      bool
	upstreamStatus int
}

func (s *Server) defaultConfidenceRecallSearch(
	ctx context.Context,
	auth *domain.AuthInfo,
	svc resolvedSvc,
	filter domain.MemoryFilter,
) ([]domain.Memory, int, error) {
	start := time.Now()
	profile := buildRecallQueryProfile(filter.Query)
	budget := effectiveRecallBudget(profile.shape, filter.Limit)
	if budget <= 0 {
		return []domain.Memory{}, 0, nil
	}

	pinnedFilter := filter
	pinnedFilter.MemoryType = string(domain.TypePinned)
	pinnedFilter.Limit = recallCandidateLimit(profile.shape, service.RecallSourcePinned)

	insightFilter := filter
	insightFilter.MemoryType = string(domain.TypeInsight)
	insightFilter.Limit = recallCandidateLimit(profile.shape, service.RecallSourceInsight)

	sessionFilter := filter
	sessionFilter.Limit = recallCandidateLimit(profile.shape, service.RecallSourceSession)

	var (
		pinnedCandidates  []service.RecallCandidate
		insightCandidates []service.RecallCandidate
		sessionCandidates []service.RecallCandidate
		pinnedResult      = recallBranchResult{name: string(service.RecallSourcePinned)}
		insightResult     = recallBranchResult{name: string(service.RecallSourceInsight)}
		sessionResult     = recallBranchResult{name: string(service.RecallSourceSession)}
	)

	groupCtx, cancelGroup := context.WithCancelCause(ctx)
	defer cancelGroup(nil)
	var group sync.WaitGroup
	group.Add(3)
	go func() {
		defer group.Done()
		branchCtx, cancelBranch := newRecallBranchContext(groupCtx)
		defer cancelBranch()
		branchStart := time.Now()
		candidates, err := svc.memory.SearchCandidates(branchCtx, pinnedFilter, service.RecallSourcePinned, recallCandidateOptions(profile.shape, false))
		err = normalizeRecallBranchError(branchCtx, err)
		pinnedResult.duration = time.Since(branchStart)
		pinnedResult.err = err
		if err != nil {
			if !recallBranchCanceled(err) {
				cancelGroup(err)
			}
			return
		}
		pinnedCandidates = candidates
	}()
	go func() {
		defer group.Done()
		branchCtx, cancelBranch := newRecallBranchContext(groupCtx)
		defer cancelBranch()
		branchStart := time.Now()
		candidates, err := svc.memory.SearchCandidates(branchCtx, insightFilter, service.RecallSourceInsight, recallCandidateOptions(profile.shape, true))
		err = normalizeRecallBranchError(branchCtx, err)
		insightResult.duration = time.Since(branchStart)
		insightResult.err = err
		if err != nil {
			if !recallBranchCanceled(err) {
				cancelGroup(err)
			}
			return
		}
		insightCandidates = candidates
	}()
	go func() {
		defer group.Done()
		branchCtx, cancelBranch := newRecallBranchContext(groupCtx)
		defer cancelBranch()
		branchStart := time.Now()
		candidates, err := svc.session.SearchCandidates(branchCtx, sessionFilter, service.RecallSourceSession, recallCandidateOptions(profile.shape, false))
		err = normalizeRecallBranchError(branchCtx, err)
		sessionResult.duration = time.Since(branchStart)
		sessionResult.err = err
		if err != nil {
			if !recallBranchCanceled(err) {
				cancelGroup(err)
			}
			return
		}
		sessionCandidates = candidates
	}()
	group.Wait()
	branches := [3]recallBranchResult{pinnedResult, insightResult, sessionResult}
	var partialWarnings []recallWarning
	if observation := memoryListObservationFromContext(ctx); observation != nil {
		observation.recordRecallBranches(branches)
	}

	if primaryErr := recallGenuineFailure(branches); primaryErr != nil {
		s.logConfidenceRecallFailure(ctx, auth, start, primaryErr, branches)
		return nil, 0, primaryErr
	} else if serverDeadlineErr := recallServerDeadlineFailure(ctx, branches); serverDeadlineErr != nil {
		if cancellationErr := recallNonServerCancellationFailure(branches); cancellationErr != nil {
			s.logConfidenceRecallFailure(ctx, auth, start, cancellationErr, branches)
			return nil, 0, cancellationErr
		}
		partialWarnings = recallDeadlineWarnings(branches)
		if len(partialWarnings) > 0 && recallHasSuccessfulBranch(branches) {
			if observation := memoryListObservationFromContext(ctx); observation != nil {
				observation.recordRecallPartial(partialWarnings)
			}
		} else {
			s.logConfidenceRecallFailure(ctx, auth, start, serverDeadlineErr, branches)
			return nil, 0, serverDeadlineErr
		}
	} else if ctx.Err() != nil {
		s.logConfidenceRecallFailure(ctx, auth, start, ctx.Err(), branches)
		return nil, 0, ctx.Err()
	} else if err := recallCancellationFailure(branches); err != nil {
		s.logConfidenceRecallFailure(ctx, auth, start, err, branches)
		return nil, 0, err
	}

	pinnedCandidates = applyRecallConfidence(profile, pinnedCandidates)
	insightCandidates = applyRecallConfidence(profile, insightCandidates)
	sessionCandidates = applyRecallConfidence(profile, sessionCandidates)

	selectionStart := time.Now()
	pinned, seen := selectPinnedRecallCandidates(profile, budget, pinnedCandidates)
	mixed, cutoffReason, stats := selectMixedRecallCandidates(profile, budget-len(pinned), append(insightCandidates, sessionCandidates...), seen)
	selectionDuration := time.Since(selectionStart)

	memories := finalizeRecallContext(append(pinned, mixed...), sessionCandidates, filter.Query)
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	message := "confidence recall search"
	level := slog.LevelInfo
	if len(partialWarnings) > 0 {
		message = "confidence recall search partial"
		level = slog.LevelWarn
	}
	attrs := []any{
		"cluster_id", logsafe.ClusterIDForTenant(auth.ClusterID, auth.TenantID),
		"query_len", len(filter.Query),
		"shape", recallQueryShapeLabel(profile.shape),
		"selection_mode", stats.mode,
		"requested_limit", filter.Limit,
		"effective_budget", budget,
		"pinned_candidates", len(pinnedCandidates),
		"insight_candidates", len(insightCandidates),
		"session_candidates", len(sessionCandidates),
		"pinned_selected", len(pinned),
		"insight_selected", stats.insightSelected,
		"session_selected", stats.sessionSelected,
		"coverage_token_count", stats.coverageTokenCount,
		"coverage_first_pass_selected", stats.coverageFirstPassCount,
		"backfill_selected", stats.backfillCount,
		"returned", len(memories),
		"cutoff_reason", cutoffReason,
		"pinned_ms", pinnedResult.duration.Milliseconds(),
		"insight_ms", insightResult.duration.Milliseconds(),
		"session_ms", sessionResult.duration.Milliseconds(),
		"pinned_outcome", recallBranchOutcome(pinnedResult.err),
		"insight_outcome", recallBranchOutcome(insightResult.err),
		"session_outcome", recallBranchOutcome(sessionResult.err),
		"partial", len(partialWarnings) > 0,
		"selection_ms", selectionDuration.Milliseconds(),
		"total_ms", time.Since(start).Milliseconds(),
	}
	if budget, ok := recallBudgetFromContext(ctx); ok {
		attrs = append(attrs,
			"budget_ms", budget.total.Milliseconds(),
			"response_reserve_ms", budget.responseReserve.Milliseconds(),
		)
	}
	logger.Log(ctx, level, message, attrs...)
	return memories, len(memories), nil
}

func recallServerDeadlineFailure(ctx context.Context, branches [3]recallBranchResult) error {
	if err := recallServerDeadlineFromContext(ctx); err != nil {
		return err
	}
	for _, branch := range branches {
		if isRecallServerDeadline(branch.err) {
			return branch.err
		}
	}
	return nil
}

func recallGenuineFailure(branches [3]recallBranchResult) error {
	for _, branch := range branches {
		if branch.err != nil && !recallBranchCanceled(branch.err) {
			return branch.err
		}
	}
	return nil
}

func recallCancellationFailure(branches [3]recallBranchResult) error {
	for _, branch := range branches {
		if branch.err != nil {
			return branch.err
		}
	}
	return nil
}

func recallNonServerCancellationFailure(branches [3]recallBranchResult) error {
	for _, branch := range branches {
		if branch.err != nil && recallBranchCanceled(branch.err) && !isRecallServerDeadline(branch.err) {
			return branch.err
		}
	}
	return nil
}

func recallHasSuccessfulBranch(branches [3]recallBranchResult) bool {
	for _, branch := range branches {
		if branch.err == nil {
			return true
		}
	}
	return false
}

func recallDeadlineWarnings(branches [3]recallBranchResult) []recallWarning {
	warnings := make([]recallWarning, 0, len(branches))
	for _, branch := range branches {
		if isRecallServerDeadline(branch.err) {
			warnings = append(warnings, recallWarning{
				Code:   recallBranchDeadlineCode,
				Branch: branch.name,
			})
		}
	}
	return warnings
}

func (s *Server) logConfidenceRecallFailure(
	ctx context.Context,
	auth *domain.AuthInfo,
	start time.Time,
	primaryErr error,
	branches [3]recallBranchResult,
) {
	primaryBranch := recallPrimaryBranch(primaryErr, branches)
	primaryCause := primaryErr
	cancelOrigin := "none"
	if ctxErr := ctx.Err(); ctxErr != nil && recallBranchCanceled(primaryErr) {
		primaryBranch = "request"
		primaryCause = ctxErr
		if serverDeadlineErr := recallServerDeadlineFromContext(ctx); serverDeadlineErr != nil {
			primaryCause = serverDeadlineErr
		}
		switch {
		case errors.Is(ctxErr, context.DeadlineExceeded):
			cancelOrigin = "deadline"
		case errors.Is(ctxErr, context.Canceled):
			cancelOrigin = "client"
		}
	} else if recallHasCanceledSibling(primaryBranch, branches) {
		cancelOrigin = "sibling_failure"
	}
	classification := classifyRecallError(primaryCause)
	clientCanceled := cancelOrigin == "client" && isClientCanceledRequest(ctx, primaryCause)
	if clientCanceled {
		classification.class, classification.source, classification.retryable = clientCanceledClassification()
	} else if isRecallServerDeadline(primaryCause) {
		classification.class = "server_deadline_exceeded"
		classification.source = "server_budget"
		classification.retryable = true
		cancelOrigin = "server_deadline"
	}

	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	attrs := []slog.Attr{
		slog.String("error_role", "recall_summary"),
		slog.String("cluster_id", logsafe.ClusterIDForTenant(auth.ClusterID, auth.TenantID)),
		slog.String("primary_branch", primaryBranch),
		slog.String("primary_error_class", classification.class),
		slog.String("primary_error_source", classification.source),
		slog.Bool("primary_retryable", classification.retryable),
		slog.Any("canceled_branches", recallCanceledBranches(primaryBranch, branches)),
		slog.String("cancel_origin", cancelOrigin),
		slog.String("cancel_cause", recallCancelCause(ctx, primaryCause, cancelOrigin)),
		slog.String("pinned_outcome", recallBranchOutcome(branches[0].err)),
		slog.Int64("pinned_ms", branches[0].duration.Milliseconds()),
		slog.String("insight_outcome", recallBranchOutcome(branches[1].err)),
		slog.Int64("insight_ms", branches[1].duration.Milliseconds()),
		slog.String("session_outcome", recallBranchOutcome(branches[2].err)),
		slog.Int64("session_ms", branches[2].duration.Milliseconds()),
		slog.Int64("total_ms", time.Since(start).Milliseconds()),
		slog.Any("err", logsafe.Error(primaryErr, auth.ClusterID)),
	}
	if classification.upstreamStatus != 0 {
		attrs = append(attrs, slog.Int("primary_upstream_status", classification.upstreamStatus))
	}
	if budget, ok := recallBudgetFromContext(ctx); ok {
		attrs = append(attrs,
			slog.Int64("budget_ms", budget.total.Milliseconds()),
			slog.Int64("response_reserve_ms", budget.responseReserve.Milliseconds()),
		)
	}
	message := "confidence recall search failed"
	level := slog.LevelError
	if clientCanceled {
		attrs = append(attrs, slog.Int("http_status", statusClientClosedRequest))
		message = "confidence recall search canceled"
		level = slog.LevelInfo
	} else if isRecallServerDeadline(primaryCause) {
		attrs = append(attrs, slog.Int("http_status", http.StatusGatewayTimeout))
		message = "confidence recall search deadline exceeded"
	}
	logger.LogAttrs(ctx, level, message, attrs...)
}

func recallCancelCause(ctx context.Context, err error, origin string) string {
	switch origin {
	case "server_deadline":
		return "server_budget_exhausted"
	case "client":
		return "client_disconnect"
	case "deadline":
		return "request_deadline"
	case "sibling_failure":
		return "branch_failure"
	}
	if isClientCanceledRequest(ctx, err) {
		return "client_disconnect"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "downstream_deadline"
	}
	if errors.Is(err, context.Canceled) {
		return "downstream_cancellation"
	}
	return "none"
}

func recallPrimaryBranch(primaryErr error, branches [3]recallBranchResult) string {
	for _, branch := range branches {
		if branch.err != nil && errors.Is(primaryErr, branch.err) && errors.Is(branch.err, primaryErr) {
			return branch.name
		}
	}
	return "unknown"
}

func recallHasCanceledSibling(primaryBranch string, branches [3]recallBranchResult) bool {
	for _, branch := range branches {
		if branch.name != primaryBranch && recallBranchCanceled(branch.err) {
			return true
		}
	}
	return false
}

func recallCanceledBranches(primaryBranch string, branches [3]recallBranchResult) []string {
	canceled := make([]string, 0, len(branches))
	for _, branch := range branches {
		if branch.name != primaryBranch && recallBranchCanceled(branch.err) {
			canceled = append(canceled, branch.name)
		}
	}
	return canceled
}

func recallBranchCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func recallBranchOutcome(err error) string {
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "failed"
	}
}

func classifyRecallError(err error) recallErrorClassification {
	classification := recallErrorClassification{
		class:  "unknown",
		source: "internal",
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		classification.class = "context_deadline_exceeded"
		classification.source = "request_context"
		classification.retryable = true
		return classification
	case errors.Is(err, context.Canceled):
		classification.class = "context_canceled"
		classification.source = "request_context"
		return classification
	case err == nil:
		return classification
	}

	message := strings.ToLower(err.Error())
	var dbErr *mysql.MySQLError
	errors.As(err, &dbErr)
	switch {
	case strings.Contains(message, "memory limit") && strings.Contains(message, "exceeded") &&
		(strings.Contains(message, "tiflash") || strings.Contains(message, "[flash:")):
		classification.class = "tiflash_memory_limit"
		classification.source = "tiflash"
		classification.retryable = true
	case strings.Contains(message, "tidb cloud inference"):
		classification.class = "inference_http_error"
		classification.source = "inference"
		if matches := recallInferenceStatusRe.FindStringSubmatch(message); len(matches) == 2 {
			if status, parseErr := strconv.Atoi(matches[1]); parseErr == nil {
				classification.upstreamStatus = status
				if status >= http.StatusInternalServerError {
					classification.class = "inference_upstream_5xx"
					classification.retryable = true
				} else if status == http.StatusTooManyRequests {
					classification.retryable = true
				}
			}
		}
	case errors.Is(err, sql.ErrConnDone) || strings.Contains(message, "database is closed"):
		classification.class = "database_closed"
		classification.source = "tenant_database"
		classification.retryable = true
	case dbErr != nil:
		classification.class = "database_error"
		classification.source = "tenant_database"
	case strings.Contains(message, "operation was canceled"):
		classification.class = "database_error"
		classification.source = "tenant_database"
		classification.retryable = true
	}
	return classification
}

func (s *Server) singlePoolConfidenceRecallSearch(
	ctx context.Context,
	auth *domain.AuthInfo,
	svc resolvedSvc,
	filter domain.MemoryFilter,
) ([]domain.Memory, int, error) {
	start := time.Now()
	if filter.Query == "" || filter.Limit <= 0 {
		return []domain.Memory{}, 0, nil
	}

	var (
		candidates     []service.RecallCandidate
		err            error
		minConfidence  = defaultMixedMinConfidence
		applyGapCutoff = true
	)

	profile := buildRecallQueryProfile(filter.Query)
	effectiveFilter := filter
	effectiveFilter.Limit = effectiveRecallBudget(profile.shape, filter.Limit)

	candidateStart := time.Now()
	switch filter.MemoryType {
	case string(domain.TypeSession):
		candidates, err = svc.session.SearchCandidates(ctx, effectiveFilter, service.RecallSourceSession, recallCandidateOptions(profile.shape, false))
	case string(domain.TypePinned):
		candidates, err = svc.memory.SearchCandidates(ctx, effectiveFilter, service.RecallSourcePinned, recallCandidateOptions(profile.shape, false))
		minConfidence = defaultPinnedMinConfidence
		applyGapCutoff = false
	case string(domain.TypeInsight):
		candidates, err = svc.memory.SearchCandidates(ctx, effectiveFilter, service.RecallSourceInsight, recallCandidateOptions(profile.shape, true))
	default:
		return []domain.Memory{}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	candidateDuration := time.Since(candidateStart)

	candidates = applyRecallConfidence(profile, candidates)
	var (
		memories     []domain.Memory
		cutoffReason string
		stats        recallSelectionStats
	)
	selectionStart := time.Now()
	if profile.shape == recallQueryShapeEnumeration {
		memories, cutoffReason, stats = selectEnumerationRecallCandidates(profile, effectiveFilter.Limit, candidates, nil)
	} else {
		memories, cutoffReason = selectTopRecallCandidates(profile.shape, effectiveFilter.Limit, minConfidence, applyGapCutoff, candidates, nil)
		stats.mode = "top"
	}
	selectionDuration := time.Since(selectionStart)
	memories = finalizeRecallContext(memories, candidates, filter.Query)

	pinnedSelected := 0
	if filter.MemoryType == string(domain.TypePinned) {
		pinnedSelected = len(memories)
	}
	slog.InfoContext(ctx, "single-pool confidence recall",
		"cluster_id", logsafe.ClusterIDForTenant(auth.ClusterID, auth.TenantID),
		"query_len", len(filter.Query),
		"shape", recallQueryShapeLabel(profile.shape),
		"selection_mode", stats.mode,
		"memory_type", filter.MemoryType,
		"requested_limit", filter.Limit,
		"effective_budget", effectiveFilter.Limit,
		"candidates", len(candidates),
		"pinned_selected", pinnedSelected,
		"insight_selected", stats.insightSelected,
		"session_selected", stats.sessionSelected,
		"coverage_token_count", stats.coverageTokenCount,
		"coverage_first_pass_selected", stats.coverageFirstPassCount,
		"backfill_selected", stats.backfillCount,
		"returned", len(memories),
		"cutoff_reason", cutoffReason,
		"candidate_ms", candidateDuration.Milliseconds(),
		"selection_ms", selectionDuration.Milliseconds(),
		"total_ms", time.Since(start).Milliseconds(),
	)
	return memories, len(memories), nil
}

func applyRecallConfidence(profile recallQueryProfile, candidates []service.RecallCandidate) []service.RecallCandidate {
	out := make([]service.RecallCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		confidence := buildRecallConfidence(profile, candidate)
		candidate.Memory.Confidence = &confidence
		out = append(out, candidate)
	}
	return out
}

func buildRecallConfidence(profile recallQueryProfile, candidate service.RecallCandidate) int {
	rrfNorm := clampFloat64(candidate.RRFScore/recallRRFMaxScore, 0, 1)
	vecNorm := 0.0
	if candidate.InVector {
		vecNorm = clampFloat64((candidate.VectorSimilarity-0.30)/0.70, 0, 1)
	}

	agreementBonus := 0.0
	if candidate.InVector && candidate.InKeyword {
		agreementBonus = 0.10
	}
	confidenceRaw := 0.55*rrfNorm +
		0.20*vecNorm +
		agreementBonus +
		literalContentEvidenceBonus(profile, candidate) +
		keywordContentEvidenceBonus(profile, candidate) +
		recencyBonus(candidate.Memory.UpdatedAt) +
		answerEvidenceBonus(profile, candidate.Memory) +
		sourcePrior(profile.shape, candidate.SourcePool)

	return int(clampFloat64(confidenceRaw, 0, 1)*100 + 0.5)
}

func literalContentEvidenceBonus(profile recallQueryProfile, candidate service.RecallCandidate) float64 {
	if !candidate.InKeyword {
		return 0
	}

	query := strings.TrimSpace(profile.lower)
	if query == "" {
		return 0
	}

	content, _, _ := recallContentForScoring(candidate.Memory)
	if !strings.Contains(strings.ToLower(content), query) {
		return 0
	}

	if isRecallIdentifierLiteral(query) {
		return 0.35
	}
	if len([]rune(query)) >= 8 && !strings.ContainsAny(query, " \t\r\n?？") {
		return 0.22
	}
	return 0
}

func isRecallIdentifierLiteral(query string) bool {
	if len([]rune(query)) < 8 {
		return false
	}

	hasLetter := false
	hasDigit := false
	hasSeparator := false
	for _, r := range query {
		switch {
		case unicode.IsLetter(r):
			hasLetter = true
		case unicode.IsDigit(r):
			hasDigit = true
		case r == '-' || r == '_' || r == ':' || r == '.' || r == '/':
			hasSeparator = true
		}
	}
	return hasLetter && hasDigit && hasSeparator
}

func keywordContentEvidenceBonus(profile recallQueryProfile, candidate service.RecallCandidate) float64 {
	if !candidate.InKeyword || candidate.InVector || candidate.SourcePool != service.RecallSourceInsight {
		return 0
	}
	if profile.shape != recallQueryShapeGeneral {
		return 0
	}

	queryTokens := looseRecallQueryTokens(profile.lower)
	if len(queryTokens) == 0 {
		return 0
	}
	matchCount := recallExactTokenMatchCount(candidate.Memory, queryTokens)
	if len(queryTokens) == 1 && matchCount == 1 {
		return 0.22
	}
	if len(queryTokens) > 1 && matchCount >= 2 && matchCount*2 >= len(queryTokens) {
		return 0.22
	}
	return 0
}

func looseRecallQueryTokens(query string) []string {
	spanish := isSpanishRecallQuestion(query)
	var tokens []string
	seen := make(map[string]struct{})
	var current strings.Builder
	flush := func() {
		if current.Len() == 0 {
			return
		}
		token := strings.ToLower(current.String())
		current.Reset()
		if len(token) < 2 || isRecallCoverageStopword(token) || isLooseRecallQueryStopword(token) || (spanish && isSpanishRecallQueryStopword(token)) {
			return
		}
		if _, exists := seen[token]; exists {
			return
		}
		seen[token] = struct{}{}
		tokens = append(tokens, token)
	}

	for _, r := range query {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			current.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return tokens
}

func isLooseRecallQueryStopword(token string) bool {
	switch token {
	case "a", "an", "and", "are", "as", "at", "be", "by", "for", "from", "how", "if", "in", "is", "me", "not", "of", "on", "or", "say", "says", "said", "tell", "the", "to", "was", "were", "whether", "who", "whom", "whose", "why":
		return true

	default:
		return false
	}
}

// Keep words such as English "son" meaningful outside Spanish questions.
func isSpanishRecallQuestion(query string) bool {
	lower := strings.ToLower(strings.TrimSpace(query))
	return strings.HasPrefix(lower, "¿") || hasAnyPrefix(lower,
		"qué ", "que ", "cuál ", "cual ", "cuáles ", "cuales ", "cómo ", "como ",
		"cuándo ", "cuando ", "dónde ", "donde ", "adónde ", "adonde ",
		"quién ", "quien ", "quiénes ", "quienes ", "cuánto ", "cuanto ", "cuánta ", "cuanta ",
		"cuántos ", "cuantos ", "cuántas ", "cuantas ", "por qué ", "por que ", "en qué ", "en que ", "a qué ", "a que ")
}

func isSpanishRecallQueryStopword(token string) bool {
	switch token {
	case "qué", "que", "cuál", "cual", "cuáles", "cuales", "cómo", "como", "cuándo", "cuando", "dónde", "donde", "quién", "quien", "quiénes", "quienes", "el", "la", "los", "las", "un", "una", "unos", "unas", "de", "del", "al", "en", "con", "por", "para", "su", "sus", "se", "es", "son", "y", "o":
		return true
	default:
		return false
	}
}

// recallCoverageWordTokens keeps accented Latin words intact. Go regexp word
// boundaries are ASCII-only, so using them splits e.g. devolución into devoluci.
// Keep the existing four-letter minimum and the separate Han coverage path.
func recallCoverageWordTokens(content string) []string {
	ascii := true
	for i := 0; i < len(content); i++ {
		if content[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return recallCoverageEnglishTokenRe.FindAllString(content, -1)
	}
	var tokens []string
	start := -1
	length := 0
	valid := false
	flush := func(end int) {
		// The original trailing word boundary excludes punctuation suffixes.
		for start >= 0 && end > start && (content[end-1] == '-' || content[end-1] == '\'') {
			end--
			length--
		}
		if start >= 0 && valid && length >= 4 {
			tokens = append(tokens, content[start:end])
		}
		start, length, valid = -1, 0, false
	}
	for i, r := range content {
		if unicode.In(r, unicode.Latin) || (r >= '0' && r <= '9') || unicode.IsMark(r) || r == '_' || r == '\'' || r == '-' {
			if (r == '-' || r == '\'') && start >= 0 && !valid {
				flush(i)
				continue
			}
			if start < 0 && (r == '\'' || r == '-') {
				continue
			}
			if start < 0 {
				start, valid = i, unicode.In(r, unicode.Latin) && unicode.IsLower(r)
			}
			if !((unicode.In(r, unicode.Latin) && unicode.IsLower(r)) || (r >= '0' && r <= '9') || unicode.IsMark(r) || r == '\'' || r == '-') {
				valid = false
			}
			if !unicode.IsMark(r) {
				length++
			}
		} else {
			flush(i)
		}
	}
	flush(len(content))
	return tokens
}

func recallExactTokenMatchCount(memory domain.Memory, queryTokens []string) int {
	if len(queryTokens) == 0 {
		return 0
	}
	content, _, _ := recallContentForScoring(memory)
	contentTokens := make(map[string]struct{})
	for _, match := range recallCoverageWordTokens(strings.ToLower(content)) {
		contentTokens[match] = struct{}{}
	}
	for _, match := range recallCoverageCJKTokenRe.FindAllString(content, -1) {
		contentTokens[match] = struct{}{}
	}

	matches := 0
	for _, token := range queryTokens {
		if _, exists := contentTokens[token]; exists {
			matches++
		}
	}
	return matches
}

func selectPinnedRecallCandidates(
	profile recallQueryProfile,
	budget int,
	candidates []service.RecallCandidate,
) ([]domain.Memory, map[string]struct{}) {
	if budget <= 0 {
		return []domain.Memory{}, map[string]struct{}{}
	}

	keepMax := pinnedKeepMax(profile.shape)
	if isRecallIdentifierLiteral(profile.lower) {
		keepMax = budget
	}
	selected, _ := selectTopRecallCandidates(profile.shape, minInt(keepMax, budget), defaultPinnedMinConfidence, false, candidates, nil)
	seen := make(map[string]struct{}, len(selected))
	for _, mem := range selected {
		seen[recallMemoryKey(mem)] = struct{}{}
	}
	return selected, seen
}

func selectMixedRecallCandidates(
	profile recallQueryProfile,
	budget int,
	candidates []service.RecallCandidate,
	seen map[string]struct{},
) ([]domain.Memory, string, recallSelectionStats) {
	if profile.shape == recallQueryShapeGeneral && isSpanishOverviewQuestion(profile.lower) {
		return selectSpanishOverviewCandidates(profile, budget, candidates, seen)
	}
	if profile.shape == recallQueryShapeEnumeration {
		return selectEnumerationRecallCandidates(profile, budget, candidates, seen)
	}
	if shouldUseBalancedTopSelection(profile.shape) {
		return selectBalancedRecallCandidates(profile, budget, candidates, seen)
	}
	memories, cutoffReason := selectTopRecallCandidates(profile.shape, budget, defaultMixedMinConfidence, true, candidates, seen)
	return memories, cutoffReason, recallSelectionStats{mode: "top"}
}

func effectiveRecallBudget(shape recallQueryShape, requested int) int {
	if requested <= 0 {
		return 0
	}
	if shape != recallQueryShapeEnumeration {
		return requested
	}
	return minInt(requested*enumerationBudgetMultiplier, enumerationMaxBudget)
}

func recallCandidateLimit(shape recallQueryShape, pool service.RecallSourcePool) int {
	if shape == recallQueryShapeEnumeration {
		switch pool {
		case service.RecallSourcePinned:
			return defaultPinnedCandidateLimit
		case service.RecallSourceInsight, service.RecallSourceSession:
			return enumerationCandidateLimit
		}
	}

	switch pool {
	case service.RecallSourcePinned:
		return defaultPinnedCandidateLimit
	case service.RecallSourceInsight:
		return defaultInsightCandidateLimit
	case service.RecallSourceSession:
		return defaultSessionCandidateLimit
	default:
		return defaultSessionCandidateLimit
	}
}

func pinnedKeepMax(shape recallQueryShape) int {
	if shape == recallQueryShapeEnumeration {
		return enumerationPinnedKeepMax
	}
	return defaultPinnedKeepMax
}

func recallCandidateOptions(shape recallQueryShape, enableSecondHop bool) service.RecallCandidateOptions {
	opts := service.RecallCandidateOptions{
		EnableSecondHop: enableSecondHop,
	}
	if shouldExpandAdjacentSessionTurns(shape) {
		opts.EnableAdjacentTurns = true
		opts.AdjacentTurnRadius = sessionAdjacentTurnRadius
		opts.AdjacentTurnTopN = sessionAdjacentTurnTopN
	}
	if shape == recallQueryShapeEnumeration {
		opts.FetchMultiplier = enumerationFetchMultiplier
		opts.EnableAdjacentTurns = true
		opts.AdjacentTurnRadius = sessionAdjacentTurnRadius
		opts.AdjacentTurnTopN = enumerationAdjacentTurnTopN
		if enableSecondHop {
			opts.SecondHopTopN = enumerationSecondHopTopN
		}
		return opts
	}
	if shape == recallQueryShapeExact || shape == recallQueryShapeGeneral {
		opts.FetchMultiplier = richTopFetchMultiplier
		if enableSecondHop {
			opts.SecondHopTopN = richTopSecondHopTopN
		}
	}
	return opts
}

func shouldExpandAdjacentSessionTurns(shape recallQueryShape) bool {
	return shape != recallQueryShapeEnumeration
}

func shouldUseBalancedTopSelection(shape recallQueryShape) bool {
	switch shape {
	case recallQueryShapeExact, recallQueryShapeGeneral:
		return true
	default:
		return false
	}
}

func selectBalancedRecallCandidates(
	profile recallQueryProfile,
	budget int,
	candidates []service.RecallCandidate,
	seen map[string]struct{},
) ([]domain.Memory, string, recallSelectionStats) {
	stats := recallSelectionStats{mode: "balanced"}
	if budget <= 0 {
		return []domain.Memory{}, "budget_exhausted", stats
	}

	deduped := dedupeRecallCandidates(profile.shape, candidates)
	if len(deduped) == 0 {
		return []domain.Memory{}, "no_candidates", stats
	}

	if seen == nil {
		seen = make(map[string]struct{}, minInt(budget, len(deduped)))
	}

	queryTokens := extractRecallQueryTokens(profile.lower)
	coverageSeen := make(map[string]struct{}, 2*minInt(budget, len(deduped)))
	selected := make([]domain.Memory, 0, minInt(budget, len(deduped)))
	cutoffReason := "budget_exhausted"
	lastConfidence := -1

	buckets := splitBalancedBuckets(profile.shape, deduped)
	for round := 0; round < balancedSelectionRounds && len(selected) < budget; round++ {
		progress := false
		for i := range buckets {
			candidate, tokens, ok := nextEnumerationCandidate(&buckets[i].index, buckets[i].candidates, seen, defaultMixedMinConfidence, queryTokens, coverageSeen, nil, false, false, true)
			if !ok {
				continue
			}
			rememberRecallCoverage(tokens, coverageSeen)
			rememberRecallCandidate(candidate, seen, &selected)
			recordRecallSourceSelection(&stats, candidate.SourcePool)
			stats.coverageFirstPassCount++
			lastConfidence = recallConfidenceValue(candidate.Memory)
			progress = true
			if len(selected) >= budget {
				break
			}
		}
		if !progress {
			break
		}
	}

	for _, candidate := range deduped {
		if len(selected) >= budget {
			break
		}
		key := recallMemoryKey(candidate.Memory)
		if _, exists := seen[key]; exists {
			continue
		}

		confidence := recallConfidenceValue(candidate.Memory)
		if confidence < defaultMixedMinConfidence {
			cutoffReason = "min_confidence"
			break
		}
		if lastConfidence >= 0 && lastConfidence-confidence > defaultConfidenceGapStop {
			cutoffReason = "confidence_gap"
			break
		}

		tokens := extractRecallCoverageTokens(candidate.Memory, queryTokens)
		rememberRecallCoverage(tokens, coverageSeen)
		rememberRecallCandidate(candidate, seen, &selected)
		recordRecallSourceSelection(&stats, candidate.SourcePool)
		stats.backfillCount++
		lastConfidence = confidence
	}

	if len(selected) == 0 && cutoffReason == "budget_exhausted" {
		cutoffReason = "no_selected"
	}
	stats.coverageTokenCount = len(coverageSeen)
	return selected, cutoffReason, stats
}

func selectEnumerationRecallCandidates(
	profile recallQueryProfile,
	budget int,
	candidates []service.RecallCandidate,
	seen map[string]struct{},
) ([]domain.Memory, string, recallSelectionStats) {
	stats := recallSelectionStats{mode: "enumeration"}
	if budget <= 0 {
		return []domain.Memory{}, "budget_exhausted", stats
	}

	deduped := dedupeRecallCandidates(profile.shape, candidates)
	if len(deduped) == 0 {
		return []domain.Memory{}, "no_candidates", stats
	}

	if seen == nil {
		seen = make(map[string]struct{}, minInt(budget, len(deduped)))
	}

	queryTokens := extractRecallQueryTokens(profile.lower)
	coverageSeen := make(map[string]struct{}, 2*minInt(budget, len(deduped)))
	selected := make([]domain.Memory, 0, minInt(budget, len(deduped)))
	cutoffReason := "budget_exhausted"

	buckets := splitEnumerationBuckets(deduped)
	progress := true
	for len(selected) < budget && progress {
		progress = false
		for i := range buckets {
			candidate, tokens, ok := nextEnumerationCandidate(&buckets[i].index, buckets[i].candidates, seen, enumerationMinConfidence, queryTokens, coverageSeen, profile.focusTokens, true, profile.repeatCountQuery, true)
			if !ok {
				continue
			}
			rememberRecallCoverage(tokens, coverageSeen)
			rememberRecallCandidate(candidate, seen, &selected)
			recordRecallSourceSelection(&stats, candidate.SourcePool)
			stats.coverageFirstPassCount++
			progress = true
			if len(selected) >= budget {
				break
			}
		}
	}

	for _, candidate := range deduped {
		if len(selected) >= budget {
			break
		}
		key := recallMemoryKey(candidate.Memory)
		if _, exists := seen[key]; exists {
			continue
		}
		confidence := recallConfidenceValue(candidate.Memory)
		if confidence < enumerationMinConfidence {
			cutoffReason = "min_confidence"
			break
		}
		tokens := extractRecallCoverageTokens(candidate.Memory, queryTokens)
		rememberRecallCoverage(tokens, coverageSeen)
		rememberRecallCandidate(candidate, seen, &selected)
		recordRecallSourceSelection(&stats, candidate.SourcePool)
		stats.backfillCount++
	}

	if len(selected) == 0 && cutoffReason == "budget_exhausted" {
		cutoffReason = "no_selected"
	}
	stats.coverageTokenCount = len(coverageSeen)
	return selected, cutoffReason, stats
}

type enumerationBucket struct {
	candidates []service.RecallCandidate
	index      int
}

func splitEnumerationBuckets(candidates []service.RecallCandidate) []enumerationBucket {
	var insight []service.RecallCandidate
	var session []service.RecallCandidate
	var pinned []service.RecallCandidate
	var other []service.RecallCandidate

	for _, candidate := range candidates {
		switch candidate.SourcePool {
		case service.RecallSourceInsight:
			insight = append(insight, candidate)
		case service.RecallSourceSession:
			session = append(session, candidate)
		case service.RecallSourcePinned:
			pinned = append(pinned, candidate)
		default:
			other = append(other, candidate)
		}
	}

	return []enumerationBucket{
		{candidates: insight},
		{candidates: session},
		{candidates: pinned},
		{candidates: other},
	}
}

func splitBalancedBuckets(shape recallQueryShape, candidates []service.RecallCandidate) []enumerationBucket {
	buckets := splitEnumerationBuckets(candidates)
	if shape != recallQueryShapeExact {
		return buckets
	}
	if len(buckets) < 2 {
		return buckets
	}
	return []enumerationBucket{
		buckets[1],
		buckets[0],
		buckets[2],
		buckets[3],
	}
}

func nextEnumerationCandidate(
	index *int,
	candidates []service.RecallCandidate,
	seen map[string]struct{},
	minConfidence int,
	queryTokens map[string]struct{},
	coverageSeen map[string]struct{},
	focusTokens []string,
	requireFocus bool,
	repeatCountQuery bool,
	requireNewCoverage bool,
) (service.RecallCandidate, []string, bool) {
	for *index < len(candidates) {
		candidate := candidates[*index]
		*index++

		key := recallMemoryKey(candidate.Memory)
		if _, exists := seen[key]; exists {
			continue
		}
		if recallConfidenceValue(candidate.Memory) < minConfidence {
			continue
		}
		if requireFocus && len(focusTokens) > 0 && recallFocusMatchCount(candidate.Memory, focusTokens) == 0 {
			continue
		}
		if repeatCountQuery {
			content, temporalDisplay, _ := recallContentForScoring(candidate.Memory)
			lowerContent := strings.ToLower(content)
			if answerGenericFrequencyRe.MatchString(lowerContent) && !hasRecallBodyEventCue(content, temporalDisplay) {
				continue
			}
		}

		tokens := extractRecallCoverageTokens(candidate.Memory, queryTokens)
		if requireNewCoverage && !introducesNewCoverage(tokens, coverageSeen) {
			continue
		}
		return candidate, tokens, true
	}
	return service.RecallCandidate{}, nil, false
}

func rememberRecallCandidate(candidate service.RecallCandidate, seen map[string]struct{}, selected *[]domain.Memory) {
	key := recallMemoryKey(candidate.Memory)
	seen[key] = struct{}{}
	*selected = append(*selected, candidate.Memory)
}

func recordRecallSourceSelection(stats *recallSelectionStats, pool service.RecallSourcePool) {
	switch pool {
	case service.RecallSourceInsight:
		stats.insightSelected++
	case service.RecallSourceSession:
		stats.sessionSelected++
	}
}

func introducesNewCoverage(tokens []string, coverageSeen map[string]struct{}) bool {
	for _, token := range tokens {
		if _, exists := coverageSeen[token]; !exists {
			return true
		}
	}
	return false
}

func rememberRecallCoverage(tokens []string, coverageSeen map[string]struct{}) {
	for _, token := range tokens {
		coverageSeen[token] = struct{}{}
	}
}

func selectTopRecallCandidates(
	shape recallQueryShape,
	budget int,
	minConfidence int,
	applyGapCutoff bool,
	candidates []service.RecallCandidate,
	seen map[string]struct{},
) ([]domain.Memory, string) {
	if budget <= 0 {
		return []domain.Memory{}, "budget_exhausted"
	}

	deduped := dedupeRecallCandidates(shape, candidates)
	if len(deduped) == 0 {
		return []domain.Memory{}, "no_candidates"
	}

	if seen == nil {
		seen = make(map[string]struct{}, minInt(budget, len(deduped)))
	}

	selected := make([]domain.Memory, 0, minInt(budget, len(deduped)))
	cutoffReason := "budget_exhausted"
	lastConfidence := -1

	for _, candidate := range deduped {
		if len(selected) >= budget {
			break
		}
		key := recallMemoryKey(candidate.Memory)
		if _, exists := seen[key]; exists {
			continue
		}

		confidence := recallConfidenceValue(candidate.Memory)
		if confidence < minConfidence {
			cutoffReason = "min_confidence"
			break
		}
		if applyGapCutoff && lastConfidence >= 0 && lastConfidence-confidence > defaultConfidenceGapStop {
			cutoffReason = "confidence_gap"
			break
		}

		seen[key] = struct{}{}
		selected = append(selected, candidate.Memory)
		lastConfidence = confidence
	}

	if len(selected) == 0 && cutoffReason == "budget_exhausted" {
		cutoffReason = "no_selected"
	}
	return selected, cutoffReason
}

func dedupeRecallCandidates(shape recallQueryShape, candidates []service.RecallCandidate) []service.RecallCandidate {
	bestByKey := make(map[string]service.RecallCandidate, len(candidates))
	for _, candidate := range candidates {
		key := recallMemoryKey(candidate.Memory)
		if existing, ok := bestByKey[key]; !ok || recallCandidateLess(shape, existing, candidate) {
			bestByKey[key] = candidate
		}
	}

	out := make([]service.RecallCandidate, 0, len(bestByKey))
	for _, candidate := range bestByKey {
		out = append(out, candidate)
	}
	sort.Slice(out, func(i, j int) bool {
		return recallCandidateLess(shape, out[j], out[i])
	})
	return out
}

func recallCandidateLess(shape recallQueryShape, left, right service.RecallCandidate) bool {
	leftConfidence := recallConfidenceValue(left.Memory)
	rightConfidence := recallConfidenceValue(right.Memory)
	if leftConfidence != rightConfidence {
		return leftConfidence < rightConfidence
	}

	leftPref := sourcePreference(shape, left.SourcePool)
	rightPref := sourcePreference(shape, right.SourcePool)
	if leftPref != rightPref {
		return leftPref < rightPref
	}

	if !left.Memory.UpdatedAt.Equal(right.Memory.UpdatedAt) {
		return left.Memory.UpdatedAt.Before(right.Memory.UpdatedAt)
	}
	return left.Memory.ID > right.Memory.ID
}

func sourcePreference(shape recallQueryShape, pool service.RecallSourcePool) int {
	if isExactRecallShape(shape) {
		switch pool {
		case service.RecallSourceSession:
			return 2
		case service.RecallSourceInsight:
			return 1
		default:
			return 0
		}
	}
	if shape == recallQueryShapeTime {
		switch pool {
		case service.RecallSourceSession:
			return 2
		case service.RecallSourceInsight:
			return 1
		default:
			return 0
		}
	}

	switch pool {
	case service.RecallSourceInsight:
		return 2
	case service.RecallSourceSession:
		return 1
	default:
		return 0
	}
}

func sourcePrior(shape recallQueryShape, pool service.RecallSourcePool) float64 {
	switch pool {
	case service.RecallSourceSession:
		if isExactRecallShape(shape) {
			return 0.15
		}
		if shape == recallQueryShapeTime {
			return 0.08
		}
	case service.RecallSourceInsight:
		if shape == recallQueryShapeGeneral {
			return 0.10
		}
	}
	return 0
}

func answerEvidenceBonus(profile recallQueryProfile, memory domain.Memory) float64 {
	content, temporalDisplay, temporalKind := recallContentForScoring(memory)
	fullContent := content
	content = stripRecallEvidenceHeaders(content)
	evidenceMemory := memory
	evidenceMemory.Content = content
	shape := profile.shape
	lower := strings.ToLower(content)
	spokenBody, hasCaption := recallSpokenBodyForScoring(content)
	questionLike := strings.ContainsAny(spokenBody, "?？")
	speaker := extractRecallSpeaker(fullContent)
	selfFactCues := recallSelfFactCueCount(lower)
	unitCount := recallAnswerUnitCount(content)
	entitySignals := recallEntitySignalCount(content)
	namedCJKAnswer := hasStandaloneCJKNamedAnswer(content)
	focusMatches := recallFocusMatchCount(evidenceMemory, profile.focusTokens)
	durationAnswer := containsRecallDurationAnswer(content)
	durationRangeAnswer := containsRecallDurationRange(content)
	frequencyAnswer := containsRecallFrequencyAnswer(content)

	bonus := 0.0
	// Brief session turns include acknowledgements and follow-up questions.
	// For a general query, brevity alone is not evidence of an answer. Keep
	// the bonus for concrete duration/frequency answers, which share that shape.
	structuredAnswer := (profile.durationQuery && (durationAnswer || durationRangeAnswer)) ||
		(profile.frequencyQuery && frequencyAnswer)
	if unitCount > 0 && unitCount <= 18 &&
		(shape != recallQueryShapeGeneral || memory.MemoryType != domain.TypeSession || structuredAnswer) {
		bonus += 0.05
	}
	if profile.targetSpeaker != "" {
		switch {
		case sameRecallPerson(speaker, profile.targetSpeaker):
			bonus += 0.20
		case speaker != "":
			bonus -= 0.10
		}
		if questionLike {
			bonus -= 0.12
		} else if strings.TrimSpace(spokenBody) != "" {
			bonus += 0.04
		}
	}
	if profile.subjectSpeaker != "" && profile.targetSpeaker == "" {
		switch {
		case sameRecallPerson(speaker, profile.subjectSpeaker):
			bonus += 0.14
			if !questionLike && strings.TrimSpace(spokenBody) != "" {
				bonus += 0.04
				if shape == recallQueryShapeExact {
					bonus += 0.06
				}
			}
		case speaker != "":
			penalty := 0.06
			if questionLike {
				penalty += 0.04
				if shape == recallQueryShapeExact {
					penalty += 0.10
				}
			} else if shape == recallQueryShapeExact {
				penalty += 0.02
			}
			bonus -= penalty
		case shape == recallQueryShapeExact || shape == recallQueryShapeTime || shape == recallQueryShapeGeneral:
			bonus -= 0.04
		}
	}
	if profile.selfFactQuestion {
		switch {
		case selfFactCues >= 2:
			bonus += 0.18
		case selfFactCues == 1:
			bonus += 0.10
		default:
			bonus -= 0.04
		}
		if profile.subjectSpeaker != "" && sameRecallPerson(speaker, profile.subjectSpeaker) && !questionLike {
			bonus += 0.08
		}
	}
	if hasCaption {
		switch {
		case profile.visualQuestion || profile.quotedQuestion:
			bonus += 0.10
		case strings.TrimSpace(spokenBody) == "":
			bonus -= 0.22
		default:
			bonus -= 0.06
			if questionLike {
				bonus -= 0.10
			}
		}
	}

	switch shape {
	case recallQueryShapeCount:
		if answerNumberRe.MatchString(content) || answerCNCountRe.MatchString(content) {
			bonus += 0.20
		}
		if answerCountWordRe.MatchString(lower) || answerCNCountWordRe.MatchString(content) {
			bonus += 0.10
		}
		if containsRecallListCue(lower, content) {
			bonus += 0.05
		}
	case recallQueryShapeEntity, recallQueryShapeExact:
		if answerQuotedOrCJKQuotedRe.MatchString(content) || answerAcronymRe.MatchString(content) {
			bonus += 0.20
		}
		if entitySignals > 1 {
			bonus += 0.20
		}
		if namedCJKAnswer {
			bonus += 0.12
		}
		if shape == recallQueryShapeExact && unitCount > 0 && unitCount <= 12 {
			bonus += 0.12
		}
	case recallQueryShapeTime:
		bonus += timeAnswerEvidenceBonus(profile, fullContent, temporalDisplay, temporalKind)
	case recallQueryShapeLocation:
		if containsRecallLocationCue(content) {
			bonus += 0.20
		}
		if entitySignals > 1 {
			bonus += 0.20
		}
		if namedCJKAnswer {
			bonus += 0.10
		}
	case recallQueryShapeEnumeration:
		queryTokens := extractRecallQueryTokens(profile.lower)
		coverageTokens := extractRecallCoverageTokens(evidenceMemory, queryTokens)
		if containsRecallEnumerationCue(lower, content) {
			bonus += 0.12
		}
		if answerQuotedOrCJKQuotedRe.MatchString(content) || entitySignals > 0 {
			bonus += 0.10
		}
		if unitCount >= 2 && unitCount <= 24 {
			bonus += 0.08
		}
		switch {
		case len(coverageTokens) >= 2:
			bonus += 0.18
		case len(coverageTokens) == 1:
			bonus += 0.12
		}
		if len(profile.focusTokens) > 0 {
			switch {
			case focusMatches >= 2:
				bonus += 0.16
			case focusMatches == 1:
				bonus += 0.08
			default:
				bonus -= 0.08
			}
		}
		if profile.repeatCountQuery {
			if hasRecallBodyEventCue(content, temporalDisplay) {
				bonus += 0.10
			}
			if answerGenericFrequencyRe.MatchString(lower) && !hasRecallBodyEventCue(content, temporalDisplay) {
				bonus -= 0.35
			}
		}
	}
	if profile.durationQuery {
		switch {
		case durationAnswer:
			bonus += 0.22
		case durationRangeAnswer:
			bonus += 0.16
		}
		if frequencyAnswer {
			bonus -= 0.10
		}
		if answerSinceCueRe.MatchString(lower) && !durationAnswer && !durationRangeAnswer {
			bonus -= 0.18
		}
		if questionLike {
			bonus -= 0.12
		}
	}
	if profile.frequencyQuery {
		switch {
		case frequencyAnswer:
			bonus += 0.24
		case durationAnswer || durationRangeAnswer:
			bonus -= 0.18
		}
		if questionLike {
			bonus -= 0.12
		}
	}
	return bonus
}

// stripRecallEvidenceHeaders excludes transport provenance from answer-content
// signals. Keep the full content separately for speaker and temporal grounding.
// Only known leading tags are removed: bracketed answer text is still evidence.
func stripRecallEvidenceHeaders(content string) string {
	body := strings.TrimSpace(content)
	for strings.HasPrefix(body, "[") {
		end := strings.IndexByte(body, ']')
		if end < 0 || end > 160 {
			break
		}
		key, _, ok := strings.Cut(body[1:end], ":")
		if !ok {
			break
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "session_timestamp", "session_id", "source_session_id", "speaker", "role":
			body = strings.TrimSpace(body[end+1:])
		default:
			return body
		}
	}
	return body
}

func containsRecallEnumerationCue(lower, content string) bool {
	switch {
	case containsRecallListCue(lower, content):
		return true
	case strings.Contains(lower, " including "), strings.Contains(lower, " such as "), strings.Contains(lower, " both "), strings.Contains(lower, " together with "):
		return true
	case strings.Contains(content, "包括"), strings.Contains(content, "例如"), strings.Contains(content, "以及"):
		return true
	default:
		return false
	}
}

func extractRecallQueryTokens(lower string) map[string]struct{} {
	if strings.TrimSpace(lower) == "" {
		return nil
	}

	tokens := make(map[string]struct{})
	for _, match := range recallCoverageWordTokens(lower) {
		addRecallCoverageToken(tokens, match, nil)
	}
	for _, match := range recallCoverageCJKTokenRe.FindAllString(lower, -1) {
		addRecallCoverageToken(tokens, match, nil)
	}
	return tokens
}

func extractRecallCoverageTokens(memory domain.Memory, queryTokens map[string]struct{}) []string {
	content, _, _ := recallContentForScoring(memory)
	tokens := make(map[string]struct{}, len(memory.Tags)+4)

	for _, tag := range memory.Tags {
		addRecallCoverageToken(tokens, tag, queryTokens)
	}
	for _, match := range answerQuotedOrCJKQuotedRe.FindAllString(content, -1) {
		addRecallCoverageToken(tokens, match, queryTokens)
	}
	for _, match := range answerTitleCaseRe.FindAllString(content, -1) {
		addRecallCoverageToken(tokens, match, queryTokens)
	}

	lower := strings.ToLower(content)
	for _, match := range recallCoverageWordTokens(lower) {
		addRecallCoverageToken(tokens, match, queryTokens)
	}
	for _, match := range recallCoverageCJKTokenRe.FindAllString(content, -1) {
		addRecallCoverageToken(tokens, match, queryTokens)
	}

	out := make([]string, 0, len(tokens))
	for token := range tokens {
		out = append(out, token)
	}
	sort.Strings(out)
	return out
}

func recallFocusMatchCount(memory domain.Memory, focusTokens []string) int {
	if len(focusTokens) == 0 {
		return 0
	}
	content, temporalDisplay, _ := recallContentForScoring(memory)
	lowerContent := strings.ToLower(content)
	lowerDisplay := strings.ToLower(temporalDisplay)
	matches := 0
	for _, token := range focusTokens {
		if token == "" {
			continue
		}
		if strings.Contains(lowerContent, token) || (lowerDisplay != "" && strings.Contains(lowerDisplay, token)) {
			matches++
		}
	}
	return matches
}

func containsRecallDurationAnswer(content string) bool {
	lower := strings.ToLower(content)
	return answerDurationPhraseRe.MatchString(content) || answerDurationPhraseRe.MatchString(lower)
}

func containsRecallDurationRange(content string) bool {
	lower := strings.ToLower(content)
	if answerDurationPhraseRe.MatchString(content) {
		return true
	}
	if !(strings.Contains(lower, " from ") && strings.Contains(lower, " to ") || strings.Contains(lower, " between ") && strings.Contains(lower, " and ")) {
		return false
	}
	return containsMonthName(lower) || answerYearRe.MatchString(content) || answerDurationUnitRe.MatchString(content)
}

func containsRecallFrequencyAnswer(content string) bool {
	lower := strings.ToLower(content)
	if answerExplicitFrequencyRe.MatchString(content) || answerExplicitFrequencyRe.MatchString(lower) {
		return true
	}
	if answerGenericFrequencyRe.MatchString(lower) {
		return true
	}
	return strings.Contains(lower, "times a day") || strings.Contains(lower, "times per day") || strings.Contains(lower, "times per week")
}

func extractRecallTargetSpeaker(lower string) string {
	match := recallSpeakerUtteranceRe.FindStringSubmatch(lower)
	if len(match) < 2 {
		return ""
	}
	return normalizeRecallPersonToken(match[1])
}

func extractRecallSubjectSpeaker(query string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ""
	}
	if recallSubjectAuxMultiRe.FindString(trimmed) != "" {
		return ""
	}
	match := recallSubjectAuxSpeakerRe.FindStringSubmatch(trimmed)
	if len(match) < 2 {
		return ""
	}
	return normalizeRecallPersonToken(match[1])
}

func extractRecallSpeaker(content string) string {
	match := recallSpeakerTagRe.FindStringSubmatch(content)
	if len(match) < 2 {
		return ""
	}
	return normalizeRecallPersonToken(match[1])
}

func normalizeRecallPersonToken(raw string) string {
	token := strings.ToLower(strings.TrimSpace(raw))
	token = strings.Trim(token, " \t\n\r.,!?;:\"()[]{}")
	token = strings.TrimSuffix(token, "'s")
	token = strings.TrimSuffix(token, "’s")
	return strings.TrimSpace(token)
}

func sameRecallPerson(left, right string) bool {
	left = normalizeRecallPersonToken(left)
	right = normalizeRecallPersonToken(right)
	if left == "" || right == "" {
		return false
	}
	if left == right {
		return true
	}

	shorter, longer := left, right
	if len(shorter) > len(longer) {
		shorter, longer = longer, shorter
	}
	if len(shorter) < 3 {
		return false
	}
	if len(longer)-len(shorter) > 4 {
		return false
	}
	return strings.HasPrefix(longer, shorter)
}

func addRecallCoverageToken(tokens map[string]struct{}, raw string, queryTokens map[string]struct{}) {
	token := normalizeRecallCoverageToken(raw)
	if token == "" || isRecallCoverageStopword(token) {
		return
	}
	if queryTokens != nil {
		if _, exists := queryTokens[token]; exists {
			return
		}
	}
	tokens[token] = struct{}{}
}

func normalizeRecallCoverageToken(raw string) string {
	token := trimRecallAnswer(strings.ToLower(strings.TrimSpace(raw)))
	token = recallCoverageSpaceRe.ReplaceAllString(token, " ")
	if len([]rune(token)) < 2 {
		return ""
	}
	return token
}

func recallSelfFactCueCount(lower string) int {
	cues := []string{
		"transgender", "trans woman", "trans man",
		"single", "married", "engaged", "boyfriend", "girlfriend", "wife", "husband", "partner",
		"identify as", "i am", "i'm", "my identity",
	}
	count := 0
	for _, cue := range cues {
		if strings.Contains(lower, cue) {
			count++
		}
	}
	return count
}

func isRecallCoverageStopword(token string) bool {
	switch token {
	case "what", "which", "with", "does", "have", "has", "done", "did", "they", "them", "their", "this", "that", "those", "these":
		return true
	case "activity", "activities", "books", "book", "events", "event", "items", "item", "pets", "pet", "names", "name", "types", "type", "kinds", "kind":
		return true
	case "some", "many", "more", "very", "really", "often", "about", "into", "from", "over", "after", "before":
		return true
	case "哪些", "什么", "哪些活动", "活动", "做过", "参加过", "名字", "类型", "事件", "书":
		return true
	default:
		return false
	}
}

func isRecallFocusStopword(token string) bool {
	switch token {
	case "what", "which", "when", "where", "with", "does", "have", "has", "done", "did", "they", "them", "their", "this", "that", "those", "these":
		return true
	case "items", "books", "instruments", "artists", "bands", "places", "events", "games", "projects", "ways", "times", "kind", "kinds", "type", "types":
		return true
	case "some", "many", "more", "very", "really", "about", "into", "from", "over", "after", "before":
		return true
	default:
		return false
	}
}

func recallContentForScoring(memory domain.Memory) (string, string, string) {
	content, legacyDisplay := service.CleanTemporalContent(memory.Content)
	content = service.StripTemporalProjection(content)
	if content == "" {
		content = strings.TrimSpace(memory.Content)
	}

	display := legacyDisplay
	kind := ""
	if meta, ok := service.ParseTemporalMetadata(memory.Metadata); ok && meta != nil {
		if meta.Display != "" {
			display = meta.Display
		}
		kind = meta.Kind
	}
	return content, display, kind
}

func buildRecallQueryProfile(query string) recallQueryProfile {
	lower := strings.ToLower(strings.TrimSpace(query))
	profile := recallQueryProfile{
		shape:            classifyRecallQueryShape(query),
		lower:            lower,
		targetSpeaker:    extractRecallTargetSpeaker(lower),
		subjectSpeaker:   extractRecallSubjectSpeaker(query),
		repeatCountQuery: isRepeatCountRecallQuestion(query, lower),
		durationQuery:    isDurationRecallQuestion(query, lower),
		frequencyQuery:   isFrequencyRecallQuestion(query, lower),
		selfFactQuestion: recallSelfFactQuestionRe.MatchString(lower),
		visualQuestion:   recallVisualQuestionRe.MatchString(query),
		quotedQuestion:   recallQuotedTextArtifactRe.MatchString(query) && recallTextActionRe.MatchString(query),
	}
	profile.focusTokens = buildRecallFocusTokens(profile)
	if profile.shape == recallQueryShapeTime {
		profile.temporalIntent = classifyRecallTemporalIntent(lower)
		profile.temporalTokens = extractRecallTemporalTokens(lower)
	}
	return profile
}

func buildRecallFocusTokens(profile recallQueryProfile) []string {
	if profile.shape != recallQueryShapeEnumeration {
		return nil
	}
	tokens := make(map[string]struct{})
	for _, match := range recallCoverageWordTokens(profile.lower) {
		token := normalizeRecallCoverageToken(match)
		if token == "" || isRecallFocusStopword(token) {
			continue
		}
		if token == profile.subjectSpeaker || token == profile.targetSpeaker {
			continue
		}
		tokens[token] = struct{}{}
	}
	out := make([]string, 0, len(tokens))
	for token := range tokens {
		out = append(out, token)
	}
	sort.Strings(out)
	return out
}

func classifyRecallTemporalIntent(lower string) recallTemporalIntent {
	switch {
	case strings.HasPrefix(lower, "when did "), strings.Contains(lower, " happen"), strings.Contains(lower, " happened"), strings.Contains(lower, " last "), strings.Contains(lower, " ago "):
		return recallTemporalIntentPast
	case strings.HasPrefix(lower, "when will "), strings.Contains(lower, " plan"), strings.Contains(lower, "planning"), strings.Contains(lower, " going to "), strings.Contains(lower, " scheduled"), strings.Contains(lower, " upcoming"):
		return recallTemporalIntentFuture
	case strings.Contains(lower, "什么时候会"), strings.Contains(lower, "什么时候准备"), strings.Contains(lower, "什么时候计划"), strings.Contains(lower, "什么时候去"):
		return recallTemporalIntentFuture
	case strings.Contains(lower, "什么时候"), strings.Contains(lower, "何时"), strings.Contains(lower, "几号"), strings.Contains(lower, "哪天"):
		return recallTemporalIntentPast
	default:
		return recallTemporalIntentAny
	}
}

func extractRecallTemporalTokens(lower string) []string {
	matches := recallTemporalTokenRe.FindAllString(lower, -1)
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		if _, ok := seen[match]; ok {
			continue
		}
		seen[match] = struct{}{}
		out = append(out, match)
	}
	return out
}

func timeAnswerEvidenceBonus(profile recallQueryProfile, content, temporalDisplay, temporalKind string) float64 {
	fullLower := strings.ToLower(content)
	body, hasHeaderAnchor := stripRecallTemporalHeader(content)
	bodyLower := strings.ToLower(body)

	bonus := 0.0
	bodyHasExplicitDate := answerYearRe.MatchString(body) || containsMonthName(bodyLower) || answerCNTimeRe.MatchString(body)
	bodyHasRelativeDate := answerRelativeTimeRe.MatchString(body) || answerCNRelativeTimeRe.MatchString(body)
	bodyHasAnchoredPeriod := answerAnchoredPeriodRe.MatchString(bodyLower)

	switch {
	case bodyHasExplicitDate:
		bonus += 0.20
	case bodyHasRelativeDate:
		bonus += 0.16
	}
	if bodyHasAnchoredPeriod {
		bonus += 0.08
	}
	if hasHeaderAnchor && (bodyHasRelativeDate || bodyHasAnchoredPeriod) {
		bonus += 0.08
	} else if hasHeaderAnchor && !bodyHasExplicitDate && !bodyHasRelativeDate && !bodyHasAnchoredPeriod {
		bonus += 0.03
	}
	if temporalDisplay != "" {
		switch {
		case bodyHasExplicitDate || bodyHasRelativeDate || bodyHasAnchoredPeriod:
			bonus += 0.02
		case temporalKind == "deictic_relative":
			bonus += 0.05
		default:
			bonus += 0.03
		}
	}
	if len(profile.temporalTokens) > 0 {
		bonus += temporalConstraintMatchBonus(profile.temporalTokens, fullLower)
		if temporalDisplay != "" {
			bonus += 0.5 * temporalConstraintMatchBonus(profile.temporalTokens, strings.ToLower(temporalDisplay))
		}
	}
	switch profile.temporalIntent {
	case recallTemporalIntentFuture:
		if answerFutureCueRe.MatchString(body) {
			bonus += 0.12
		}
		if answerPastCueRe.MatchString(body) {
			bonus -= 0.10
		}
	case recallTemporalIntentPast:
		if answerPastCueRe.MatchString(body) {
			bonus += 0.06
		}
		if answerFutureCueRe.MatchString(body) {
			bonus -= 0.08
		}
	}
	if answerNegationRe.MatchString(body) {
		bonus -= 0.08
	}
	return bonus
}

func stripRecallTemporalHeader(content string) (string, bool) {
	header := recallLeadingBracketRunRe.FindString(content)
	if header == "" {
		return content, false
	}
	body := strings.TrimSpace(strings.TrimPrefix(content, header))
	headerLower := strings.ToLower(header)
	hasAnchor := answerYearRe.MatchString(header) || containsMonthName(headerLower) || answerCNTimeRe.MatchString(header) || strings.Contains(headerLower, " on ")
	return body, hasAnchor
}

func recallSpokenBodyForScoring(content string) (string, bool) {
	body, _ := stripRecallTemporalHeader(content)
	hasCaption := recallImageCaptionTagRe.MatchString(body)
	if hasCaption {
		body = recallImageCaptionTagRe.ReplaceAllString(body, "")
	}
	return strings.TrimSpace(body), hasCaption
}

func temporalConstraintMatchBonus(tokens []string, lowerContent string) float64 {
	if len(tokens) == 0 {
		return 0
	}
	matches := 0
	for _, token := range tokens {
		if strings.Contains(lowerContent, token) {
			matches++
		}
	}
	switch {
	case matches >= 2:
		return 0.18
	case matches == 1:
		return 0.10
	default:
		return 0
	}
}

func recallEntitySignalCount(content string) int {
	signals := make(map[string]struct{})
	for _, match := range answerTitleCaseRe.FindAllString(content, -1) {
		signals[match] = struct{}{}
	}
	for _, match := range answerQuotedOrCJKQuotedRe.FindAllString(content, -1) {
		signals[match] = struct{}{}
	}
	for _, match := range answerAcronymRe.FindAllString(content, -1) {
		signals[match] = struct{}{}
	}
	return len(signals)
}

func classifyRecallQueryShape(query string) recallQueryShape {
	trimmed := strings.TrimSpace(query)
	lower := strings.ToLower(trimmed)

	// Inverted question marks are punctuation, not a general-query signal.
	// Broad qué/cuál questions can ask for multi-event summaries. Do not grant
	// the exact-answer prior solely from those interrogatives: it overwhelms
	// retrieval relevance with entity/short-answer bonuses on unrelated turns.
	spanish := strings.TrimSpace(strings.TrimLeft(lower, "¿¡"))
	switch {
	case hasAnyPrefix(spanish, "dónde ", "donde ", "adónde ", "adonde ", "en dónde ", "en donde ", "a dónde ", "a donde "):
		return recallQueryShapeLocation
	case hasAnyPrefix(spanish, "cuándo ", "cuando ", "en qué fecha ", "en que fecha ", "a qué hora ", "a que hora "):
		return recallQueryShapeTime
	case hasAnyPrefix(spanish, "quién ", "quien ", "quiénes ", "quienes "):
		return recallQueryShapeEntity
	case hasAnyPrefix(spanish, "cuánto tiempo ", "cuanto tiempo "):
		return recallQueryShapeGeneral
	case hasAnyPrefix(spanish, "cuánto ", "cuanto ", "cuánta ", "cuanta ", "cuántos ", "cuantos ", "cuántas ", "cuantas "):
		return recallQueryShapeCount
	}

	switch {
	case hasAnyPrefix(trimmed, "什么时候", "何时", "什么时间", "哪天", "哪年", "几月", "几号", "几点"):
		return recallQueryShapeTime
	case hasAnyPrefix(trimmed, "哪里", "哪儿", "在哪", "什么地方", "哪座城市", "哪座"):
		return recallQueryShapeLocation
	case strings.HasPrefix(lower, "how many"), strings.HasPrefix(lower, "how much"):
		if isRepeatCountRecallQuestion(trimmed, lower) {
			return recallQueryShapeEnumeration
		}
		return recallQueryShapeCount
	case hasAnyPrefix(trimmed, "有多少", "多少个", "多少", "几个", "几次"):
		return recallQueryShapeCount
	case hasAnyPrefix(trimmed, "多少次"):
		return recallQueryShapeEnumeration
	case isEnumerationRecallQuery(trimmed, lower):
		return recallQueryShapeEnumeration
	case strings.HasPrefix(lower, "who "), strings.HasPrefix(lower, "which "):
		return recallQueryShapeEntity
	case hasAnyPrefix(trimmed, "谁", "哪个", "哪位", "哪家", "哪一个"):
		return recallQueryShapeEntity
	case strings.HasPrefix(lower, "when "):
		return recallQueryShapeTime
	case strings.HasPrefix(lower, "where "):
		return recallQueryShapeLocation
	case strings.HasPrefix(lower, "what "):
		return recallQueryShapeExact
	case strings.HasPrefix(trimmed, "什么"):
		return recallQueryShapeExact
	default:
		return recallQueryShapeGeneral
	}
}

func isEnumerationRecallQuery(trimmed, lower string) bool {
	switch {
	case hasAnyPrefix(trimmed, "哪些", "有哪些", "都有什么", "做过哪些", "参加过哪些", "名字有哪些", "什么活动", "什么书", "什么事件", "什么名字", "什么类型"):
		return true
	case recallEnumerationWaysCueRe.MatchString(lower):
		return true
	case recallEnumerationTypeCueRe.MatchString(lower):
		return true
	case recallEnumerationBothCueRe.MatchString(lower):
		return true
	case strings.HasPrefix(lower, "what are ") && strings.Contains(lower, " names"):
		return true
	case strings.HasPrefix(lower, "what "), strings.HasPrefix(lower, "which "):
		return recallEnumerationPluralRe.MatchString(lower) || recallEnumerationDoneCueRe.MatchString(lower)
	default:
		return false
	}
}

func isRepeatCountRecallQuestion(trimmed, lower string) bool {
	switch {
	case strings.HasPrefix(lower, "how many times "):
		return true
	case hasAnyPrefix(trimmed, "多少次"):
		return true
	default:
		return false
	}
}

func isDurationRecallQuestion(trimmed, lower string) bool {
	switch {
	case strings.HasPrefix(lower, "how long "):
		return true
	case hasAnyPrefix(trimmed, "多久", "多长时间", "多长"):
		return true
	default:
		return false
	}
}

func isFrequencyRecallQuestion(trimmed, lower string) bool {
	switch {
	case strings.HasPrefix(lower, "how often "):
		return true
	case hasAnyPrefix(trimmed, "多久一次", "多频繁", "多常", "多经常"):
		return true
	default:
		return false
	}
}

func hasRecallBodyEventCue(content, temporalDisplay string) bool {
	body, _ := stripRecallTemporalHeader(content)
	bodyLower := strings.ToLower(body)
	switch {
	case answerYearRe.MatchString(body), containsMonthName(bodyLower), answerWeekdayNameRe.MatchString(bodyLower):
		return true
	case answerRelativeTimeRe.MatchString(body), answerCNRelativeTimeRe.MatchString(body):
		return true
	case answerPastCueRe.MatchString(body):
		return true
	case strings.Contains(bodyLower, "recently"), strings.Contains(bodyLower, "again"):
		return true
	case temporalDisplay != "" && !answerGenericFrequencyRe.MatchString(bodyLower):
		return true
	default:
		return false
	}
}

func recallQueryShapeLabel(shape recallQueryShape) string {
	switch shape {
	case recallQueryShapeEntity:
		return "entity"
	case recallQueryShapeCount:
		return "count"
	case recallQueryShapeTime:
		return "time"
	case recallQueryShapeLocation:
		return "location"
	case recallQueryShapeEnumeration:
		return "enumeration"
	case recallQueryShapeExact:
		return "exact"
	default:
		return "general"
	}
}

func isExactRecallShape(shape recallQueryShape) bool {
	switch shape {
	case recallQueryShapeEntity, recallQueryShapeCount, recallQueryShapeTime, recallQueryShapeLocation, recallQueryShapeExact:
		return true
	default:
		return false
	}
}

func recencyBonus(updatedAt time.Time) float64 {
	age := time.Since(updatedAt)
	if age <= 7*24*time.Hour {
		return 0.05
	}
	if age <= 30*24*time.Hour {
		return 0.02
	}
	return 0
}

func recallAnswerUnitCount(content string) int {
	units := 0
	cjkRunes := 0
	inASCIIWord := false

	flushCJK := func() {
		if cjkRunes == 0 {
			return
		}
		units += (cjkRunes + 1) / 2
		cjkRunes = 0
	}

	for _, r := range content {
		switch {
		case unicode.In(r, unicode.Han):
			if inASCIIWord {
				inASCIIWord = false
			}
			cjkRunes++
		case (r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r))) || unicode.In(r, unicode.Latin):
			flushCJK()
			if !inASCIIWord {
				units++
				inASCIIWord = true
			}
		case inASCIIWord && r > unicode.MaxASCII && unicode.IsMark(r):
			// A combining accent belongs to the preceding Latin word.
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushCJK()
			inASCIIWord = false
			units++
		default:
			flushCJK()
			inASCIIWord = false
		}
	}

	flushCJK()
	return units
}

func hasStandaloneCJKNamedAnswer(content string) bool {
	trimmed := trimRecallAnswer(content)
	if !answerStandaloneCJKNameRe.MatchString(trimmed) {
		return false
	}

	if strings.ContainsAny(trimmed, "的是了在有和及与并") {
		return false
	}
	for _, token := range []string{"很多", "喜欢", "办公", "工作", "发布", "部署", "使用", "需要", "支持", "负责", "经常"} {
		if strings.Contains(trimmed, token) {
			return false
		}
	}

	switch len([]rune(trimmed)) {
	case 2, 3, 4:
		return true
	}

	switch {
	case strings.HasSuffix(trimmed, "大学"), strings.HasSuffix(trimmed, "公司"), strings.HasSuffix(trimmed, "集团"):
		return true
	case strings.HasSuffix(trimmed, "银行"), strings.HasSuffix(trimmed, "学院"), strings.HasSuffix(trimmed, "医院"):
		return true
	case strings.HasSuffix(trimmed, "部门"), strings.HasSuffix(trimmed, "团队"):
		return true
	default:
		return false
	}
}

func containsRecallListCue(lower, content string) bool {
	switch {
	case strings.Contains(content, ","), strings.Contains(content, "，"), strings.Contains(content, "、"):
		return true
	case strings.Contains(lower, " and "):
		return true
	case answerCNListCueRe.MatchString(content):
		return true
	default:
		return false
	}
}

func containsRecallLocationCue(content string) bool {
	switch {
	case answerLocationCueRe.MatchString(content):
		return true
	case answerCNLocationSuffixRe.MatchString(content), answerCNLocationVerbRe.MatchString(content):
		return true
	case answerCNLocationDirectRe.MatchString(trimRecallAnswer(content)):
		return true
	default:
		return false
	}
}

func containsMonthName(lower string) bool {
	return answerMonthNameRe.MatchString(lower)
}

func trimRecallAnswer(content string) string {
	return strings.Trim(strings.TrimSpace(content), `"'“”「」『』《》.,!?，。；;:：()[]{}<>`)
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func clampFloat64(v, min, max float64) float64 {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func recallMemoryKey(mem domain.Memory) string {
	if mem.Content != "" {
		return mem.Content
	}
	return mem.ID
}

func recallConfidenceValue(mem domain.Memory) int {
	if mem.Confidence == nil {
		return 0
	}
	return *mem.Confidence
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
