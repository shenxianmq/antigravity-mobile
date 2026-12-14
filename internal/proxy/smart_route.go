package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/i18n"
)

const (
	SmartRouteActionCreateWorkspace   = "create_in_workspace"
	SmartRouteActionCreateStandalone  = "create_standalone"
	SmartRouteActionContinue          = "continue_conversation"
	SmartRouteModeAuto3S              = "auto_3s"
	SmartRouteModeDisambiguate10S     = "disambiguate_10s"
	SmartRouteStandaloneProjectID     = "outside-of-project"

	SmartRouteEngineBuiltin        = "builtin"
	SmartRouteEngineFollowNext     = "next_prompt"
	SmartRouteEngineFollowAIAssist = "ai_assist"
	SmartRouteEngineOpenAI         = "openai"
	SmartRouteEngineGemini         = "gemini"
	SmartRouteEngineAnthropic      = "anthropic"

	SmartRouteDefaultBuiltinModelID   = "gemini-4-hydrogen-high"
	SmartRouteDefaultBuiltinModelEnum = "MODEL_PLACEHOLDER_M525"
	SmartRouteDefaultBuiltinModelName = "Gemini 4 Hydrogen (High)"

	smartRouteDefaultLLMTimeout  = 12 * time.Second
	smartRouteIndexCacheTTL      = 3 * time.Second
	smartRouteDocCacheTTL        = 15 * time.Second
	smartRouteMaxDocCacheEntries = 256
	smartRouteMaxDocRunes        = 280
	smartRouteMaxContinueAge     = 14 * 24 * time.Hour
	smartRouteMaxCandidates      = 4
	smartRouteHighConfThreshold  = 0.78
)

var (
	reSmartRouteHTML       = regexp.MustCompile(`(?s)<!--.*?-->|<[^>]+>`)
	reSmartRouteFence      = regexp.MustCompile("(?s)```.*?```")
	reSmartRouteMDImgLink  = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)|\[([^\]]+)\]\([^)]*\)`)
	reSmartRouteSpace      = regexp.MustCompile(`\s+`)
	reSmartRouteASCIIToken = regexp.MustCompile(`[a-z0-9][a-z0-9._+-]{1,48}`)
	reSmartRouteJSONFence  = regexp.MustCompile("(?s)^```(?:json)?\\s*(.*?)\\s*```$")
)

// SmartRouteAttachmentHint carries redacted-safe filename and MIME hints for semantic routing.
type SmartRouteAttachmentHint struct {
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// SmartRouteRequest represents POST /gateway/smart-route request payload.
type SmartRouteRequest struct {
	Prompt      string                     `json:"prompt"`
	Attachments []SmartRouteAttachmentHint `json:"attachments,omitempty"`
	Lang        string                     `json:"lang,omitempty"`
}

// SmartRouteCandidate represents one anti-hallucination-validated destination candidate.
type SmartRouteCandidate struct {
	ID              string  `json:"id"`
	Action          string  `json:"action"`
	ProjectID       string  `json:"projectId,omitempty"`
	WorkspaceURI    string  `json:"workspaceUri,omitempty"`
	WorkspaceName   string  `json:"workspaceName"`
	WorkspacePath   string  `json:"workspacePath,omitempty"`
	TargetCascadeID string  `json:"targetCascadeId,omitempty"`
	TargetTitle     string  `json:"targetTitle,omitempty"`
	LastActiveTime  string  `json:"lastActiveTime,omitempty"`
	Cloud           bool    `json:"cloud,omitempty"`
	Backend         string  `json:"backend,omitempty"`
	Confidence      float64 `json:"confidence"`
	ConfidenceLevel string  `json:"confidenceLevel"`
	Reason          string  `json:"reason"`
}

// SmartRouteWorkspaceOption exposes every visible workspace + standalone fallback for instant client-side manual override.
type SmartRouteWorkspaceOption struct {
	ProjectID      string `json:"projectId,omitempty"`
	WorkspaceURI   string `json:"workspaceUri,omitempty"`
	Name           string `json:"name"`
	Path           string `json:"path,omitempty"`
	IsStandalone   bool   `json:"isStandalone,omitempty"`
	Cloud          bool   `json:"cloud,omitempty"`
	Backend        string `json:"backend,omitempty"`
	LastActiveTime string `json:"lastActiveTime,omitempty"`
}

// SmartRouteResponse represents POST /gateway/smart-route response payload.
type SmartRouteResponse struct {
	Status         string                      `json:"status"`
	RouteID        string                      `json:"routeId,omitempty"`
	Mode           string                      `json:"mode"`
	CountdownSec   int                         `json:"countdownSec"`
	Candidates     []SmartRouteCandidate       `json:"candidates"`
	Workspaces     []SmartRouteWorkspaceOption `json:"workspaces,omitempty"`
	Degraded       bool                        `json:"degraded,omitempty"`
	DegradedReason string                      `json:"degradedReason,omitempty"`
	Engine         string                      `json:"engine,omitempty"`
	ElapsedMs      int64                       `json:"elapsedMs"`
}

// SmartRouteBuiltinModelOption describes one selectable Antigravity built-in model for Smart New Chat routing.
type SmartRouteBuiltinModelOption struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Provider    string `json:"provider,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// SmartRoutePrefs stores user-configurable Smart New Chat routing preferences across devices.
type SmartRoutePrefs struct {
	Version                  int    `json:"version"`
	ShowHistoryFolder        bool   `json:"showHistoryFolder"`
	AutoCountdownSec         int    `json:"autoCountdownSec"`
	DisambiguateCountdownSec int    `json:"disambiguateCountdownSec"`
	EngineMode               string `json:"engineMode,omitempty"`    // "builtin" (default) | "next_prompt" | "ai_assist" | "openai" | "gemini" | "anthropic"
	BuiltinModel             string `json:"builtinModel,omitempty"`  // default: "gemini-4-hydrogen-high"
	CustomBaseURL            string `json:"customBaseUrl,omitempty"` // dedicated external endpoint when EngineMode is openai/gemini/anthropic
	CustomModel              string `json:"customModel,omitempty"`   // dedicated external model ID
	UpdatedAt                string `json:"updatedAt,omitempty"`
}

// SmartRouteShortlistItem summarizes one conversation selected into the Stage-1 LLM shortlist.
type SmartRouteShortlistItem struct {
	CascadeID     string `json:"cascadeId"`
	Title         string `json:"title"`
	WorkspaceName string `json:"workspaceName,omitempty"`
	Age           string `json:"age,omitempty"`
	Source        string `json:"source,omitempty"` // "recent" | "lexical" | "ws_floor" | "all"
}

// SmartRouteDroppedCandidate records one hallucinated or invalid LLM candidate rejected by server validation.
type SmartRouteDroppedCandidate struct {
	Action          string  `json:"action,omitempty"`
	ProjectID       string  `json:"projectId,omitempty"`
	WorkspaceURI    string  `json:"workspaceUri,omitempty"`
	TargetCascadeID string  `json:"targetCascadeId,omitempty"`
	Confidence      float64 `json:"confidence,omitempty"`
	Reason          string  `json:"reason,omitempty"`
	DropReason      string  `json:"dropReason"`
}

// SmartRouteDecisionStep captures one stage in the end-to-end routing analysis pipeline for debugging.
type SmartRouteDecisionStep struct {
	Stage  string `json:"stage"`            // "config" | "index" | "retrieval" | "inference" | "validation" | "calibration" | "fallback"
	Status string `json:"status,omitempty"` // "ok" | "warn" | "error" | "fallback"
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

// SmartRouteDebugTrace stores structured observability data explaining what was sent to the router,
// how retrieval/validation/calibration evaluated it, and why the final mode & candidates were chosen.
type SmartRouteDebugTrace struct {
	RequestedEngineMode string                       `json:"requestedEngineMode,omitempty"`
	RequestedModel      string                       `json:"requestedModel,omitempty"`
	ServedEngine        string                       `json:"servedEngine,omitempty"`
	LLMError            string                       `json:"llmError,omitempty"`
	SentPromptChars     int                          `json:"sentPromptChars,omitempty"`
	RawReplyChars       int                          `json:"rawReplyChars,omitempty"`
	IndexedWorkspaces   int                          `json:"indexedWorkspaces,omitempty"`
	ParentContainers    []string                     `json:"parentContainers,omitempty"`
	MentionedWorkspaces []string                     `json:"mentionedWorkspaces,omitempty"`
	IndexedConvPool     int                          `json:"indexedConvPool,omitempty"`
	ShortlistCount      int                          `json:"shortlistCount,omitempty"`
	Shortlist           []SmartRouteShortlistItem    `json:"shortlist,omitempty"`
	DroppedCandidates   []SmartRouteDroppedCandidate `json:"droppedCandidates,omitempty"`
	DeterministicRef    []SmartRouteCandidate        `json:"deterministicRef,omitempty"`
	CalibrationReason   string                       `json:"calibrationReason,omitempty"`
	Steps               []SmartRouteDecisionStep     `json:"steps,omitempty"`
}

// SmartRouteHistoryEntry records one Smart New Chat routing process and its final dispatch outcome.
type SmartRouteHistoryEntry struct {
	ID                  string                `json:"id"`
	CreatedAt           string                `json:"createdAt"`
	UpdatedAt           string                `json:"updatedAt,omitempty"`
	Prompt              string                `json:"prompt"`
	Attachments         []string              `json:"attachments,omitempty"`
	Mode                string                `json:"mode"`
	CountdownSec        int                   `json:"countdownSec"`
	Engine              string                `json:"engine,omitempty"`
	ElapsedMs           int64                 `json:"elapsedMs,omitempty"`
	Degraded            bool                  `json:"degraded,omitempty"`
	DegradedReason      string                `json:"degradedReason,omitempty"`
	WorkspaceCount      int                   `json:"workspaceCount,omitempty"`
	ConversationCount   int                   `json:"conversationCount,omitempty"`
	SentPrompt          string                `json:"sentPrompt,omitempty"`
	HasSentPrompt       bool                  `json:"hasSentPrompt,omitempty"`
	RawReply            string                `json:"rawReply,omitempty"`
	DebugTrace          *SmartRouteDebugTrace `json:"debugTrace,omitempty"`
	Candidates          []SmartRouteCandidate `json:"candidates,omitempty"`
	Status              string                `json:"status"`            // pending | committed | cancelled
	Outcome             string                `json:"outcome,omitempty"` // auto | manual | manual_workspace | cancelled | failed
	ChosenAction        string                `json:"chosenAction,omitempty"`
	ChosenProjectID     string                `json:"chosenProjectId,omitempty"`
	ChosenWorkspaceName string                `json:"chosenWorkspaceName,omitempty"`
	ChosenWorkspacePath string                `json:"chosenWorkspacePath,omitempty"`
	ChosenCascadeID     string                `json:"chosenCascadeId,omitempty"`
	ChosenTargetTitle   string                `json:"chosenTargetTitle,omitempty"`
}

type smartRouteHistoryDisk struct {
	Version   int                      `json:"version"`
	UpdatedAt string                   `json:"updatedAt,omitempty"`
	Items     []SmartRouteHistoryEntry `json:"items"`
}

const (
	smartRoutePrefsFileName           = "smart_route_prefs.json"
	smartRouteHistoryFileName         = "smart_route_history.json"
	smartRouteMaxHistoryEntries       = 100
	smartRouteMaxPromptHistoryEntries = 30
	smartRouteMaxSentPromptRunes      = 120000
	smartRouteMaxRawReplyRunes        = 16000
	smartRouteDefaultAutoSec          = 2
	smartRouteDefaultDisambigSec      = 5
)

var (
	smartRouteStoreMu       sync.RWMutex
	cachedSmartPrefsPath    string
	cachedSmartPrefs        *SmartRoutePrefs
	cachedSmartHistoryPath  string
	cachedSmartHistoryItems []SmartRouteHistoryEntry
)

func normalizeSmartRouteEngineMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", SmartRouteEngineBuiltin, "default", "antigravity":
		return SmartRouteEngineBuiltin
	case SmartRouteEngineFollowNext, "follow_next_prompt", "nextprompt":
		return SmartRouteEngineFollowNext
	case SmartRouteEngineFollowAIAssist, "follow_ai_assist", "aiassist", "translate":
		return SmartRouteEngineFollowAIAssist
	case SmartRouteEngineOpenAI, "openai-compatible", "compatible":
		return SmartRouteEngineOpenAI
	case SmartRouteEngineGemini, "google":
		return SmartRouteEngineGemini
	case SmartRouteEngineAnthropic, "claude":
		return SmartRouteEngineAnthropic
	default:
		return SmartRouteEngineBuiltin
	}
}

func isSmartRouteCustomEngineMode(mode string) bool {
	switch normalizeSmartRouteEngineMode(mode) {
	case SmartRouteEngineOpenAI, SmartRouteEngineGemini, SmartRouteEngineAnthropic:
		return true
	default:
		return false
	}
}

func defaultSmartRoutePrefs() SmartRoutePrefs {
	return SmartRoutePrefs{
		Version:                  2,
		ShowHistoryFolder:        false,
		AutoCountdownSec:         smartRouteDefaultAutoSec,
		DisambiguateCountdownSec: smartRouteDefaultDisambigSec,
		EngineMode:               SmartRouteEngineBuiltin,
		BuiltinModel:             SmartRouteDefaultBuiltinModelID,
	}
}

func normalizeSmartRoutePrefs(p SmartRoutePrefs) SmartRoutePrefs {
	if p.Version <= 0 {
		p.Version = 2
	}
	// AutoCountdownSec: -1 = instant auto-commit (no countdown), 0 = manual confirm (no countdown), 1..30 = countdown seconds.
	if p.AutoCountdownSec < -1 {
		p.AutoCountdownSec = -1
	}
	if p.AutoCountdownSec > 30 {
		p.AutoCountdownSec = 30
	}
	// DisambiguateCountdownSec: 0 = manual pick (no countdown), 1..60 = countdown seconds.
	if p.DisambiguateCountdownSec < 0 {
		p.DisambiguateCountdownSec = 0
	}
	if p.DisambiguateCountdownSec > 60 {
		p.DisambiguateCountdownSec = 60
	}
	p.EngineMode = normalizeSmartRouteEngineMode(p.EngineMode)
	p.BuiltinModel = strings.TrimSpace(p.BuiltinModel)
	if len(p.BuiltinModel) > 128 {
		p.BuiltinModel = ""
	}
	if p.BuiltinModel == "" {
		p.BuiltinModel = SmartRouteDefaultBuiltinModelID
	}
	p.CustomBaseURL = strings.TrimSpace(p.CustomBaseURL)
	if len(p.CustomBaseURL) > 512 {
		p.CustomBaseURL = ""
	}
	p.CustomModel = strings.TrimSpace(p.CustomModel)
	if len(p.CustomModel) > 128 {
		p.CustomModel = ""
	}
	return p
}

func smartRoutePrefsFilePath() string {
	return filepath.Join(config.GetDataDir(), smartRoutePrefsFileName)
}

func smartRouteHistoryFilePath() string {
	return filepath.Join(config.GetDataDir(), smartRouteHistoryFileName)
}

func loadSmartRoutePrefs() SmartRoutePrefs {
	fp := smartRoutePrefsFilePath()
	smartRouteStoreMu.RLock()
	if cachedSmartPrefs != nil && cachedSmartPrefsPath == fp {
		cp := *cachedSmartPrefs
		smartRouteStoreMu.RUnlock()
		return cp
	}
	smartRouteStoreMu.RUnlock()

	smartRouteStoreMu.Lock()
	defer smartRouteStoreMu.Unlock()
	if cachedSmartPrefs != nil && cachedSmartPrefsPath == fp {
		return *cachedSmartPrefs
	}
	prefs := defaultSmartRoutePrefs()
	if data, err := os.ReadFile(fp); err == nil && len(data) > 0 {
		var disk SmartRoutePrefs
		if json.Unmarshal(data, &disk) == nil {
			prefs = normalizeSmartRoutePrefs(disk)
		}
	}
	cachedSmartPrefsPath = fp
	cp := prefs
	cachedSmartPrefs = &cp
	return prefs
}

func saveSmartRoutePrefs(next SmartRoutePrefs) (SmartRoutePrefs, error) {
	fp := smartRoutePrefsFilePath()
	norm := normalizeSmartRoutePrefs(next)
	norm.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	smartRouteStoreMu.Lock()
	defer smartRouteStoreMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(fp), 0o700); err != nil {
		return norm, err
	}
	raw, err := json.MarshalIndent(norm, "", "  ")
	if err != nil {
		return norm, err
	}
	tmp := fp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return norm, err
	}
	if err := os.Rename(tmp, fp); err != nil {
		_ = os.Remove(tmp)
		return norm, err
	}
	cachedSmartPrefsPath = fp
	cp := norm
	cachedSmartPrefs = &cp
	return norm, nil
}

func cloneSmartRouteDebugTrace(src *SmartRouteDebugTrace) *SmartRouteDebugTrace {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.ParentContainers) > 0 {
		cp.ParentContainers = append([]string(nil), src.ParentContainers...)
	}
	if len(src.MentionedWorkspaces) > 0 {
		cp.MentionedWorkspaces = append([]string(nil), src.MentionedWorkspaces...)
	}
	if len(src.Shortlist) > 0 {
		cp.Shortlist = append([]SmartRouteShortlistItem(nil), src.Shortlist...)
	}
	if len(src.DroppedCandidates) > 0 {
		cp.DroppedCandidates = append([]SmartRouteDroppedCandidate(nil), src.DroppedCandidates...)
	}
	if len(src.DeterministicRef) > 0 {
		cp.DeterministicRef = append([]SmartRouteCandidate(nil), src.DeterministicRef...)
	}
	if len(src.Steps) > 0 {
		cp.Steps = append([]SmartRouteDecisionStep(nil), src.Steps...)
	}
	return &cp
}

func cloneSmartRouteHistoryEntry(it SmartRouteHistoryEntry) SmartRouteHistoryEntry {
	cp := it
	if len(it.Attachments) > 0 {
		cp.Attachments = append([]string(nil), it.Attachments...)
	}
	if len(it.Candidates) > 0 {
		cp.Candidates = append([]SmartRouteCandidate(nil), it.Candidates...)
	}
	cp.DebugTrace = cloneSmartRouteDebugTrace(it.DebugTrace)
	cp.HasSentPrompt = strings.TrimSpace(cp.SentPrompt) != ""
	return cp
}

func cloneSmartRouteHistory(src []SmartRouteHistoryEntry) []SmartRouteHistoryEntry {
	out := make([]SmartRouteHistoryEntry, len(src))
	for i, it := range src {
		out[i] = cloneSmartRouteHistoryEntry(it)
	}
	return out
}

func loadSmartRouteHistoryLocked(fp string) []SmartRouteHistoryEntry {
	if cachedSmartHistoryItems != nil && cachedSmartHistoryPath == fp {
		return cachedSmartHistoryItems
	}
	var items []SmartRouteHistoryEntry
	if data, err := os.ReadFile(fp); err == nil && len(data) > 0 {
		var disk smartRouteHistoryDisk
		if json.Unmarshal(data, &disk) == nil && len(disk.Items) > 0 {
			items = disk.Items
		}
	}
	if len(items) > smartRouteMaxHistoryEntries {
		items = items[:smartRouteMaxHistoryEntries]
	}
	for i := range items {
		items[i].HasSentPrompt = strings.TrimSpace(items[i].SentPrompt) != ""
	}
	cachedSmartHistoryPath = fp
	cachedSmartHistoryItems = items
	return items
}

func persistSmartRouteHistoryLocked(fp string, items []SmartRouteHistoryEntry) error {
	if err := os.MkdirAll(filepath.Dir(fp), 0o700); err != nil {
		return err
	}
	if len(items) > smartRouteMaxHistoryEntries {
		items = items[:smartRouteMaxHistoryEntries]
	}
	// Keep full raw sentPrompt for the newest entries to bound disk size while preserving debugTrace & rawReply across all 100 items.
	for i := range items {
		if i >= smartRouteMaxPromptHistoryEntries && items[i].SentPrompt != "" {
			items[i].SentPrompt = ""
		}
		items[i].HasSentPrompt = strings.TrimSpace(items[i].SentPrompt) != ""
	}
	disk := smartRouteHistoryDisk{
		Version:   1,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Items:     items,
	}
	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := fp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, fp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	cachedSmartHistoryPath = fp
	cachedSmartHistoryItems = items
	return nil
}

func newSmartRouteID() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return fmt.Sprintf("sr_%d_%s", time.Now().UnixMilli(), hex.EncodeToString(buf[:]))
	}
	return fmt.Sprintf("sr_%d", time.Now().UnixNano())
}

func appendSmartRouteHistoryEntry(entry SmartRouteHistoryEntry) SmartRouteHistoryEntry {
	fp := smartRouteHistoryFilePath()
	nowISO := time.Now().UTC().Format(time.RFC3339)
	if strings.TrimSpace(entry.ID) == "" {
		entry.ID = newSmartRouteID()
	}
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowISO
	}
	if entry.UpdatedAt == "" {
		entry.UpdatedAt = nowISO
	}
	if entry.Status == "" {
		entry.Status = "pending"
	}

	smartRouteStoreMu.Lock()
	defer smartRouteStoreMu.Unlock()
	cur := loadSmartRouteHistoryLocked(fp)
	next := make([]SmartRouteHistoryEntry, 0, len(cur)+1)
	next = append(next, entry)
	for _, existing := range cur {
		if existing.ID == entry.ID {
			continue
		}
		next = append(next, existing)
		if len(next) >= smartRouteMaxHistoryEntries {
			break
		}
	}
	if err := persistSmartRouteHistoryLocked(fp, next); err != nil {
		slog.Warn("[SmartRoute] Failed to persist routing history", "err", err)
	}
	return entry
}

func updateSmartRouteHistoryEntry(patch SmartRouteHistoryEntry) (SmartRouteHistoryEntry, bool) {
	fp := smartRouteHistoryFilePath()
	nowISO := time.Now().UTC().Format(time.RFC3339)
	id := strings.TrimSpace(patch.ID)

	smartRouteStoreMu.Lock()
	defer smartRouteStoreMu.Unlock()
	cur := loadSmartRouteHistoryLocked(fp)
	idx := -1
	if id != "" {
		for i := range cur {
			if cur[i].ID == id {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		if id == "" {
			patch.ID = newSmartRouteID()
		}
		if patch.CreatedAt == "" {
			patch.CreatedAt = nowISO
		}
		patch.UpdatedAt = nowISO
		if patch.Status == "" {
			patch.Status = "committed"
		}
		next := append([]SmartRouteHistoryEntry{patch}, cur...)
		if len(next) > smartRouteMaxHistoryEntries {
			next = next[:smartRouteMaxHistoryEntries]
		}
		_ = persistSmartRouteHistoryLocked(fp, next)
		return patch, true
	}
	e := cur[idx]
	if patch.Status != "" {
		e.Status = patch.Status
	}
	if patch.Outcome != "" {
		e.Outcome = patch.Outcome
	}
	if patch.ChosenAction != "" {
		e.ChosenAction = patch.ChosenAction
	}
	if patch.ChosenProjectID != "" {
		e.ChosenProjectID = patch.ChosenProjectID
	}
	if patch.ChosenWorkspaceName != "" {
		e.ChosenWorkspaceName = patch.ChosenWorkspaceName
	}
	if patch.ChosenWorkspacePath != "" {
		e.ChosenWorkspacePath = patch.ChosenWorkspacePath
	}
	if patch.ChosenCascadeID != "" {
		e.ChosenCascadeID = patch.ChosenCascadeID
	}
	if patch.ChosenTargetTitle != "" {
		e.ChosenTargetTitle = patch.ChosenTargetTitle
	}
	e.UpdatedAt = nowISO
	next := cloneSmartRouteHistory(cur)
	next[idx] = e
	_ = persistSmartRouteHistoryLocked(fp, next)
	return e, true
}

func listSmartRouteHistory(limit int) []SmartRouteHistoryEntry {
	fp := smartRouteHistoryFilePath()
	smartRouteStoreMu.Lock()
	defer smartRouteStoreMu.Unlock()
	cur := loadSmartRouteHistoryLocked(fp)
	if limit > 0 && limit < len(cur) {
		return cloneSmartRouteHistory(cur[:limit])
	}
	return cloneSmartRouteHistory(cur)
}

func getSmartRouteHistoryEntry(id string) (SmartRouteHistoryEntry, bool) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return SmartRouteHistoryEntry{}, false
	}
	fp := smartRouteHistoryFilePath()
	smartRouteStoreMu.Lock()
	defer smartRouteStoreMu.Unlock()
	cur := loadSmartRouteHistoryLocked(fp)
	for _, it := range cur {
		if it.ID == cleanID {
			return cloneSmartRouteHistoryEntry(it), true
		}
	}
	return SmartRouteHistoryEntry{}, false
}

func deleteSmartRouteHistory(id string, clearAll bool) int {
	fp := smartRouteHistoryFilePath()
	smartRouteStoreMu.Lock()
	defer smartRouteStoreMu.Unlock()
	cur := loadSmartRouteHistoryLocked(fp)
	if clearAll {
		removed := len(cur)
		_ = persistSmartRouteHistoryLocked(fp, []SmartRouteHistoryEntry{})
		return removed
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return 0
	}
	next := make([]SmartRouteHistoryEntry, 0, len(cur))
	removed := 0
	for _, it := range cur {
		if it.ID == cleanID {
			removed++
			continue
		}
		next = append(next, it)
	}
	if removed > 0 {
		_ = persistSmartRouteHistoryLocked(fp, next)
	}
	return removed
}

type smartRouteWorkspaceProfile struct {
	Key               string
	ProjectID         string
	WorkspaceURI      string
	DisplayName       string
	RawName           string
	DirBase           string
	FullPath          string
	PathHint          string
	DocSummary        string
	StackHint         string
	DirHint           string
	Aliases           []string
	RecentTopics      []string
	IsParentContainer bool
	ChildCount        int
	Cloud             bool
	Backend           string
	SessionCount      int
	LastActive        time.Time
}

type smartRouteConvProfile struct {
	CascadeID      string
	Title          string
	Summary        string
	PriorUserTurns []string
	RelativeAge    string
	ProjectID      string
	WorkspaceURI   string
	WorkspaceName  string
	WorkspacePath  string
	IsStandalone   bool
	Cloud          bool
	Backend        string
	StepCount      int
	LastModified   time.Time
}

type smartRouteIndexSnapshot struct {
	Workspaces     []smartRouteWorkspaceProfile
	ByProjectID    map[string]*smartRouteWorkspaceProfile
	ByNormURI      map[string]*smartRouteWorkspaceProfile
	ByKey          map[string]*smartRouteWorkspaceProfile
	Conversations  []smartRouteConvProfile
	ConvByID       map[string]*smartRouteConvProfile
}

type smartRouteState struct {
	mu               sync.RWMutex
	richCache        map[string]smartRouteRichProfileCacheEntry
	richInflight     map[string]*smartRouteRichProbe
	// Test overrides: probe timeout (0 = smartRouteRichProbeTimeout) and rich profile reader.
	richTimeout     time.Duration
	richProfileHook func(dirPath string) (docSummary, stackHint, dirHint string, aliases []string)
	convCtxCache     map[string]smartRouteConvCtxCacheEntry
	indexSnap        *smartRouteIndexSnapshot
	indexKey         string
	indexBuiltAt     time.Time
	indexGen         uint64
	llmTimeout       time.Duration
	nowFn            func() time.Time
	projectsHook     func() ([]ProjectItem, error)
	trajectoriesHook func() []byte
	convContextHook  func(cascadeID string) []string
}

func (p *Proxy) invalidateSmartRouteCache() {
	if p == nil {
		return
	}
	p.smartRoute.mu.Lock()
	p.smartRoute.indexSnap = nil
	p.smartRoute.indexKey = ""
	p.smartRoute.indexBuiltAt = time.Time{}
	p.smartRoute.indexGen++
	p.smartRoute.mu.Unlock()
}

func (p *Proxy) smartRouteNow() time.Time {
	if p != nil {
		p.smartRoute.mu.RLock()
		fn := p.smartRoute.nowFn
		p.smartRoute.mu.RUnlock()
		if fn != nil {
			return fn()
		}
	}
	return time.Now()
}

func (p *Proxy) smartRouteLLMTimeout() time.Duration {
	if p != nil {
		p.smartRoute.mu.RLock()
		d := p.smartRoute.llmTimeout
		p.smartRoute.mu.RUnlock()
		if d > 0 {
			return d
		}
	}
	return smartRouteDefaultLLMTimeout
}

func smartRouteStandaloneName(lang string) string {
	return i18n.T14For(
		lang,
		"独立会话",
		"獨立會話",
		"Standalone Chat",
		"独立チャット",
		"Bağımsız Sohbet",
		"Hội thoại độc lập",
		"독립 대화",
		"Conversa independente",
		"Отдельный чат",
		"Chat independiente",
		"Eigenständiger Chat",
		"Discussion indépendante",
		"Obrolan Mandiri",
		"แชทอิสระ",
	)
}

func smartRouteReasonWorkspaceMatch(lang, name string) string {
	return i18n.T14For(
		lang,
		fmt.Sprintf("提示词直接提及工作区「%s」", name),
		fmt.Sprintf("提示詞直接提及工作區「%s」", name),
		fmt.Sprintf("Prompt directly references workspace \"%s\"", name),
		fmt.Sprintf("ワークスペース「%s」に直接言及しています", name),
		fmt.Sprintf("İstem doğrudan \"%s\" çalışma alanına değindi", name),
		fmt.Sprintf("Nội dung nhắc trực tiếp tới không gian làm việc \"%s\"", name),
		fmt.Sprintf("프롬프트가 \"%s\" 작업 공간을 직접 언급함", name),
		fmt.Sprintf("O prompt menciona diretamente o workspace \"%s\"", name),
		fmt.Sprintf("Запрос напрямую упоминает рабочую область «%s»", name),
		fmt.Sprintf("El prompt menciona directamente el espacio \"%s\"", name),
		fmt.Sprintf("Prompt erwähnt direkt den Arbeitsbereich „%s“", name),
		fmt.Sprintf("L’invite mentionne directement l’espace « %s »", name),
		fmt.Sprintf("Prompt menyebut langsung ruang kerja \"%s\"", name),
		fmt.Sprintf("ข้อความกล่าวถึงเวิร์กสเปซ \"%s\" โดยตรง", name),
	)
}

func smartRouteReasonWorkspaceTopic(lang, name string) string {
	return i18n.T14For(
		lang,
		fmt.Sprintf("与工作区「%s」的技术栈或职责匹配", name),
		fmt.Sprintf("與工作區「%s」的技術棧或職責匹配", name),
		fmt.Sprintf("Matches tech stack or scope of \"%s\"", name),
		fmt.Sprintf("「%s」の技術スタックまたは役割に一致", name),
		fmt.Sprintf("\"%s\" teknoloji yığını veya kapsamıyla eşleşiyor", name),
		fmt.Sprintf("Khớp ngăn xếp công nghệ hoặc phạm vi của \"%s\"", name),
		fmt.Sprintf("\"%s\"의 기술 스택 또는 범위와 일치", name),
		fmt.Sprintf("Corresponde à stack ou escopo de \"%s\"", name),
		fmt.Sprintf("Соответствует стеку или задачам «%s»", name),
		fmt.Sprintf("Coincide con la pila o alcance de \"%s\"", name),
		fmt.Sprintf("Passt zum Tech-Stack oder Bereich von „%s“", name),
		fmt.Sprintf("Correspond à la pile ou au périmètre de « %s »", name),
		fmt.Sprintf("Cocok dengan tumpukan teknologi atau cakupan \"%s\"", name),
		fmt.Sprintf("ตรงกับสแต็กเทคโนโลยีหรือขอบเขตของ \"%s\"", name),
	)
}

func smartRouteReasonRecentWorkspace(lang string) string {
	return i18n.T14For(
		lang,
		"最近活跃的工作区",
		"最近活躍的工作區",
		"Recently active workspace",
		"最近アクティブなワークスペース",
		"Son aktif çalışma alanı",
		"Không gian làm việc hoạt động gần đây",
		"최근 활성 작업 공간",
		"Workspace ativo recentemente",
		"Недавно активная рабочая область",
		"Espacio de trabajo activo recientemente",
		"Kürzlich aktiver Arbeitsbereich",
		"Espace de travail récemment actif",
		"Ruang kerja yang baru aktif",
		"เวิร์กสเปซที่ใช้งานล่าสุด",
	)
}

func smartRouteReasonContinueMatch(lang string) string {
	return i18n.T14For(
		lang,
		"与近期活跃对话主题高度相关，可直接续接上下文",
		"與近期活躍對話主題高度相關，可直接續接上下文",
		"Closely related to a recent active conversation",
		"最近のアクティブな会話のトピックと高い関連性があります",
		"Yakın zamandaki aktif bir sohbetle yakından ilişkili",
		"Liên quan chặt chẽ tới hội thoại hoạt động gần đây",
		"최근 활성 대화 주제와 밀접하게 관련됨",
		"Altamente relacionado a uma conversa ativa recente",
		"Тесно связано с недавним активным диалогом",
		"Muy relacionado con una conversación activa reciente",
		"Eng verwandt mit einem kürzlich aktiven Gespräch",
		"Étroitement lié à une discussion active récente",
		"Terkait erat dengan obrolan aktif terbaru",
		"เกี่ยวข้องอย่างใกล้ชิดกับการสนทนาล่าสุด",
	)
}

func smartRouteReasonStandalone(lang string) string {
	return i18n.T14For(
		lang,
		"通用问答或独立话题，无需绑定代码工作区",
		"通用問答或獨立話題，無需綁定程式碼工作區",
		"General topic or question without workspace binding",
		"特定のワークスペースに依存しない一般的な質問・話題",
		"Çalışma alanı gerektirmeyen genel konu veya soru",
		"Chủ đề hoặc câu hỏi chung không cần gắn không gian làm việc",
		"작업 공간 연결이 필요 없는 일반 질문 또는 주제",
		"Pergunta ou tópico geral sem vínculo a um workspace",
		"Общий вопрос или тема без привязки к рабочей области",
		"Tema o consulta general sin vínculo a un espacio de trabajo",
		"Allgemeines Thema ohne Arbeitsbereich-Bindung",
		"Sujet général ne nécessitant pas d’espace de travail",
		"Topik atau pertanyaan umum tanpa ikatan ruang kerja",
		"คำถามหรือหัวข้อทั่วไปที่ไม่ต้องผูกกับเวิร์กสเปซ",
	)
}

func smartRouteLangEnglishName(lang string) string {
	switch i18n.NormalizeLang(lang) {
	case i18n.LangZh:
		return "Simplified Chinese"
	case i18n.LangZhHant:
		return "Traditional Chinese"
	case i18n.LangJa:
		return "Japanese"
	case i18n.LangTr:
		return "Turkish"
	case i18n.LangVi:
		return "Vietnamese"
	case i18n.LangKo:
		return "Korean"
	case i18n.LangPtBR:
		return "Brazilian Portuguese"
	case i18n.LangRu:
		return "Russian"
	case i18n.LangEs:
		return "Spanish"
	case i18n.LangDe:
		return "German"
	case i18n.LangFr:
		return "French"
	case i18n.LangId:
		return "Indonesian"
	case i18n.LangTh:
		return "Thai"
	default:
		return "English"
	}
}

func truncateSmartRouteRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:maxRunes])) + "…"
}

func cleanMarkdownSnippetForSmartRoute(raw string) string {
	s := reSmartRouteFence.ReplaceAllString(raw, " ")
	s = reSmartRouteHTML.ReplaceAllString(s, " ")
	s = reSmartRouteMDImgLink.ReplaceAllString(s, "$1")
	lines := strings.Split(s, "\n")
	var kept []string
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		t = strings.TrimLeft(t, "#>-*` \t")
		t = strings.TrimSpace(t)
		if t == "" || strings.HasPrefix(t, "[![") || strings.HasPrefix(t, "---") {
			continue
		}
		kept = append(kept, t)
		if len(kept) >= 8 {
			break
		}
	}
	joined := reSmartRouteSpace.ReplaceAllString(strings.Join(kept, " · "), " ")
	return truncateSmartRouteRunes(redactSensitiveForAI(joined), smartRouteMaxDocRunes)
}

func safeTailPathHint(rawPath string) string {
	clean := filepath.Clean(strings.TrimSpace(rawPath))
	if clean == "" || clean == "." || clean == string(filepath.Separator) {
		return ""
	}
	base := filepath.Base(clean)
	parent := filepath.Base(filepath.Dir(clean))
	if parent != "" && parent != "." && parent != string(filepath.Separator) && !strings.EqualFold(parent, "Users") && !strings.EqualFold(parent, "home") {
		return redactSensitiveForAI(parent + "/" + base)
	}
	return redactSensitiveForAI(base)
}

func cloneSmartRouteIndexSnapshot(src *smartRouteIndexSnapshot) *smartRouteIndexSnapshot {
	if src == nil {
		return nil
	}
	out := &smartRouteIndexSnapshot{
		Workspaces:    make([]smartRouteWorkspaceProfile, len(src.Workspaces)),
		ByProjectID:   make(map[string]*smartRouteWorkspaceProfile, len(src.ByProjectID)),
		ByNormURI:     make(map[string]*smartRouteWorkspaceProfile, len(src.ByNormURI)),
		ByKey:         make(map[string]*smartRouteWorkspaceProfile, len(src.ByKey)),
		Conversations: make([]smartRouteConvProfile, len(src.Conversations)),
		ConvByID:      make(map[string]*smartRouteConvProfile, len(src.ConvByID)),
	}
	copy(out.Workspaces, src.Workspaces)
	for i := range out.Workspaces {
		ws := &out.Workspaces[i]
		if len(ws.Aliases) > 0 {
			ws.Aliases = append([]string(nil), ws.Aliases...)
		}
		if len(ws.RecentTopics) > 0 {
			ws.RecentTopics = append([]string(nil), ws.RecentTopics...)
		}
		out.ByKey[ws.Key] = ws
		if ws.ProjectID != "" && ws.ProjectID != SmartRouteStandaloneProjectID {
			out.ByProjectID[ws.ProjectID] = ws
		}
		if ws.WorkspaceURI != "" {
			out.ByNormURI[normalizeURI(ws.WorkspaceURI)] = ws
		}
	}
	copy(out.Conversations, src.Conversations)
	for i := range out.Conversations {
		c := &out.Conversations[i]
		if len(c.PriorUserTurns) > 0 {
			c.PriorUserTurns = append([]string(nil), c.PriorUserTurns...)
		}
		out.ConvByID[c.CascadeID] = c
	}
	return out
}

func extractSmartRouteSummaryArchived(id string, s map[string]interface{}) bool {
	if b, ok := s["archived"].(bool); ok && b {
		return true
	}
	if ann, ok := s["annotations"].(map[string]interface{}); ok && ann != nil {
		if b, ok := ann["archived"].(bool); ok && b {
			return true
		}
	}
	if traj, ok := s["trajectory"].(map[string]interface{}); ok && traj != nil {
		if ann, ok := traj["annotations"].(map[string]interface{}); ok && ann != nil {
			if b, ok := ann["archived"].(bool); ok && b {
				return true
			}
		}
	}
	if diskArchived, found := readAnnotationArchived(id); found && diskArchived {
		return true
	}
	return false
}

func isSmartRouteStatusBlocked(rawStatus string) bool {
	upper := strings.ToUpper(strings.TrimSpace(rawStatus))
	if upper == "" {
		return false
	}
	for _, tok := range []string{"RUNNING", "WAITING", "ERROR", "FAILED", "ABORT", "PAUSED", "BLOCKED"} {
		if strings.Contains(upper, tok) {
			return true
		}
	}
	return false
}

func extractSmartRouteSummaryTitle(s map[string]interface{}) (title string, summary string) {
	if ann, ok := s["annotations"].(map[string]interface{}); ok && ann != nil {
		if t, ok := ann["title"].(string); ok {
			title = strings.TrimSpace(t)
		}
	}
	if sm, ok := s["summary"].(string); ok {
		summary = strings.TrimSpace(sm)
	}
	if title == "" {
		title = summary
	}
	return title, summary
}

func extractSmartRouteSummaryWorkspaceRefs(s map[string]interface{}) (projectID string, uris []string) {
	if tm, ok := s["trajectoryMetadata"].(map[string]interface{}); ok && tm != nil {
		if pid, ok := tm["projectId"].(string); ok {
			projectID = strings.TrimSpace(pid)
		}
		if rawUris, ok := tm["workspaceUris"].([]interface{}); ok {
			for _, u := range rawUris {
				if us, ok := u.(string); ok && strings.TrimSpace(us) != "" {
					uris = append(uris, strings.TrimSpace(us))
				}
			}
		}
	}
	if rawUris, ok := s["workspaceUris"].([]interface{}); ok {
		for _, u := range rawUris {
			if us, ok := u.(string); ok && strings.TrimSpace(us) != "" {
				uris = append(uris, strings.TrimSpace(us))
			}
		}
	}
	if wss, ok := s["workspaces"].([]interface{}); ok {
		for _, w := range wss {
			if wm, ok := w.(map[string]interface{}); ok && wm != nil {
				if us, ok := wm["workspaceFolderAbsoluteUri"].(string); ok && strings.TrimSpace(us) != "" {
					uris = append(uris, strings.TrimSpace(us))
				}
			}
		}
	}
	return projectID, uris
}

func (p *Proxy) buildSmartRouteIndex(ctx context.Context, lang string) *smartRouteIndexSnapshot {
	now := p.smartRouteNow()
	port, token := p.ActiveUpstream()

	p.allTrajectories.mu.Lock()
	trajGen := p.allTrajectories.gen
	p.allTrajectories.mu.Unlock()

	cacheKey := fmt.Sprintf("%d|%s|%d", port, i18n.NormalizeLang(lang), trajGen)

	p.smartRoute.mu.RLock()
	genAtStart := p.smartRoute.indexGen
	if p.smartRoute.indexSnap != nil && p.smartRoute.indexKey == cacheKey && now.Sub(p.smartRoute.indexBuiltAt) < smartRouteIndexCacheTTL {
		cp := cloneSmartRouteIndexSnapshot(p.smartRoute.indexSnap)
		p.smartRoute.mu.RUnlock()
		return cp
	}
	projectsHook := p.smartRoute.projectsHook
	trajectoriesHook := p.smartRoute.trajectoriesHook
	convContextHook := p.smartRoute.convContextHook
	p.smartRoute.mu.RUnlock()

	var projects []ProjectItem
	if projectsHook != nil {
		projects, _ = projectsHook()
	} else {
		projects, _ = p.GetProjects()
	}

	hidden := loadHiddenWorkspaces()
	snap := &smartRouteIndexSnapshot{
		ByProjectID: make(map[string]*smartRouteWorkspaceProfile),
		ByNormURI:   make(map[string]*smartRouteWorkspaceProfile),
		ByKey:       make(map[string]*smartRouteWorkspaceProfile),
		ConvByID:    make(map[string]*smartRouteConvProfile),
	}

	var richDirs []string
	var richIdx []int
	for _, prj := range projects {
		pid := strings.TrimSpace(prj.ID)
		if pid == SmartRouteStandaloneProjectID {
			continue
		}
		if len(hidden) > 0 && isWorkspaceHidden(hidden, pid, prj.URI, prj.Path, prj.Name) {
			continue
		}
		if len(hidden) > 0 && prj.Alias != "" && isWorkspaceHidden(hidden, pid, prj.URI, prj.Path, prj.Alias) {
			continue
		}
		disp := strings.TrimSpace(prj.Alias)
		if disp == "" {
			disp = strings.TrimSpace(prj.Name)
		}
		if disp == "" && prj.Path != "" {
			disp = filepath.Base(prj.Path)
		}
		if disp == "" {
			continue
		}
		normURI := ""
		if strings.TrimSpace(prj.URI) != "" {
			normURI = normalizeURI(prj.URI)
		} else if strings.TrimSpace(prj.Path) != "" && !prj.IsCloud && !prj.IsVirtual {
			normURI = normalizeURI(filePathToURI(prj.Path))
		}
		var pathHint string
		var dirBase string
		if !prj.IsCloud && !prj.IsVirtual && prj.Path != "" && !isRemoteURI(prj.URI) {
			dirBase = redactSensitiveForAI(filepath.Base(prj.Path))
			pathHint = safeTailPathHint(prj.Path)
			richIdx = append(richIdx, len(snap.Workspaces))
			richDirs = append(richDirs, prj.Path)
		}
		var lastAct time.Time
		if prj.LastActive != nil {
			lastAct = *prj.LastActive
		}
		key := fmt.Sprintf("W%d", len(snap.Workspaces)+1)
		wsProf := smartRouteWorkspaceProfile{
			Key:          key,
			ProjectID:    pid,
			WorkspaceURI: normURI,
			DisplayName:  redactSensitiveForAI(disp),
			RawName:      redactSensitiveForAI(prj.Name),
			DirBase:      dirBase,
			FullPath:     prj.Path,
			PathHint:     pathHint,
			Cloud:        prj.IsCloud,
			Backend:      prj.Backend,
			SessionCount: prj.SessionCount,
			LastActive:   lastAct,
		}
		snap.Workspaces = append(snap.Workspaces, wsProf)
	}

	// Rich profiles are probed concurrently with a per-workspace timeout; a slow/blocked
	// directory only loses its rich fields and keeps its basic name/path hints.
	for j, rp := range p.readWorkspaceRichProfiles(ctx, richDirs) {
		ws := &snap.Workspaces[richIdx[j]]
		ws.DocSummary, ws.StackHint, ws.DirHint, ws.Aliases = rp.docSummary, rp.stackHint, rp.dirHint, rp.aliases
	}

	annotateWorkspaceContainment(snap.Workspaces)

	for i := range snap.Workspaces {
		ws := &snap.Workspaces[i]
		snap.ByKey[ws.Key] = ws
		if ws.ProjectID != "" {
			snap.ByProjectID[ws.ProjectID] = ws
		}
		if ws.WorkspaceURI != "" {
			snap.ByNormURI[normalizeURI(ws.WorkspaceURI)] = ws
		}
	}

	// Index recent healthy top-level conversations for continue_conversation recommendations.
	var rawTraj []byte
	if trajectoriesHook != nil {
		rawTraj = trajectoriesHook()
	} else if port > 0 {
		tCtx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
		rawTraj, _ = p.fetchAllTrajectoriesRawMaxAge(tCtx, port, token, 3*time.Second)
		cancel()
	} else {
		p.allTrajectories.mu.Lock()
		if len(p.allTrajectories.body) > 0 {
			rawTraj = append([]byte(nil), p.allTrajectories.body...)
		}
		p.allTrajectories.mu.Unlock()
	}

	if len(rawTraj) > 0 {
		var env struct {
			TrajectorySummaries map[string]map[string]interface{} `json:"trajectorySummaries"`
		}
		if json.Unmarshal(rawTraj, &env) == nil && len(env.TrajectorySummaries) > 0 {
			EnrichSummariesHierarchy(ctx, env.TrajectorySummaries)
			filterDeletedZombieSummaries(env.TrajectorySummaries)

			parentMap := make(map[string]string, len(env.TrajectorySummaries))
			rootMap := make(map[string]string, len(env.TrajectorySummaries))
			rawStatuses := make(map[string]string, len(env.TrajectorySummaries))
			rawBusy := make(map[string]bool, len(env.TrajectorySummaries))
			rawModTimes := make(map[string]time.Time, len(env.TrajectorySummaries))
			subagentIDs := make(map[string]bool)

			for id, s := range env.TrajectorySummaries {
				if s == nil {
					continue
				}
				if st, ok := s["status"].(string); ok {
					rawStatuses[id] = st
				}
				if waitingSteps, _ := s["waitingSteps"].([]interface{}); len(waitingSteps) > 0 || summaryHasPendingAsyncWork(s) {
					rawBusy[id] = true
				}
				if mt := parseSummaryModTime(s); !mt.IsZero() {
					rawModTimes[id] = mt
				}
				if isSubagentTrajectoryMap(s, id) {
					subagentIDs[id] = true
				}
				if pid := extractSummaryParentID(s); pid != "" {
					parentMap[id] = pid
				}
				if rid := extractSummaryRootID(s); rid != "" {
					rootMap[id] = rid
				}
			}
			for pid, children := range snapshotSubagentLinks() {
				for _, cid := range children {
					if parentMap[cid] == "" {
						parentMap[cid] = pid
					}
					if _, exists := env.TrajectorySummaries[cid]; exists {
						subagentIDs[cid] = true
					}
				}
			}
			resolveAncestor := func(id string) string {
				cur := id
				visited := map[string]bool{id: true}
				for depth := 0; depth < 16; depth++ {
					pid := parentMap[cur]
					if pid == "" || visited[pid] {
						break
					}
					visited[pid] = true
					ps := env.TrajectorySummaries[pid]
					if ps == nil {
						break
					}
					if !isSubagentTrajectoryMap(ps, pid) && !subagentIDs[pid] {
						return pid
					}
					cur = pid
				}
				if rid := rootMap[id]; rid != "" && rid != id {
					if ps := env.TrajectorySummaries[rid]; ps != nil && !isSubagentTrajectoryMap(ps, rid) && !subagentIDs[rid] {
						return rid
					}
				}
				return ""
			}

			blockedParents := make(map[string]bool)
			for id, s := range env.TrajectorySummaries {
				if s == nil || IsDeletedCascade(id) {
					continue
				}
				if isSubagentTrajectoryMap(s, id) || subagentIDs[id] || parentMap[id] != "" {
					if rawBusy[id] || isSmartRouteStatusBlocked(rawStatuses[id]) {
						if anc := resolveAncestor(id); anc != "" {
							blockedParents[anc] = true
						}
					}
				}
			}

			defaultTrajCache.trajCacheMu.RLock()
			type cachedSnap struct {
				fetchedAt time.Time
				data      *upstreamTrajectoryResp
			}
			cachedByID := make(map[string]cachedSnap, len(defaultTrajCache.trajCache))
			for cid, entry := range defaultTrajCache.trajCache {
				if entry != nil && entry.data != nil {
					cachedByID[cid] = cachedSnap{fetchedAt: entry.fetchedAt, data: entry.data}
				}
			}
			defaultTrajCache.trajCacheMu.RUnlock()

			overrides := loadConversationWorkspaceOverrides()
			standaloneLabel := smartRouteStandaloneName(lang)

			for cid, s := range env.TrajectorySummaries {
				if s == nil || IsDeletedCascade(cid) {
					continue
				}
				// 1. Strictly exclude subagents, nested child trajectories, and /btw side questions.
				if isSubagentTrajectoryMap(s, cid) || subagentIDs[cid] || parentMap[cid] != "" || (rootMap[cid] != "" && rootMap[cid] != cid) || isSideQuestionTrajectoryMap(s, cid) {
					continue
				}
				// 2. Strictly exclude archived sessions.
				if extractSmartRouteSummaryArchived(cid, s) {
					continue
				}
				// 3. Strictly exclude 0-step empty placeholders or untitled blank entries.
				stepCount := 0
				switch sc := s["stepCount"].(type) {
				case float64:
					stepCount = int(sc)
				case int:
					stepCount = sc
				}
				if stepCount <= 0 {
					continue
				}
				title, sumText := extractSmartRouteSummaryTitle(s)
				if title == "" {
					continue
				}
				// 4. Strictly exclude stale sessions.
				modTime := rawModTimes[cid]
				if modTime.IsZero() || now.Sub(modTime) > smartRouteMaxContinueAge {
					continue
				}
				// 5. Strictly exclude RUNNING / WAITING_APPROVAL / ERROR / busy / swarm-active sessions.
				rawSt := rawStatuses[cid]
				if isSmartRouteStatusBlocked(rawSt) || rawBusy[cid] || blockedParents[cid] {
					continue
				}
				if needsIn, _ := s["needsInput"].(bool); needsIn {
					continue
				}
				if hasErr, _ := s["hasError"].(bool); hasErr {
					continue
				}
				if sw := InspectSwarmActivityForWatcher(cid, rawStatuses, rawBusy, rawModTimes, now); sw != nil && sw.HasSwarm && sw.IsActivelyWorking() {
					continue
				}
				modStr, _ := s["lastModifiedTime"].(string)
				var cachedUserTurns []string
				if trajectoriesHook == nil {
					if entry, ok := defaultSummaryEnrichment.GetFresh(cid, stepCount, modStr, rawSt); ok {
						interDismissed := entry.HasPendingInteract && IsInteractionDismissed(entry.CascadeID, entry.StepCount)
						procDismissed := entry.CanProceed && IsProceedDismissed(entry.CascadeID, entry.StepCount)
						if entry.HasError ||
							(entry.NeedsInput && !interDismissed) ||
							(entry.HasPendingInteract && !interDismissed) ||
							(entry.CanProceed && !procDismissed) ||
							entry.HasRunningTasks ||
							entry.HasRunningSubagents ||
							entry.RunningTaskCount > 0 ||
							isSmartRouteStatusBlocked(entry.DerivedStatus) {
							continue
						}
					} else if sn, ok := cachedByID[cid]; ok && isTrajectorySnapshotFreshForSummary(s, rawSt, sn.fetchedAt, sn.data) {
						details := p.ParseTrajectoryDetailsCached(sn.data)
						if details.HasError ||
							(details.PendingInteraction != nil && !details.InteractionDismissed) ||
							(details.CanProceed && !details.ProceedDismissed) ||
							HasActiveNonDaemonTasks(details.RunningTasks) ||
							details.HasRunningSubagents {
							continue
						}
						for _, m := range details.AllMessages {
							if strings.EqualFold(m.Role, "user") {
								if ct := cleanTranscriptUserTurnForSmartRoute(m.Text); ct != "" {
									cachedUserTurns = append(cachedUserTurns, ct)
								}
							}
						}
						if len(cachedUserTurns) > smartRouteMaxPriorTurnHints {
							cachedUserTurns = []string{cachedUserTurns[0], cachedUserTurns[len(cachedUserTurns)-1]}
						}
					}
				}

				// 6. Resolve effective workspace (honoring cascade_move overrides) and strictly exclude hidden workspaces.
				rawPID, uris := extractSmartRouteSummaryWorkspaceRefs(s)
				var matchedWS *smartRouteWorkspaceProfile
				isStandalone := false

				if ov, hasOv := overrides[cid]; hasOv && strings.TrimSpace(ov.ProjectID) != "" {
					ovPID := strings.TrimSpace(ov.ProjectID)
					if ovPID == SmartRouteStandaloneProjectID {
						isStandalone = true
					} else {
						if len(hidden) > 0 && isWorkspaceHidden(hidden, ovPID, "", "", "") {
							continue
						}
						matchedWS = snap.ByProjectID[ovPID]
						if matchedWS == nil {
							continue
						}
					}
				} else {
					if len(hidden) > 0 {
						if rawPID != "" && isWorkspaceHidden(hidden, rawPID, "", "", "") {
							continue
						}
						hiddenMatched := false
						for _, u := range uris {
							up := uriToPath(u)
							if isWorkspaceHidden(hidden, rawPID, u, up, filepath.Base(up)) {
								hiddenMatched = true
								break
							}
						}
						if hiddenMatched {
							continue
						}
					}
					if (rawPID == "" || rawPID == SmartRouteStandaloneProjectID) && len(uris) == 0 {
						isStandalone = true
					} else {
						if rawPID != "" && rawPID != SmartRouteStandaloneProjectID {
							matchedWS = snap.ByProjectID[rawPID]
						}
						if matchedWS == nil {
							for _, u := range uris {
								if ws := snap.ByNormURI[normalizeURI(u)]; ws != nil {
									matchedWS = ws
									break
								}
							}
						}
						if matchedWS == nil {
							// Belongs to a hidden or unregistered/missing workspace -> exclude from continuation candidates.
							continue
						}
					}
				}

				cleanTitle := truncateSmartRouteRunes(redactSensitiveForAI(title), 110)
				cleanSum := truncateSmartRouteRunes(redactSensitiveForAI(sumText), 140)
				if cleanTitle == "" {
					continue
				}
				var priorTurns []string
				if convContextHook != nil {
					for _, pt := range convContextHook(cid) {
						if cleaned := truncateSmartRouteRunes(redactSensitiveForAI(strings.TrimSpace(pt)), smartRouteMaxPriorTurnRunes); cleaned != "" {
							priorTurns = append(priorTurns, cleaned)
						}
					}
					if len(priorTurns) > smartRouteMaxPriorTurnHints {
						priorTurns = []string{priorTurns[0], priorTurns[len(priorTurns)-1]}
					}
				} else if len(cachedUserTurns) > 0 {
					priorTurns = cachedUserTurns
				}
				cp := smartRouteConvProfile{
					CascadeID:      cid,
					Title:          cleanTitle,
					Summary:        cleanSum,
					PriorUserTurns: priorTurns,
					RelativeAge:    formatSmartRouteRelativeAge(now, modTime),
					IsStandalone:   isStandalone,
					StepCount:      stepCount,
					LastModified:   modTime,
				}
				if isStandalone {
					cp.ProjectID = SmartRouteStandaloneProjectID
					cp.WorkspaceName = standaloneLabel
				} else if matchedWS != nil {
					cp.ProjectID = matchedWS.ProjectID
					cp.WorkspaceURI = matchedWS.WorkspaceURI
					cp.WorkspaceName = matchedWS.DisplayName
					cp.WorkspacePath = matchedWS.FullPath
					cp.Cloud = matchedWS.Cloud
					cp.Backend = matchedWS.Backend
				}
				snap.Conversations = append(snap.Conversations, cp)
			}

			sort.Slice(snap.Conversations, func(i, j int) bool {
				if !snap.Conversations[i].LastModified.Equal(snap.Conversations[j].LastModified) {
					return snap.Conversations[i].LastModified.After(snap.Conversations[j].LastModified)
				}
				return snap.Conversations[i].CascadeID < snap.Conversations[j].CascadeID
			})
			if len(snap.Conversations) > smartRouteMaxIndexedConvsPool {
				snap.Conversations = snap.Conversations[:smartRouteMaxIndexedConvsPool]
			}
			// Enrich recent conversations lacking cached turns from local bounded transcript.jsonl (live mode only)
			// and aggregate per-workspace recent topic fingerprints for rich workspace profiling.
			wsTopicSeen := make(map[string]map[string]bool)
			for i := range snap.Conversations {
				c := &snap.Conversations[i]
				if convContextHook == nil && trajectoriesHook == nil && len(c.PriorUserTurns) == 0 && i < 80 {
					c.PriorUserTurns = p.readSafeConversationRecentUserTurns(c.CascadeID)
				}
				snap.ConvByID[c.CascadeID] = c
				if !c.IsStandalone && c.ProjectID != "" {
					if ws := snap.ByProjectID[c.ProjectID]; ws != nil && len(ws.RecentTopics) < 3 {
						if wsTopicSeen[ws.ProjectID] == nil {
							wsTopicSeen[ws.ProjectID] = make(map[string]bool)
						}
						tKey := strings.ToLower(strings.TrimSpace(c.Title))
						if tKey != "" && !wsTopicSeen[ws.ProjectID][tKey] {
							wsTopicSeen[ws.ProjectID][tKey] = true
							ws.RecentTopics = append(ws.RecentTopics, truncateSmartRouteRunes(c.Title, 42))
						}
					}
				}
			}
		}
	}

	p.smartRoute.mu.Lock()
	if p.smartRoute.indexGen == genAtStart && ctx.Err() == nil { // never cache a snapshot cut short by cancellation
		p.smartRoute.indexSnap = cloneSmartRouteIndexSnapshot(snap)
		p.smartRoute.indexKey = cacheKey
		p.smartRoute.indexBuiltAt = now
	}
	p.smartRoute.mu.Unlock()

	return snap
}

// preferredSmartRouteBuiltinModels defines the safe built-in model priority chain for Smart New Chat.
// Default primary is Gemini 4 Hydrogen (High) (MODEL_PLACEHOLDER_M525), falling back ONLY to other
// usable Antigravity built-in models (never to translation-only external small models).
var preferredSmartRouteBuiltinModels = []AIAssistModelInfo{
	{ID: SmartRouteDefaultBuiltinModelID, Enum: SmartRouteDefaultBuiltinModelEnum, Name: SmartRouteDefaultBuiltinModelName},
	{ID: "gemini-4-hydrogen-medium", Enum: "MODEL_PLACEHOLDER_M526", Name: "Gemini 4 Hydrogen (Medium)"},
	{ID: "gemini-4-hydrogen-low", Enum: "MODEL_PLACEHOLDER_M527", Name: "Gemini 4 Hydrogen (Low)"},
	{ID: "gemini-4-carbon-high", Enum: "MODEL_PLACEHOLDER_M427", Name: "Gemini 4 Carbon (High)"},
	{ID: "gemini-4-carbon-low", Enum: "MODEL_PLACEHOLDER_M438", Name: "Gemini 4 Carbon (Low)"},
	{ID: "gemini-3.5-flash-lite", Enum: "MODEL_PLACEHOLDER_M198", Name: "Gemini 3.5 Flash Lite"},
	{ID: "gemini-3-flash", Enum: "MODEL_PLACEHOLDER_M18", Name: "Gemini 3 Flash"},
}

func isSmartRouteUsableBuiltinOption(opt ModelOption) bool {
	if strings.TrimSpace(opt.ID) == "" || strings.TrimSpace(opt.Enum) == "" {
		return false
	}
	if opt.Provider == "orchestrator" || isUnavailableModelTag(opt.Tag) || isRetiredEnum(opt.Enum) || isExcludedPickerModel(opt.ID) {
		return false
	}
	lower := strings.ToLower(opt.ID)
	if strings.Contains(lower, "tab_") || strings.Contains(lower, "image") || strings.Contains(lower, "orchestrator") {
		return false
	}
	return true
}

func lookupSmartRouteBuiltinModelByID(id string) (AIAssistModelInfo, bool) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return AIAssistModelInfo{}, false
	}
	lowerID := strings.ToLower(cleanID)

	liveModels.mu.RLock()
	if opt, ok := liveModels.byID[lowerID]; ok && isSmartRouteUsableBuiltinOption(opt) {
		name := strings.TrimSpace(opt.Name)
		if name == "" {
			name = opt.ID
		}
		liveModels.mu.RUnlock()
		return AIAssistModelInfo{ID: opt.ID, Enum: opt.Enum, Name: name}, true
	}
	if opt, ok := liveModels.byEnum[cleanID]; ok && isSmartRouteUsableBuiltinOption(opt) {
		name := strings.TrimSpace(opt.Name)
		if name == "" {
			name = opt.ID
		}
		liveModels.mu.RUnlock()
		return AIAssistModelInfo{ID: opt.ID, Enum: opt.Enum, Name: name}, true
	}
	liveModels.mu.RUnlock()

	for _, cand := range preferredSmartRouteBuiltinModels {
		if strings.EqualFold(cand.ID, cleanID) || cand.Enum == cleanID {
			return cand, true
		}
	}
	for _, opt := range fallbackModels {
		if (strings.EqualFold(opt.ID, cleanID) || opt.Enum == cleanID) && isSmartRouteUsableBuiltinOption(opt) {
			return AIAssistModelInfo{ID: opt.ID, Enum: opt.Enum, Name: opt.Name}, true
		}
	}
	return AIAssistModelInfo{}, false
}

// listSmartRouteBuiltinModels returns selectable Antigravity built-in models for Smart Route settings,
// with Gemini 4 Hydrogen (High) promoted to the top as the recommended default.
func (p *Proxy) listSmartRouteBuiltinModels(ctx context.Context) []SmartRouteBuiltinModelOption {
	if p != nil {
		port, _ := p.ActiveUpstream()
		if port > 0 {
			liveModels.mu.RLock()
			hasCatalog := len(liveModels.options) > 0
			liveModels.mu.RUnlock()
			if !hasCatalog && ctx != nil {
				rCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
				p.ensureLiveModels(rCtx)
				cancel()
			}
		}
	}

	snap, _ := liveModels.snapshot()
	seen := make(map[string]bool, len(snap.Models)+2)
	var out []SmartRouteBuiltinModelOption

	addOpt := func(id, name, provider string, rec bool) {
		low := strings.ToLower(strings.TrimSpace(id))
		if low == "" || seen[low] {
			return
		}
		seen[low] = true
		if strings.TrimSpace(name) == "" {
			name = id
		}
		out = append(out, SmartRouteBuiltinModelOption{
			ID:          id,
			Name:        name,
			Provider:    provider,
			Recommended: rec,
		})
	}

	// 1. Always promote Gemini 4 Hydrogen (High) first when available (or as canonical default).
	if defInfo, ok := lookupSmartRouteBuiltinModelByID(SmartRouteDefaultBuiltinModelID); ok {
		addOpt(defInfo.ID, defInfo.Name, "gemini", true)
	} else {
		addOpt(SmartRouteDefaultBuiltinModelID, SmartRouteDefaultBuiltinModelName, "gemini", true)
	}

	// 2. Append remaining usable live models in curated catalog order.
	for _, opt := range snap.Models {
		if !isSmartRouteUsableBuiltinOption(opt) {
			continue
		}
		addOpt(opt.ID, opt.Name, opt.Provider, strings.EqualFold(opt.ID, SmartRouteDefaultBuiltinModelID))
	}

	// 3. Ensure fast Flash Lite option is also selectable if present in live catalog.
	liveModels.mu.RLock()
	for _, id := range []string{"gemini-3.5-flash-lite", "gemini-3.1-flash-lite", "gemini-3-flash"} {
		if opt, ok := liveModels.byID[id]; ok && isSmartRouteUsableBuiltinOption(opt) {
			addOpt(opt.ID, opt.Name, opt.Provider, false)
		}
	}
	liveModels.mu.RUnlock()

	return out
}

func (p *Proxy) resolveSmartRouteBuiltinCandidates(ctx context.Context, preferredID string) []AIAssistModelInfo {
	if p != nil {
		port, _ := p.ActiveUpstream()
		if port > 0 {
			liveModels.mu.RLock()
			hasCatalog := len(liveModels.byID) > 0
			liveModels.mu.RUnlock()
			if !hasCatalog && ctx != nil {
				rCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
				p.ensureLiveModels(rCtx)
				cancel()
			}
		}
	}

	seenEnum := make(map[string]bool)
	var chain []AIAssistModelInfo
	add := func(m AIAssistModelInfo) {
		if strings.TrimSpace(m.Enum) == "" || seenEnum[m.Enum] {
			return
		}
		seenEnum[m.Enum] = true
		chain = append(chain, m)
	}

	// 1. User's explicitly preferred built-in model (defaults to gemini-4-hydrogen-high).
	pref := strings.TrimSpace(preferredID)
	if pref == "" {
		pref = SmartRouteDefaultBuiltinModelID
	}
	if m, ok := lookupSmartRouteBuiltinModelByID(pref); ok {
		add(m)
	}

	// 2. Safe built-in fallback models present in live catalog first (if live catalog is loaded).
	liveModels.mu.RLock()
	hasLive := len(liveModels.byID) > 0
	if hasLive {
		for _, cand := range preferredSmartRouteBuiltinModels {
			if opt, ok := liveModels.byID[strings.ToLower(cand.ID)]; ok && isSmartRouteUsableBuiltinOption(opt) {
				name := strings.TrimSpace(opt.Name)
				if name == "" {
					name = cand.Name
				}
				add(AIAssistModelInfo{ID: opt.ID, Enum: opt.Enum, Name: name})
			}
		}
		// Any other usable Gemini/Claude model from curated picker if preferred family is absent on this tier.
		for _, opt := range liveModels.options {
			if isSmartRouteUsableBuiltinOption(opt) {
				add(AIAssistModelInfo{ID: opt.ID, Enum: opt.Enum, Name: opt.Name})
				if len(chain) >= 4 {
					break
				}
			}
		}
	}
	liveModels.mu.RUnlock()

	// 3. Static fallback when catalog hasn't populated yet (e.g. cold start or unit tests).
	if !hasLive {
		for _, cand := range preferredSmartRouteBuiltinModels {
			add(cand)
		}
	}

	if len(chain) == 0 {
		chain = append(chain, preferredSmartRouteBuiltinModels[0])
	}
	return chain
}

func (p *Proxy) resolveSmartRouteActiveDisplay(ctx context.Context, prefs SmartRoutePrefs) (modelID, modelName, engineLabel string, hasKey bool, maskedKey string) {
	mode := normalizeSmartRouteEngineMode(prefs.EngineMode)
	switch mode {
	case SmartRouteEngineFollowNext:
		m := p.ResolveNextPromptModel(ctx)
		id := strings.TrimSpace(m.ID)
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = id
		}
		return id, name, name, false, ""
	case SmartRouteEngineFollowAIAssist:
		m := p.ResolveAIAssistModel(ctx)
		id := strings.TrimSpace(m.ID)
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = id
		}
		return id, name, name, false, ""
	case SmartRouteEngineOpenAI, SmartRouteEngineGemini, SmartRouteEngineAnthropic:
		secret := ""
		if p != nil {
			secret = p.aiAssistPrefs.GetKeyForSlot(mode, prefs.CustomBaseURL)
		}
		_, _, _, mid, disp, _ := resolveCustomProviderConfig(mode, secret, prefs.CustomBaseURL, prefs.CustomModel)
		return mid, disp, disp, strings.TrimSpace(secret) != "", maskSecretAPIKey(secret)
	default:
		chain := p.resolveSmartRouteBuiltinCandidates(ctx, prefs.BuiltinModel)
		primary := chain[0]
		return primary.ID, primary.Name, primary.Name, false, ""
	}
}

// CallSmartRouteModelResponse invokes stateless routing inference using the independent Smart Route
// model preference (defaulting to Antigravity built-in Gemini 4 Hydrogen (High) with empirically tuned
// LOW thinking level and safe built-in fallback chain — never hijacked by translation-only small models).
func (p *Proxy) CallSmartRouteModelResponse(ctx context.Context, prompt string) (reply string, engineLabel string, err error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "", "", fmt.Errorf("empty prompt")
	}
	if p == nil {
		return "", "", fmt.Errorf("proxy is nil")
	}

	tryCustom := func(slotLabel, mode, apiKey, baseURL, modelID string, active bool) (string, string, error) {
		if !active || mode == "" || mode == AIAssistEngineBuiltin {
			return "", "", fmt.Errorf("%s custom channel not active", slotLabel)
		}
		if vErr := p.validateAIAssistBaseURL(baseURL, "", i18n.LangEn); vErr != nil {
			return "", "", vErr
		}
		select {
		case customAIAssistSem <- struct{}{}:
			defer func() { <-customAIAssistSem }()
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
		out, cErr := callCustomAIAssistEndpoint(ctx, mode, apiKey, baseURL, modelID, prompt)
		if cErr != nil {
			return "", "", fmt.Errorf("%s", redactCustomAIAssistError(cErr, apiKey))
		}
		return strings.TrimSpace(out), fmt.Sprintf("%s:%s:%s", slotLabel, mode, modelID), nil
	}

	tryBuiltinChain := func(preferredModelID string) (string, string, error) {
		port, _ := p.ActiveUpstream()
		if p.lsModelResponseHook == nil && port <= 0 {
			return "", "", fmt.Errorf("builtin language_server upstream unavailable")
		}
		candidates := p.resolveSmartRouteBuiltinCandidates(ctx, preferredModelID)
		// Bound attempts to primary + at most 2 fast built-in fallbacks.
		if len(candidates) > 3 {
			candidates = candidates[:3]
		}
		var bErrs []string
		for idx, cand := range candidates {
			if ctx.Err() != nil {
				bErrs = append(bErrs, ctx.Err().Error())
				break
			}
			// Give primary model up to 75% of remaining budget (when fallbacks exist) so a hung model
			// still leaves headroom for a fast fallback; single-model hook/last candidate uses full ctx.
			callCtx := ctx
			var cancel context.CancelFunc
			if idx == 0 && len(candidates) > 1 && p.lsModelResponseHook == nil {
				if dl, ok := ctx.Deadline(); ok {
					rem := time.Until(dl)
					if rem > 4*time.Second {
						callCtx, cancel = context.WithTimeout(ctx, rem*3/4)
					}
				}
			}
			candCopy := cand
			out, info, bErr := p.callBuiltinLSModelResponseWithThinking(callCtx, prompt, &candCopy, "auto")
			if cancel != nil {
				cancel()
			}
			if bErr == nil && strings.TrimSpace(out) != "" {
				modelTag := strings.TrimSpace(info.ID)
				if modelTag == "" {
					modelTag = strings.TrimSpace(info.Enum)
				}
				return strings.TrimSpace(out), "builtin:" + modelTag, nil
			}
			if bErr != nil {
				bErrs = append(bErrs, cand.ID+": "+bErr.Error())
			} else {
				bErrs = append(bErrs, cand.ID+": empty response")
			}
			// Do not loop through fallbacks on test hooks when caller explicitly timed out/canceled.
			if ctx.Err() != nil {
				break
			}
			// In unit tests with a generic lsModelResponseHook returning a single error, only retry if it's not a context error;
			// cap hook attempts to 1 unless the hook differentiates by modelEnum.
			if p.lsModelResponseHook != nil && idx >= 1 {
				break
			}
		}
		return "", "", fmt.Errorf("%s", strings.Join(bErrs, "; "))
	}

	var errs []string
	srPrefs := loadSmartRoutePrefs()
	srMode := normalizeSmartRouteEngineMode(srPrefs.EngineMode)

	switch srMode {
	case SmartRouteEngineBuiltin:
		// Default independent path: directly invoke configured built-in model (default: Gemini 4 Hydrogen High)
		// with safe built-in fallbacks ONLY. Never fall back to translation-only external small models.
		if out, eng, bErr := tryBuiltinChain(srPrefs.BuiltinModel); bErr == nil && out != "" {
			return out, eng, nil
		} else if bErr != nil {
			errs = append(errs, "builtin: "+bErr.Error())
		}

	case SmartRouteEngineFollowNext:
		aiPrefs := p.AIAssistPrefs()
		npMode := normalizeNextPromptEngineMode(aiPrefs.NextPromptEngineMode)
		if npMode == AIAssistEngineBuiltin {
			if out, eng, bErr := tryBuiltinChain(srPrefs.BuiltinModel); bErr == nil && out != "" {
				return out, eng, nil
			} else if bErr != nil {
				errs = append(errs, "next_prompt_builtin: "+bErr.Error())
			}
		} else if npMode != "" {
			mode, apiKey, baseURL, modelID, _, active := p.activeCustomNextPromptConfig()
			if out, eng, cErr := tryCustom("next_prompt", mode, apiKey, baseURL, modelID, active); cErr == nil && out != "" {
				return out, eng, nil
			} else if cErr != nil {
				errs = append(errs, "next_prompt: "+cErr.Error())
			}
		} else {
			// NextPrompt inherits primary AI Assist when unset
			mode, apiKey, baseURL, modelID, _, active := p.activeCustomAIAssistConfig()
			if mode != "" && mode != AIAssistEngineBuiltin && active {
				if out, eng, cErr := tryCustom("next_prompt", mode, apiKey, baseURL, modelID, active); cErr == nil && out != "" {
					return out, eng, nil
				} else if cErr != nil {
					errs = append(errs, "next_prompt: "+cErr.Error())
				}
			}
		}
		if ctx.Err() == nil {
			if out, eng, bErr := tryBuiltinChain(srPrefs.BuiltinModel); bErr == nil && out != "" {
				return out, eng, nil
			} else if bErr != nil {
				errs = append(errs, "builtin: "+bErr.Error())
			}
		}

	case SmartRouteEngineFollowAIAssist:
		mode, apiKey, baseURL, modelID, _, active := p.activeCustomAIAssistConfig()
		if mode != "" && mode != AIAssistEngineBuiltin && active {
			if out, eng, cErr := tryCustom("ai_assist", mode, apiKey, baseURL, modelID, active); cErr == nil && out != "" {
				return out, eng, nil
			} else if cErr != nil {
				errs = append(errs, "ai_assist: "+cErr.Error())
			}
		}
		if ctx.Err() == nil {
			if out, eng, bErr := tryBuiltinChain(srPrefs.BuiltinModel); bErr == nil && out != "" {
				return out, eng, nil
			} else if bErr != nil {
				errs = append(errs, "builtin: "+bErr.Error())
			}
		}

	case SmartRouteEngineOpenAI, SmartRouteEngineGemini, SmartRouteEngineAnthropic:
		secret := p.aiAssistPrefs.GetKeyForSlot(srMode, srPrefs.CustomBaseURL)
		mode, apiKey, baseURL, modelID, _, active := resolveCustomProviderConfig(srMode, secret, srPrefs.CustomBaseURL, srPrefs.CustomModel)
		if out, eng, cErr := tryCustom("smart_route", mode, apiKey, baseURL, modelID, active); cErr == nil && out != "" {
			return out, eng, nil
		} else if cErr != nil {
			errs = append(errs, "smart_route_custom: "+cErr.Error())
		}
		if ctx.Err() == nil {
			if out, eng, bErr := tryBuiltinChain(srPrefs.BuiltinModel); bErr == nil && out != "" {
				return out, eng, nil
			} else if bErr != nil {
				errs = append(errs, "builtin: "+bErr.Error())
			}
		}
	}

	if len(errs) == 0 {
		return "", "", fmt.Errorf("no inference engine available")
	}
	return "", "", fmt.Errorf("%s", strings.Join(errs, "; "))
}

type smartRoutePromptWorkspace struct {
	ProjectID    string   `json:"projectId,omitempty"`
	WorkspaceURI string   `json:"workspaceUri,omitempty"`
	Name         string   `json:"name"`
	Dir          string   `json:"dir,omitempty"`
	Stack        string   `json:"stack,omitempty"`
	Dirs         string   `json:"dirs,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	RecentTopics []string `json:"recentTopics,omitempty"`
	IsContainer  bool     `json:"isContainer,omitempty"`
}

type smartRoutePromptConversation struct {
	TargetCascadeID   string   `json:"targetCascadeId"`
	Title             string   `json:"title"`
	Summary           string   `json:"summary,omitempty"`
	RecentUserIntents []string `json:"recentUserIntents,omitempty"`
	WorkspaceName     string   `json:"workspaceName"`
	ProjectID         string   `json:"projectId,omitempty"`
	Age               string   `json:"age,omitempty"`
}

func buildSmartRouteLLMPrompt(cleanPrompt string, cleanAttachments []string, snap *smartRouteIndexSnapshot, lang string) string {
	prompt, _ := buildSmartRouteLLMPromptWithMeta(cleanPrompt, cleanAttachments, snap, lang)
	return prompt
}

func buildSmartRouteLLMPromptWithMeta(cleanPrompt string, cleanAttachments []string, snap *smartRouteIndexSnapshot, lang string) (string, []SmartRouteShortlistItem) {
	wsItems := make([]smartRoutePromptWorkspace, 0, len(snap.Workspaces))
	for _, ws := range snap.Workspaces {
		// Omit verbose workspaceUri when authoritative projectId is already present (cuts ~40% JSON bloat).
		uriField := ""
		if ws.ProjectID == "" {
			uriField = ws.WorkspaceURI
		}
		wsItems = append(wsItems, smartRoutePromptWorkspace{
			ProjectID:    ws.ProjectID,
			WorkspaceURI: uriField,
			Name:         ws.DisplayName,
			Dir:          ws.DirBase,
			Stack:        truncateSmartRouteRunes(ws.StackHint, 100),
			Dirs:         truncateSmartRouteRunes(ws.DirHint, 80),
			Summary:      truncateSmartRouteRunes(ws.DocSummary, 180),
			RecentTopics: ws.RecentTopics,
			IsContainer:  ws.IsParentContainer,
		})
	}
	shortlisted, shortlistMeta := selectHybridShortlistConversationsDetailed(cleanPrompt, cleanAttachments, snap)
	convItems := make([]smartRoutePromptConversation, 0, len(shortlisted))
	for i, c := range shortlisted {
		sumField := ""
		if c.Summary != "" && !strings.EqualFold(strings.TrimSpace(c.Summary), strings.TrimSpace(c.Title)) {
			sumField = truncateSmartRouteRunes(c.Summary, 90)
		}
		// Keep prior user intents compact (full 2 turns for top 16 freshest/most-relevant, last 1 turn for remainder).
		var turns []string
		if len(c.PriorUserTurns) > 0 {
			if i < 16 {
				for _, pt := range c.PriorUserTurns {
					turns = append(turns, truncateSmartRouteRunes(pt, 95))
				}
			} else {
				turns = []string{truncateSmartRouteRunes(c.PriorUserTurns[len(c.PriorUserTurns)-1], 80)}
			}
		}
		convItems = append(convItems, smartRoutePromptConversation{
			TargetCascadeID:   c.CascadeID,
			Title:             truncateSmartRouteRunes(c.Title, 80),
			Summary:           sumField,
			RecentUserIntents: turns,
			WorkspaceName:     c.WorkspaceName,
			ProjectID:         c.ProjectID,
			Age:               c.RelativeAge,
		})
	}
	wsJSON, _ := json.Marshal(wsItems)
	convJSON, _ := json.Marshal(convItems)
	langName := smartRouteLangEnglishName(lang)

	attLine := ""
	if len(cleanAttachments) > 0 {
		attLine = "\nAttached filenames: " + strings.Join(cleanAttachments, ", ")
	}

	prompt := fmt.Sprintf(`You are a precision semantic router for developer workspaces and recent conversations.
Route the user's message to 1–3 ranked candidates strictly from:
1. "create_in_workspace": start a NEW chat in an indexed workspace (copy exact projectId from Workspaces JSON).
2. "continue_conversation": continue a specific existing conversation (copy exact targetCascadeId from RecentConversations JSON).
3. "create_standalone": outside-of-project standalone chat (projectId: "outside-of-project").

Decision Hierarchy (follow strictly):
1. EXPLICIT PATH / REPO SPECIFICITY:
   - Pick the MOST SPECIFIC deepest child workspace matching any file path, directory, domain, or repo name.
   - Workspaces with "isContainer":true are parent folders holding child repos; NEVER pick a container when a specific child workspace matches, unless the prompt asks about machine-wide OS load/environment or cross-directory file management.
2. NEW CHAT vs CONTINUE CONVERSATION (critical boundary):
   - Structured new-task specs starting with Markdown headings ("# 任务目标", "# Role", "/boost", "/plan") OR explicit fresh-topic openers ("一个新的...", "新建...", "帮我调研...", "看一下我下载的...") are ALWAYS NEW chats ("create_in_workspace" or "create_standalone") — NEVER "continue_conversation", even if a recent chat used a similar template!
   - Choose "continue_conversation" when a conversational prompt directly follows up on a specific recent thread's "title"/"recentUserIntents":
     * Especially strong when the thread was active very recently ("just now", "1m–15m ago") AND the prompt adds follow-up feedback, an implicit bug report, or a refinement referring to the ongoing work (e.g. "这里没生效", "另外还有个问题", "按这个方案改", "继续补充一下").
   - Whenever continuing a recent thread vs opening a new chat in that same workspace are BOTH plausible, return BOTH candidates with calibrated confidence <= 0.78 (NEVER emit a lone 0.92 "continue_conversation" unless unmistakably a direct reply to that exact thread!).
3. SIBLING REPOS & MULTI-REPO AMBIGUITY:
   - Use "stack", "dirs", "summary", "dir", and "recentTopics" to distinguish sibling repos sharing a family prefix.
   - If the prompt spans MULTIPLE repos ("把A和B对齐", "这几个项目统一...") OR is underspecified across plausible workspaces ("优化登录页", "那个部署脚本", vague 1-liners), return 2–3 plausible candidates with medium confidence (0.45–0.74).
4. STANDALONE vs WORKSPACE:
   - Choose "create_standalone" for general knowledge, daily life, news/article translation, recipes, or generic Q&A unrelated to indexed repos.

Output & Calibration:
- NEVER invent projectId or targetCascadeId outside the JSON lists.
- Set top confidence >= 0.86 (and margin >= 0.18 over #2) ONLY when BOTH action and target are completely unambiguous.
- Write each "reason" concisely in %s (max 50 chars, no emojis).
- Output STRICT JSON ONLY (no markdown fences, no prose):
{"candidates":[{"action":"create_in_workspace|create_standalone|continue_conversation","projectId":"...","workspaceUri":"","targetCascadeId":"","confidence":0.90,"reason":"..."}]}

Workspaces JSON:
%s

RecentConversations JSON:
%s

User Prompt:
%s%s`, langName, string(wsJSON), string(convJSON), cleanPrompt, attLine)
	return prompt, shortlistMeta
}

type smartRouteLLMRawCandidate struct {
	Action          string  `json:"action"`
	ProjectID       string  `json:"projectId"`
	WorkspaceURI    string  `json:"workspaceUri"`
	TargetCascadeID string  `json:"targetCascadeId"`
	Confidence      float64 `json:"confidence"`
	Reason          string  `json:"reason"`
}

type smartRouteLLMRawEnvelope struct {
	Candidates []smartRouteLLMRawCandidate `json:"candidates"`
}

func extractJSONObjectSubstring(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if m := reSmartRouteJSONFence.FindStringSubmatch(trimmed); len(m) == 2 {
		trimmed = strings.TrimSpace(m[1])
	}
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		return trimmed[start : end+1]
	}
	return trimmed
}

func confidenceLevelForScore(score float64) string {
	switch {
	case score >= smartRouteHighConfThreshold:
		return "high"
	case score >= 0.50:
		return "medium"
	default:
		return "low"
	}
}

func clampSmartRouteConfidence(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0.5
	}
	if v < 0.05 {
		return 0.05
	}
	if v > 0.99 {
		return 0.99
	}
	return math.Round(v*100) / 100
}

// validateSmartRouteLLMCandidates enforces strict server-side anti-hallucination validation against snap.
func validateSmartRouteLLMCandidates(rawReply string, snap *smartRouteIndexSnapshot, lang string) ([]SmartRouteCandidate, bool, error) {
	valid, dropped, _, err := validateSmartRouteLLMCandidatesWithTrace(rawReply, snap, lang)
	return valid, dropped, err
}

func validateSmartRouteLLMCandidatesWithTrace(rawReply string, snap *smartRouteIndexSnapshot, lang string) ([]SmartRouteCandidate, bool, []SmartRouteDroppedCandidate, error) {
	jsonStr := extractJSONObjectSubstring(rawReply)
	var env smartRouteLLMRawEnvelope
	if err := json.Unmarshal([]byte(jsonStr), &env); err != nil {
		// Also tolerate bare JSON array of candidates
		var arr []smartRouteLLMRawCandidate
		if arrErr := json.Unmarshal([]byte(strings.TrimSpace(rawReply)), &arr); arrErr != nil {
			return nil, false, nil, err
		}
		env.Candidates = arr
	}
	if len(env.Candidates) == 0 {
		return nil, false, nil, fmt.Errorf("empty candidates array")
	}

	standaloneLabel := smartRouteStandaloneName(lang)
	seen := make(map[string]bool)
	var valid []SmartRouteCandidate
	var droppedList []SmartRouteDroppedCandidate
	droppedHallucination := false

	recordDrop := func(rc smartRouteLLMRawCandidate, dropReason string) {
		droppedHallucination = true
		droppedList = append(droppedList, SmartRouteDroppedCandidate{
			Action:          strings.TrimSpace(rc.Action),
			ProjectID:       strings.TrimSpace(rc.ProjectID),
			WorkspaceURI:    strings.TrimSpace(rc.WorkspaceURI),
			TargetCascadeID: strings.TrimSpace(rc.TargetCascadeID),
			Confidence:      clampSmartRouteConfidence(rc.Confidence),
			Reason:          truncateSmartRouteRunes(redactSensitiveForAI(strings.TrimSpace(rc.Reason)), 90),
			DropReason:      dropReason,
		})
	}

	for _, rc := range env.Candidates {
		action := strings.ToLower(strings.TrimSpace(rc.Action))
		pid := strings.TrimSpace(rc.ProjectID)
		uri := strings.TrimSpace(rc.WorkspaceURI)
		cid := strings.TrimSpace(rc.TargetCascadeID)
		conf := clampSmartRouteConfidence(rc.Confidence)
		reason := truncateSmartRouteRunes(redactSensitiveForAI(strings.TrimSpace(rc.Reason)), 90)

		// Normalize legacy/synonym action names if a model uses them while still enforcing strict ID checks.
		if action == "standalone" || (action == SmartRouteActionCreateWorkspace && pid == SmartRouteStandaloneProjectID && uri == "") {
			action = SmartRouteActionCreateStandalone
		}

		switch action {
		case SmartRouteActionContinue:
			if cid == "" {
				recordDrop(rc, "missing targetCascadeId")
				continue
			}
			conv := snap.ConvByID[cid]
			if conv == nil {
				// Hallucinated or health-filtered cascadeId -> reject!
				recordDrop(rc, "targetCascadeId not in healthy conversation pool")
				continue
			}
			dedupKey := "continue|" + conv.CascadeID
			if seen[dedupKey] {
				continue
			}
			seen[dedupKey] = true
			if reason == "" {
				reason = smartRouteReasonContinueMatch(lang)
			}
			valid = append(valid, SmartRouteCandidate{
				Action:          SmartRouteActionContinue,
				ProjectID:       conv.ProjectID,
				WorkspaceURI:    conv.WorkspaceURI,
				WorkspaceName:   conv.WorkspaceName,
				WorkspacePath:   conv.WorkspacePath,
				TargetCascadeID: conv.CascadeID,
				TargetTitle:     conv.Title,
				LastActiveTime:  conv.LastModified.UTC().Format(time.RFC3339),
				Cloud:           conv.Cloud,
				Backend:         conv.Backend,
				Confidence:      conf,
				ConfidenceLevel: confidenceLevelForScore(conf),
				Reason:          reason,
			})

		case SmartRouteActionCreateWorkspace:
			var matched *smartRouteWorkspaceProfile
			if pid != "" {
				matched = snap.ByProjectID[pid]
				if matched == nil {
					recordDrop(rc, "projectId not in visible workspaces")
					continue
				}
				if uri != "" && matched.WorkspaceURI != "" && normalizeURI(uri) != normalizeURI(matched.WorkspaceURI) {
					recordDrop(rc, "workspaceUri conflicts with authoritative projectId")
					continue
				}
			} else if uri != "" {
				matched = snap.ByNormURI[normalizeURI(uri)]
				if matched == nil {
					recordDrop(rc, "workspaceUri not in visible workspaces")
					continue
				}
			} else {
				recordDrop(rc, "missing both projectId and workspaceUri")
				continue
			}
			dedupKey := "ws|" + matched.Key
			if seen[dedupKey] {
				continue
			}
			seen[dedupKey] = true
			if reason == "" {
				reason = smartRouteReasonWorkspaceTopic(lang, matched.DisplayName)
			}
			la := ""
			if !matched.LastActive.IsZero() {
				la = matched.LastActive.UTC().Format(time.RFC3339)
			}
			valid = append(valid, SmartRouteCandidate{
				Action:          SmartRouteActionCreateWorkspace,
				ProjectID:       matched.ProjectID,
				WorkspaceURI:    matched.WorkspaceURI,
				WorkspaceName:   matched.DisplayName,
				WorkspacePath:   matched.FullPath,
				LastActiveTime:  la,
				Cloud:           matched.Cloud,
				Backend:         matched.Backend,
				Confidence:      conf,
				ConfidenceLevel: confidenceLevelForScore(conf),
				Reason:          reason,
			})

		case SmartRouteActionCreateStandalone:
			if cid != "" {
				recordDrop(rc, "standalone action must not include targetCascadeId")
				continue
			}
			dedupKey := "standalone"
			if seen[dedupKey] {
				continue
			}
			seen[dedupKey] = true
			if reason == "" {
				reason = smartRouteReasonStandalone(lang)
			}
			valid = append(valid, SmartRouteCandidate{
				Action:          SmartRouteActionCreateStandalone,
				ProjectID:       SmartRouteStandaloneProjectID,
				WorkspaceURI:    "",
				WorkspaceName:   standaloneLabel,
				Confidence:      conf,
				ConfidenceLevel: confidenceLevelForScore(conf),
				Reason:          reason,
			})

		default:
			recordDrop(rc, fmt.Sprintf("unknown action %q", rc.Action))
		}
	}

	if len(valid) == 0 {
		return nil, droppedHallucination, droppedList, fmt.Errorf("no valid candidates after anti-hallucination check")
	}

	sort.SliceStable(valid, func(i, j int) bool {
		return valid[i].Confidence > valid[j].Confidence
	})
	if len(valid) > smartRouteMaxCandidates {
		valid = valid[:smartRouteMaxCandidates]
	}
	for i := range valid {
		valid[i].ID = fmt.Sprintf("cand_%d", i+1)
	}
	return valid, droppedHallucination, droppedList, nil
}

// scoreSmartRouteDeterministic provides zero-LLM deterministic BM25/IDF, path-specificity, and recency fallback scoring.
func scoreSmartRouteDeterministic(cleanPrompt string, cleanAttachments []string, snap *smartRouteIndexSnapshot, lang string) []SmartRouteCandidate {
	return scoreSmartRouteDeterministicV2(cleanPrompt, cleanAttachments, snap, lang, time.Now())
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func buildSmartRouteWorkspaceOptions(snap *smartRouteIndexSnapshot, lang string) []SmartRouteWorkspaceOption {
	opts := make([]SmartRouteWorkspaceOption, 0, len(snap.Workspaces)+1)
	opts = append(opts, SmartRouteWorkspaceOption{
		ProjectID:    SmartRouteStandaloneProjectID,
		WorkspaceURI: "",
		Name:         smartRouteStandaloneName(lang),
		IsStandalone: true,
	})
	for _, ws := range snap.Workspaces {
		la := ""
		if !ws.LastActive.IsZero() {
			la = ws.LastActive.UTC().Format(time.RFC3339)
		}
		opts = append(opts, SmartRouteWorkspaceOption{
			ProjectID:      ws.ProjectID,
			WorkspaceURI:   ws.WorkspaceURI,
			Name:           ws.DisplayName,
			Path:           ws.PathHint,
			Cloud:          ws.Cloud,
			Backend:        ws.Backend,
			LastActiveTime: la,
		})
	}
	return opts
}

// HandleSmartRoute handles POST /gateway/smart-route.
func (p *Proxy) HandleSmartRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// CSRF Protection: Validate Origin or Referer if present
	origin := r.Header.Get("Origin")
	if origin == "" {
		if ref := r.Header.Get("Referer"); ref != "" {
			if u, err := url.Parse(ref); err == nil && u.Scheme != "" && u.Host != "" {
				origin = fmt.Sprintf("%s://%s", u.Scheme, u.Host)
			}
		}
	}
	if origin != "" && !IsAllowedOrigin(origin, r.Host) {
		slog.Warn(fmt.Sprintf("[SmartRoute] Rejected request from untrusted origin: %s (host: %s)", origin, r.Host))
		http.Error(w, "Forbidden: untrusted origin", http.StatusForbidden)
		return
	}

	startedAt := time.Now()
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req SmartRouteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request payload", http.StatusBadRequest)
		return
	}

	lang := resolveRequestUILang(r)
	if explicitLang := i18n.NormalizeLang(strings.TrimSpace(req.Lang)); explicitLang != "" {
		lang = explicitLang
	}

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
	if cleanPrompt == "" && len(cleanAtts) == 0 {
		http.Error(w, "Prompt or attachment hint required", http.StatusBadRequest)
		return
	}

	// Ensure active upstream is discovered if possible (non-fatal if offline: local fallback still works!)
	_, _, _ = p.ensureActiveUpstream(r.Context())

	snap := p.buildSmartRouteIndex(r.Context(), lang)
	// Client already gone (e.g. iOS 15s timeout): skip inference, fallback and history.
	if r.Context().Err() != nil {
		return
	}
	wsOptions := buildSmartRouteWorkspaceOptions(snap, lang)
	prefs := loadSmartRoutePrefs()

	llmPrompt, shortlistMeta := buildSmartRouteLLMPromptWithMeta(cleanPrompt, cleanAtts, snap, lang)
	llmStart := time.Now()
	llmCtx, cancel := context.WithTimeout(r.Context(), p.smartRouteLLMTimeout())
	rawReply, engineUsed, llmErr := p.CallSmartRouteModelResponse(llmCtx, llmPrompt)
	cancel()
	llmElapsedMs := time.Since(llmStart).Milliseconds()
	if r.Context().Err() != nil {
		return
	}

	var candidates []SmartRouteCandidate
	var droppedCandidates []SmartRouteDroppedCandidate
	var detRef []SmartRouteCandidate
	degraded := false
	degradedReason := ""
	hadHallucination := false
	llmErrMsg := ""
	if llmErr != nil {
		llmErrMsg = truncateSmartRouteRunes(redactSensitiveForAI(llmErr.Error()), 600)
	}
	servedEngine := engineUsed

	if llmErr != nil {
		degraded = true
		degradedReason = "llm_unavailable"
		engineUsed = "deterministic_fallback"
		detRef = scoreSmartRouteDeterministicV2(cleanPrompt, cleanAtts, snap, lang, p.smartRouteNow())
		candidates = detRef
	} else {
		valid, dropped, dropList, vErr := validateSmartRouteLLMCandidatesWithTrace(rawReply, snap, lang)
		hadHallucination = dropped
		droppedCandidates = dropList
		if vErr != nil || len(valid) == 0 {
			if vErr != nil && llmErrMsg == "" {
				llmErrMsg = truncateSmartRouteRunes(redactSensitiveForAI(vErr.Error()), 600)
			}
			degraded = true
			if dropped {
				degradedReason = "hallucination_rejected"
			} else {
				degradedReason = "invalid_llm_output"
			}
			engineUsed = "deterministic_fallback"
			detRef = scoreSmartRouteDeterministicV2(cleanPrompt, cleanAtts, snap, lang, p.smartRouteNow())
			candidates = detRef
		} else {
			candidates = valid
			detRef = scoreSmartRouteDeterministicV2(cleanPrompt, cleanAtts, snap, lang, p.smartRouteNow())
		}
	}

	mode, countdownSec, candidates, calibrationReason := calibrateSmartRouteDecisionWithReason(cleanPrompt, cleanAtts, snap, candidates, degraded, hadHallucination, prefs)

	var parentContainers []string
	for _, ws := range snap.Workspaces {
		if ws.IsParentContainer {
			parentContainers = append(parentContainers, ws.DisplayName)
		}
	}
	var mentionedNames []string
	for _, mws := range findExplicitlyMentionedWorkspaces(cleanPrompt, cleanAtts, snap) {
		mentionedNames = append(mentionedNames, mws.DisplayName)
	}
	if len(detRef) > 3 {
		detRef = detRef[:3]
	}

	reqEngineMode := normalizeSmartRouteEngineMode(prefs.EngineMode)
	reqModel := prefs.BuiltinModel
	if isSmartRouteCustomEngineMode(reqEngineMode) && prefs.CustomModel != "" {
		reqModel = prefs.CustomModel
	}
	steps := []SmartRouteDecisionStep{
		{
			Stage:  "config",
			Status: "ok",
			Title:  "路由通道与策略配置",
			Detail: fmt.Sprintf("engineMode=%s | preferredModel=%s | auto=%ds | disambiguate=%ds | prompt=%d chars | attachments=%d",
				reqEngineMode, reqModel, prefs.AutoCountdownSec, prefs.DisambiguateCountdownSec, utf8.RuneCountInString(cleanPrompt), len(cleanAtts)),
		},
		{
			Stage:  "retrieval",
			Status: "ok",
			Title:  "工作区索引与阶段一混合精筛",
			Detail: fmt.Sprintf("workspaces=%d (containers=%d) | healthyConvs=%d -> shortlist=%d | explicitMentions=%d",
				len(snap.Workspaces), len(parentContainers), len(snap.Conversations), len(shortlistMeta), len(mentionedNames)),
		},
	}
	if llmErr != nil {
		steps = append(steps, SmartRouteDecisionStep{
			Stage:  "inference",
			Status: "error",
			Title:  "路由模型调用失败，触发确定性降级",
			Detail: fmt.Sprintf("elapsed=%dms | promptChars=%d | err=%s", llmElapsedMs, utf8.RuneCountInString(llmPrompt), llmErrMsg),
		})
	} else {
		steps = append(steps, SmartRouteDecisionStep{
			Stage:  "inference",
			Status: "ok",
			Title:  "路由模型推理完成",
			Detail: fmt.Sprintf("engine=%s | elapsed=%dms | promptChars=%d | replyChars=%d",
				servedEngine, llmElapsedMs, utf8.RuneCountInString(llmPrompt), utf8.RuneCountInString(rawReply)),
		})
		if len(droppedCandidates) > 0 || degraded {
			st := "warn"
			if degraded {
				st = "fallback"
			}
			steps = append(steps, SmartRouteDecisionStep{
				Stage:  "validation",
				Status: st,
				Title:  "反幻觉与输出结构校验",
				Detail: fmt.Sprintf("valid=%d | dropped=%d | degraded=%v (%s)", len(candidates), len(droppedCandidates), degraded, degradedReason),
			})
		} else {
			steps = append(steps, SmartRouteDecisionStep{
				Stage:  "validation",
				Status: "ok",
				Title:  "反幻觉与输出结构校验",
				Detail: fmt.Sprintf("all %d candidates verified against live workspace/conversation index (0 hallucinated)", len(candidates)),
			})
		}
	}
	calStatus := "ok"
	if degraded {
		calStatus = "fallback"
	} else if mode == SmartRouteModeDisambiguate10S {
		calStatus = "warn"
	}
	steps = append(steps, SmartRouteDecisionStep{
		Stage:  "calibration",
		Status: calStatus,
		Title:  "置信度校准与防误跳门禁",
		Detail: calibrationReason,
	})

	elapsedMs := time.Since(startedAt).Milliseconds()
	safeSentPrompt := truncateSmartRouteRunes(redactSensitiveForAI(llmPrompt), smartRouteMaxSentPromptRunes)
	safeRawReply := truncateSmartRouteRunes(redactSensitiveForAI(strings.TrimSpace(rawReply)), smartRouteMaxRawReplyRunes)
	debugTrace := &SmartRouteDebugTrace{
		RequestedEngineMode: reqEngineMode,
		RequestedModel:      reqModel,
		ServedEngine:        servedEngine,
		LLMError:            llmErrMsg,
		SentPromptChars:     utf8.RuneCountInString(llmPrompt),
		RawReplyChars:       utf8.RuneCountInString(rawReply),
		IndexedWorkspaces:   len(snap.Workspaces),
		ParentContainers:    parentContainers,
		MentionedWorkspaces: mentionedNames,
		IndexedConvPool:     len(snap.Conversations),
		ShortlistCount:      len(shortlistMeta),
		Shortlist:           shortlistMeta,
		DroppedCandidates:   droppedCandidates,
		DeterministicRef:    detRef,
		CalibrationReason:   calibrationReason,
		Steps:               steps,
	}

	histEntry := appendSmartRouteHistoryEntry(SmartRouteHistoryEntry{
		Prompt:            cleanPrompt,
		Attachments:       cleanAtts,
		Mode:              mode,
		CountdownSec:      countdownSec,
		Engine:            engineUsed,
		ElapsedMs:         elapsedMs,
		Degraded:          degraded,
		DegradedReason:    degradedReason,
		WorkspaceCount:    len(snap.Workspaces),
		ConversationCount: len(snap.Conversations),
		SentPrompt:        safeSentPrompt,
		HasSentPrompt:     safeSentPrompt != "",
		RawReply:          safeRawReply,
		DebugTrace:        debugTrace,
		Candidates:        candidates,
		Status:            "pending",
	})

	resp := SmartRouteResponse{
		Status:         "ok",
		RouteID:        histEntry.ID,
		Mode:           mode,
		CountdownSec:   countdownSec,
		Candidates:     candidates,
		Workspaces:     wsOptions,
		Degraded:       degraded,
		DegradedReason: degradedReason,
		Engine:         engineUsed,
		ElapsedMs:      elapsedMs,
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func validateSmartRouteOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		if ref := r.Header.Get("Referer"); ref != "" {
			if u, err := url.Parse(ref); err == nil && u.Scheme != "" && u.Host != "" {
				origin = fmt.Sprintf("%s://%s", u.Scheme, u.Host)
			}
		}
	}
	return origin == "" || IsAllowedOrigin(origin, r.Host)
}

func (p *Proxy) buildSmartRoutePrefsResponse(ctx context.Context, prefs SmartRoutePrefs) map[string]interface{} {
	norm := normalizeSmartRoutePrefs(prefs)
	resolvedID, resolvedName, engineLabel, hasKey, maskedKey := p.resolveSmartRouteActiveDisplay(ctx, norm)
	builtinModels := p.listSmartRouteBuiltinModels(ctx)
	return map[string]interface{}{
		"status":                   "ok",
		"showHistoryFolder":        norm.ShowHistoryFolder,
		"autoCountdownSec":         norm.AutoCountdownSec,
		"disambiguateCountdownSec": norm.DisambiguateCountdownSec,
		"engineMode":               norm.EngineMode,
		"builtinModel":             norm.BuiltinModel,
		"customBaseUrl":            norm.CustomBaseURL,
		"customModel":              norm.CustomModel,
		"hasCustomApiKey":          hasKey,
		"maskedApiKey":             maskedKey,
		"resolvedEngineLabel":      engineLabel,
		"resolvedModelId":          resolvedID,
		"resolvedModelName":        resolvedName,
		"defaultBuiltinModelId":    SmartRouteDefaultBuiltinModelID,
		"defaultBuiltinModelName":  SmartRouteDefaultBuiltinModelName,
		"builtinModels":            builtinModels,
		"updatedAt":                norm.UpdatedAt,
	}
}

// HandleSmartRoutePrefs serves GET/POST /gateway/smart-route/prefs.
func (p *Proxy) HandleSmartRoutePrefs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		prefs := loadSmartRoutePrefs()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.buildSmartRoutePrefsResponse(r.Context(), prefs))
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !validateSmartRouteOrigin(r) {
		http.Error(w, "Forbidden: untrusted origin", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var patch struct {
		ShowHistoryFolder        *bool   `json:"showHistoryFolder"`
		AutoCountdownSec         *int    `json:"autoCountdownSec"`
		DisambiguateCountdownSec *int    `json:"disambiguateCountdownSec"`
		EngineMode               *string `json:"engineMode"`
		BuiltinModel             *string `json:"builtinModel"`
		CustomBaseURL            *string `json:"customBaseUrl"`
		CustomModel              *string `json:"customModel"`
		CustomAPIKey             *string `json:"customApiKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		http.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	uiLang := resolveRequestUILang(r)
	cur := loadSmartRoutePrefs()
	if patch.ShowHistoryFolder != nil {
		cur.ShowHistoryFolder = *patch.ShowHistoryFolder
	}
	if patch.AutoCountdownSec != nil {
		cur.AutoCountdownSec = *patch.AutoCountdownSec
	}
	if patch.DisambiguateCountdownSec != nil {
		cur.DisambiguateCountdownSec = *patch.DisambiguateCountdownSec
	}
	if patch.EngineMode != nil {
		cur.EngineMode = normalizeSmartRouteEngineMode(*patch.EngineMode)
	}
	if patch.BuiltinModel != nil {
		bm := strings.TrimSpace(*patch.BuiltinModel)
		if len(bm) > 128 {
			writeJSONError(w, "Model ID must not exceed 128 characters", http.StatusBadRequest)
			return
		}
		if bm == "" {
			bm = SmartRouteDefaultBuiltinModelID
		}
		cur.BuiltinModel = bm
	}
	if patch.CustomBaseURL != nil {
		u := strings.TrimSpace(*patch.CustomBaseURL)
		if len(u) > 512 {
			writeJSONError(w, "Base URL must not exceed 512 characters", http.StatusBadRequest)
			return
		}
		cur.CustomBaseURL = u
	}
	if patch.CustomModel != nil {
		m := strings.TrimSpace(*patch.CustomModel)
		if len(m) > 128 {
			writeJSONError(w, "Model ID must not exceed 128 characters", http.StatusBadRequest)
			return
		}
		cur.CustomModel = m
	}
	if isSmartRouteCustomEngineMode(cur.EngineMode) && cur.CustomBaseURL != "" {
		if err := p.validateAIAssistBaseURL(cur.CustomBaseURL, r.Host, uiLang); err != nil {
			writeJSONError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if patch.CustomAPIKey != nil {
		k := strings.TrimSpace(*patch.CustomAPIKey)
		if len(k) > 2048 {
			writeJSONError(w, "API Key must not exceed 2048 characters", http.StatusBadRequest)
			return
		}
		if isSmartRouteCustomEngineMode(cur.EngineMode) {
			if err := p.aiAssistPrefs.SetKeyForSlot(cur.EngineMode, cur.CustomBaseURL, k); err != nil {
				http.Error(w, "Failed to persist smart route API key", http.StatusInternalServerError)
				return
			}
		}
	}
	saved, err := saveSmartRoutePrefs(cur)
	if err != nil {
		http.Error(w, "Failed to persist smart route preferences", http.StatusInternalServerError)
		return
	}
	if p != nil {
		p.events.NotifySmartRoutePrefsChanged()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(p.buildSmartRoutePrefsResponse(r.Context(), saved))
}

// HandleSmartRouteHistory serves GET/POST/DELETE /gateway/smart-route/history.
func (p *Proxy) HandleSmartRouteHistory(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		prefs := loadSmartRoutePrefs()
		if singleID := strings.TrimSpace(r.URL.Query().Get("id")); singleID != "" {
			item, ok := getSmartRouteHistoryEntry(singleID)
			if !ok {
				http.Error(w, "Not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "ok",
				"item":   item,
				"prefs":  prefs,
			})
			return
		}
		limit := 50
		if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
			if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= smartRouteMaxHistoryEntries {
				limit = n
			}
		}
		includePrompt := strings.TrimSpace(r.URL.Query().Get("includePrompt")) == "1"
		items := listSmartRouteHistory(limit)
		if !includePrompt {
			for i := range items {
				items[i].HasSentPrompt = strings.TrimSpace(items[i].SentPrompt) != ""
				items[i].SentPrompt = ""
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "ok",
			"items":  items,
			"prefs":  prefs,
		})
	case http.MethodPost:
		if !validateSmartRouteOrigin(r) {
			http.Error(w, "Forbidden: untrusted origin", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
		var req struct {
			RouteID             string   `json:"routeId"`
			Prompt              string   `json:"prompt"`
			Attachments         []string `json:"attachments"`
			Status              string   `json:"status"`
			Outcome             string   `json:"outcome"`
			ChosenAction        string   `json:"chosenAction"`
			ChosenProjectID     string   `json:"chosenProjectId"`
			ChosenWorkspaceName string   `json:"chosenWorkspaceName"`
			ChosenWorkspacePath string   `json:"chosenWorkspacePath"`
			ChosenCascadeID     string   `json:"chosenCascadeId"`
			ChosenTargetTitle   string   `json:"chosenTargetTitle"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid payload", http.StatusBadRequest)
			return
		}
		status := strings.TrimSpace(req.Status)
		if status != "pending" && status != "committed" && status != "cancelled" {
			status = "committed"
		}
		updated, _ := updateSmartRouteHistoryEntry(SmartRouteHistoryEntry{
			ID:                  strings.TrimSpace(req.RouteID),
			Prompt:              truncateSmartRouteRunes(redactSensitiveForAI(strings.TrimSpace(req.Prompt)), 1200),
			Attachments:         req.Attachments,
			Status:              status,
			Outcome:             strings.TrimSpace(req.Outcome),
			ChosenAction:        strings.TrimSpace(req.ChosenAction),
			ChosenProjectID:     strings.TrimSpace(req.ChosenProjectID),
			ChosenWorkspaceName: truncateSmartRouteRunes(strings.TrimSpace(req.ChosenWorkspaceName), 160),
			ChosenWorkspacePath: truncateSmartRouteRunes(strings.TrimSpace(req.ChosenWorkspacePath), 260),
			ChosenCascadeID:     strings.TrimSpace(req.ChosenCascadeID),
			ChosenTargetTitle:   truncateSmartRouteRunes(strings.TrimSpace(req.ChosenTargetTitle), 180),
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "ok",
			"item":   updated,
		})
	case http.MethodDelete:
		if !validateSmartRouteOrigin(r) {
			http.Error(w, "Forbidden: untrusted origin", http.StatusForbidden)
			return
		}
		clearAll := strings.TrimSpace(r.URL.Query().Get("all")) == "1"
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		removed := deleteSmartRouteHistory(id, clearAll)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "ok",
			"removed": removed,
		})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}
