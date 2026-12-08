package proxy

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"antigravity-mobile/internal/i18n"
	"antigravity-mobile/internal/inspector"
)

// SmartRouteReplayWorld supplies a strictly point-in-time frozen snapshot for offline
// deterministic or live-LLM smart-route regression evaluation without writing to production history.
type SmartRouteReplayWorld struct {
	Now                 time.Time
	Projects            []ProjectItem
	TrajectorySummaries map[string]map[string]interface{}
	PriorUserTurns      map[string][]string
	ForceDeterministic  bool
	TimeoutOverride     time.Duration
}

// SmartRouteReplayResult returns the routing response plus diagnostic telemetry for evaluation.
type SmartRouteReplayResult struct {
	Response           SmartRouteResponse `json:"response"`
	HadHallucination   bool               `json:"hadHallucination,omitempty"`
	LLMError           string             `json:"llmError,omitempty"`
	IndexedWorkspaces  int                `json:"indexedWorkspaces"`
	IndexedConvs       int                `json:"indexedConvs"`
	PromptChars        int                `json:"promptChars"`
	RawReplySnippet    string             `json:"rawReplySnippet,omitempty"`
}

// ConnectUpstreamForEval attaches a discovered language_server instance to a standalone Proxy
// (used by offline regression tools to call live GetModelResponse without running an HTTP server).
func (p *Proxy) ConnectUpstreamForEval(info inspector.InstanceInfo) {
	if p == nil || info.Port <= 0 {
		return
	}
	p.updateUpstream(info)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	p.ensureLiveModels(ctx)
}

// EvaluateSmartRouteReplay executes the exact Smart Route core pipeline against a point-in-time
// frozen world snapshot without mutating production smart_route_history.json.
func (p *Proxy) EvaluateSmartRouteReplay(ctx context.Context, req SmartRouteRequest, world SmartRouteReplayWorld) SmartRouteReplayResult {
	startedAt := time.Now()
	lang := i18n.NormalizeLang(strings.TrimSpace(req.Lang))
	if lang == "" {
		lang = i18n.LangZh
	}

	rawTraj, _ := json.Marshal(map[string]interface{}{
		"trajectorySummaries": world.TrajectorySummaries,
	})

	p.smartRoute.mu.Lock()
	prevNow := p.smartRoute.nowFn
	prevProjs := p.smartRoute.projectsHook
	prevTraj := p.smartRoute.trajectoriesHook
	prevConvCtx := p.smartRoute.convContextHook
	prevTimeout := p.smartRoute.llmTimeout

	p.smartRoute.nowFn = func() time.Time {
		if !world.Now.IsZero() {
			return world.Now
		}
		return time.Now()
	}
	p.smartRoute.projectsHook = func() ([]ProjectItem, error) {
		return world.Projects, nil
	}
	p.smartRoute.trajectoriesHook = func() []byte {
		return rawTraj
	}
	p.smartRoute.convContextHook = func(cascadeID string) []string {
		if world.PriorUserTurns == nil {
			return nil
		}
		return world.PriorUserTurns[cascadeID]
	}
	if world.TimeoutOverride > 0 {
		p.smartRoute.llmTimeout = world.TimeoutOverride
	}
	p.smartRoute.indexSnap = nil
	p.smartRoute.indexKey = ""
	p.smartRoute.indexBuiltAt = time.Time{}
	p.smartRoute.indexGen++
	p.smartRoute.mu.Unlock()

	defer func() {
		p.smartRoute.mu.Lock()
		p.smartRoute.nowFn = prevNow
		p.smartRoute.projectsHook = prevProjs
		p.smartRoute.trajectoriesHook = prevTraj
		p.smartRoute.convContextHook = prevConvCtx
		p.smartRoute.llmTimeout = prevTimeout
		p.smartRoute.indexSnap = nil
		p.smartRoute.indexKey = ""
		p.smartRoute.indexBuiltAt = time.Time{}
		p.smartRoute.indexGen++
		p.smartRoute.mu.Unlock()
	}()

	cleanPrompt := truncateSmartRouteRunes(redactSensitiveForAI(strings.TrimSpace(req.Prompt)), 1200)
	var cleanAtts []string
	for _, att := range req.Attachments {
		nm := truncateSmartRouteRunes(redactSensitiveForAI(strings.TrimSpace(att.Name)), 80)
		if nm != "" {
			cleanAtts = append(cleanAtts, nm)
		}
		if len(cleanAtts) >= 8 {
			break
		}
	}

	snap := p.buildSmartRouteIndex(ctx, lang)
	wsOptions := buildSmartRouteWorkspaceOptions(snap, lang)

	var (
		candidates       []SmartRouteCandidate
		degraded         bool
		degradedReason   string
		engineUsed       string
		rawReply         string
		llmErr           error
		hadHallucination bool
		promptChars      int
	)

	if world.ForceDeterministic {
		degraded = true
		degradedReason = "deterministic_eval"
		engineUsed = "deterministic_fallback"
		candidates = scoreSmartRouteDeterministicV2(cleanPrompt, cleanAtts, snap, lang, p.smartRouteNow())
	} else {
		llmPrompt := buildSmartRouteLLMPrompt(cleanPrompt, cleanAtts, snap, lang)
		promptChars = len(llmPrompt)
		llmCtx, cancel := context.WithTimeout(ctx, p.smartRouteLLMTimeout())
		rawReply, engineUsed, llmErr = p.CallSmartRouteModelResponse(llmCtx, llmPrompt)
		cancel()

		if llmErr != nil {
			degraded = true
			degradedReason = "llm_unavailable"
			engineUsed = "deterministic_fallback"
			candidates = scoreSmartRouteDeterministicV2(cleanPrompt, cleanAtts, snap, lang, p.smartRouteNow())
		} else {
			valid, dropped, vErr := validateSmartRouteLLMCandidates(rawReply, snap, lang)
			hadHallucination = dropped
			if vErr != nil || len(valid) == 0 {
				degraded = true
				if dropped {
					degradedReason = "hallucination_rejected"
				} else {
					degradedReason = "invalid_llm_output"
				}
				engineUsed = "deterministic_fallback"
				candidates = scoreSmartRouteDeterministicV2(cleanPrompt, cleanAtts, snap, lang, p.smartRouteNow())
			} else {
				candidates = valid
			}
		}
	}

	prefs := loadSmartRoutePrefs()
	mode, countdownSec, candidates := calibrateSmartRouteDecision(cleanPrompt, cleanAtts, snap, candidates, degraded, hadHallucination, prefs)

	elapsedMs := time.Since(startedAt).Milliseconds()
	res := SmartRouteReplayResult{
		Response: SmartRouteResponse{
			Status:         "ok",
			Mode:           mode,
			CountdownSec:   countdownSec,
			Candidates:     candidates,
			Workspaces:     wsOptions,
			Degraded:       degraded,
			DegradedReason: degradedReason,
			Engine:         engineUsed,
			ElapsedMs:      elapsedMs,
		},
		HadHallucination:  hadHallucination,
		IndexedWorkspaces: len(snap.Workspaces),
		IndexedConvs:      len(snap.Conversations),
		PromptChars:       promptChars,
		RawReplySnippet:   truncateSmartRouteRunes(redactSensitiveForAI(strings.TrimSpace(rawReply)), 320),
	}
	if llmErr != nil {
		res.LLMError = redactSensitiveForAI(llmErr.Error())
	}
	return res
}
