package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	agyPlusPredictTimeout      = 3 * time.Second
	agyPlusMaxSuggestions      = 6
	agyPlusMaxSuggestionRunes  = 160
	agyPlusMaxInjectBodyBytes  = 32 * 1024
)

// agyPlusPredictInfoPathOverride allows tests to redirect discovery to a temp file.
var agyPlusPredictInfoPathOverride string

var agyPlusHTTPClient = &http.Client{
	Timeout: agyPlusPredictTimeout,
}

type agyPlusPredictInfo struct {
	Port      int    `json:"port"`
	PID       int    `json:"pid"`
	Token     string `json:"token"`
	UpdatedAt int64  `json:"updatedAt"`
}

func resolveAgyPlusPredictInfoPath() string {
	if agyPlusPredictInfoPathOverride != "" {
		return agyPlusPredictInfoPathOverride
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity", "plugin_data", "agy-plus", "predict-http.json")
}

func loadLiveAgyPlusPredictInfo() (agyPlusPredictInfo, bool) {
	infoPath := resolveAgyPlusPredictInfoPath()
	if infoPath == "" {
		return agyPlusPredictInfo{}, false
	}
	raw, err := os.ReadFile(infoPath)
	if err != nil || len(raw) == 0 {
		return agyPlusPredictInfo{}, false
	}
	var info agyPlusPredictInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return agyPlusPredictInfo{}, false
	}
	if info.Port < 1 || info.Port > 65535 || info.PID <= 0 || strings.TrimSpace(info.Token) == "" {
		return agyPlusPredictInfo{}, false
	}
	// Verify the agy-plus process is still alive so stale info files fail fast.
	if err := syscall.Kill(info.PID, 0); err != nil && err != syscall.EPERM {
		return agyPlusPredictInfo{}, false
	}
	return info, true
}

func (p *Proxy) canUseAgyPlusPredict() bool {
	if p == nil {
		return false
	}
	_, ok := loadLiveAgyPlusPredictInfo()
	return ok
}

func sanitizeInjectedSuggestions(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, item := range raw {
		if hasUnexpectedControlRune(item) {
			continue
		}
		clean := strings.TrimSpace(strings.Join(strings.Fields(redactSensitiveForAI(item)), " "))
		if clean == "" {
			continue
		}
		if garbled, _ := detectGarbledNextPromptSuggestion(clean); garbled {
			continue
		}
		if utf8.RuneCountInString(clean) > agyPlusMaxSuggestionRunes {
			clean = truncateRunesTail(clean, agyPlusMaxSuggestionRunes)
		}
		key := strings.ToLower(clean)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, clean)
		if len(out) >= agyPlusMaxSuggestions {
			break
		}
	}
	return out
}

func (p *Proxy) fetchAgyPlusSuggestions(ctx context.Context, cascadeID string) ([]string, error) {
	info, ok := loadLiveAgyPlusPredictInfo()
	if !ok {
		return nil, fmt.Errorf("agy-plus predict bridge unavailable")
	}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/predict?conversationId=%s", info.Port, url.QueryEscape(cascadeID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(info.Token))
	req.Header.Set("Accept", "application/json")

	resp, err := agyPlusHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agy-plus predict HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, err
	}
	var payload struct {
		Suggestions []string `json:"suggestions"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	return sanitizeInjectedSuggestions(payload.Suggestions), nil
}

// HandleAIAssistNextPromptInject accepts POST /gateway/ai-assist/next-prompt/inject from local
// external smart prompt providers (e.g. agy-plus) and immediately pushes updated suggestions to
// active iOS/Web stream subscribers.
func (p *Proxy) HandleAIAssistNextPromptInject(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, agyPlusMaxInjectBodyBytes))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var req struct {
		CascadeID   string   `json:"cascadeId"`
		Suggestions []string `json:"suggestions"`
		Source      string   `json:"source"`
	}
	if err := json.Unmarshal(rawBody, &req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	cascadeID := strings.TrimSpace(req.CascadeID)
	if cascadeID == "" || !cascadeIDRe.MatchString(cascadeID) {
		http.Error(w, "invalid cascadeId", http.StatusBadRequest)
		return
	}
	cleaned := sanitizeInjectedSuggestions(req.Suggestions)
	if len(cleaned) == 0 {
		http.Error(w, "suggestions must not be empty", http.StatusBadRequest)
		return
	}
	source := strings.TrimSpace(req.Source)
	if source != SuggestionSourceNative && source != SuggestionSourcePredicted {
		source = SuggestionSourcePredicted
	}

	p.nextPrompt.putInjected(cascadeID, cleaned, source)
	slog.Info("[NextPrompt] ✨ injected smart prompts",
		"cascade_id", shortCascadeID(cascadeID),
		"count", len(cleaned),
		"source", source,
	)
	p.notifyStreamTouch(cascadeID)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":          true,
		"cascadeId":   cascadeID,
		"count":       len(cleaned),
		"suggestions": cleaned,
		"source":      source,
	})
}
