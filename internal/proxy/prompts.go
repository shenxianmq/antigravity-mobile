package proxy

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// agyPlusPromptsPathOverride allows tests to redirect prompts.json discovery to a temp file.
var agyPlusPromptsPathOverride string

// AgyPlusPromptItem mirrors one entry in ~/.gemini/antigravity/plugin_data/agy-plus/prompts.json.
type AgyPlusPromptItem struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	Content    string `json:"content"`
	Action     string `json:"action"`
	Note       string `json:"note,omitempty"`
	CreatedAt  int64  `json:"createdAt,omitempty"`
	UpdatedAt  int64  `json:"updatedAt,omitempty"`
	LastUsedAt int64  `json:"lastUsedAt,omitempty"`
}

// AgyPlusPromptsResponse is returned by GET /gateway/prompts.
type AgyPlusPromptsResponse struct {
	Version    int                 `json:"version"`
	Available  bool                `json:"available"`
	Categories []string            `json:"categories"`
	Items      []AgyPlusPromptItem `json:"items"`
	UpdatedAt  int64               `json:"updatedAt,omitempty"`
	Error      string              `json:"error,omitempty"`
}

type agyPlusPromptsStoreFile struct {
	Version    int                 `json:"version"`
	Categories []string            `json:"categories"`
	Items      []AgyPlusPromptItem `json:"items"`
}

type agyPlusPromptsCache struct {
	mu      sync.Mutex
	path    string
	modNano int64
	size    int64
	resp    AgyPlusPromptsResponse
	valid   bool
}

var (
	globalAgyPlusPromptsCache   agyPlusPromptsCache
	globalAgyPlusPromptsWriteMu sync.Mutex
)

func resolveAgyPlusPromptsPath() string {
	if agyPlusPromptsPathOverride != "" {
		return agyPlusPromptsPathOverride
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity", "plugin_data", "agy-plus", "prompts.json")
}

func normalizeAgyPlusPromptsResponse(doc agyPlusPromptsStoreFile, modMs int64) AgyPlusPromptsResponse {
	items := make([]AgyPlusPromptItem, 0, len(doc.Items))
	for _, raw := range doc.Items {
		id := strings.TrimSpace(raw.ID)
		name := strings.TrimSpace(raw.Name)
		content := strings.TrimSpace(raw.Content)
		if id == "" || name == "" || content == "" {
			continue
		}
		cat := strings.TrimSpace(raw.Category)
		if cat == "" {
			cat = "常用"
		}
		action := "fill"
		if strings.TrimSpace(raw.Action) == "send" {
			action = "send"
		}
		items = append(items, AgyPlusPromptItem{
			ID:         id,
			Name:       name,
			Category:   cat,
			Content:    content,
			Action:     action,
			Note:       strings.TrimSpace(raw.Note),
			CreatedAt:  raw.CreatedAt,
			UpdatedAt:  raw.UpdatedAt,
			LastUsedAt: raw.LastUsedAt,
		})
	}

	seenCat := make(map[string]bool, len(doc.Categories)+4)
	categories := make([]string, 0, len(doc.Categories)+4)
	pushCat := func(c string) {
		trimmed := strings.TrimSpace(c)
		if trimmed == "" || seenCat[trimmed] {
			return
		}
		seenCat[trimmed] = true
		categories = append(categories, trimmed)
	}
	for _, c := range doc.Categories {
		pushCat(c)
	}
	for _, item := range items {
		pushCat(item.Category)
	}

	version := doc.Version
	if version <= 0 {
		version = 1
	}
	return AgyPlusPromptsResponse{
		Version:    version,
		Available:  true,
		Categories: categories,
		Items:      items,
		UpdatedAt:  modMs,
	}
}

func loadAgyPlusPromptsSnapshot() AgyPlusPromptsResponse {
	p := resolveAgyPlusPromptsPath()
	empty := AgyPlusPromptsResponse{
		Version:    1,
		Available:  false,
		Categories: []string{},
		Items:      []AgyPlusPromptItem{},
	}
	if p == "" {
		return empty
	}
	info, err := os.Stat(p)
	if err != nil {
		return empty
	}
	modNano := info.ModTime().UnixNano()
	size := info.Size()

	globalAgyPlusPromptsCache.mu.Lock()
	if globalAgyPlusPromptsCache.valid &&
		globalAgyPlusPromptsCache.path == p &&
		globalAgyPlusPromptsCache.modNano == modNano &&
		globalAgyPlusPromptsCache.size == size {
		cached := globalAgyPlusPromptsCache.resp
		globalAgyPlusPromptsCache.mu.Unlock()
		return cached
	}
	globalAgyPlusPromptsCache.mu.Unlock()

	raw, err := os.ReadFile(p)
	if err != nil {
		empty.Error = "read prompts.json failed"
		return empty
	}
	var doc agyPlusPromptsStoreFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		empty.Error = "prompts.json invalid json"
		return empty
	}
	resp := normalizeAgyPlusPromptsResponse(doc, info.ModTime().UnixMilli())

	globalAgyPlusPromptsCache.mu.Lock()
	globalAgyPlusPromptsCache.path = p
	globalAgyPlusPromptsCache.modNano = modNano
	globalAgyPlusPromptsCache.size = size
	globalAgyPlusPromptsCache.resp = resp
	globalAgyPlusPromptsCache.valid = true
	globalAgyPlusPromptsCache.mu.Unlock()
	return resp
}

// HandlePrompts serves GET /gateway/prompts (mirror of agy-plus prompts.json).
func (p *Proxy) HandlePrompts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	resp := loadAgyPlusPromptsSnapshot()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

type agyPlusPromptUseRequest struct {
	ID string `json:"id"`
}

func invalidateAgyPlusPromptsCache() {
	globalAgyPlusPromptsCache.mu.Lock()
	globalAgyPlusPromptsCache.valid = false
	globalAgyPlusPromptsCache.mu.Unlock()
}

func recordAgyPlusPromptUse(id string, nowMs int64) (AgyPlusPromptsResponse, int, error) {
	targetID := strings.TrimSpace(id)
	if targetID == "" {
		return AgyPlusPromptsResponse{}, http.StatusBadRequest, errors.New("prompt id is required")
	}

	globalAgyPlusPromptsWriteMu.Lock()
	defer globalAgyPlusPromptsWriteMu.Unlock()

	p := resolveAgyPlusPromptsPath()
	if p == "" {
		return AgyPlusPromptsResponse{}, http.StatusNotFound, errors.New("prompts.json path unavailable")
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return AgyPlusPromptsResponse{}, http.StatusNotFound, errors.New("prompts.json not found")
		}
		return AgyPlusPromptsResponse{}, http.StatusInternalServerError, fmt.Errorf("read prompts.json: %w", err)
	}

	// Preserve unknown top-level and item-level fields so agy-plus schema stays lossless.
	var rawDoc map[string]any
	if err := json.Unmarshal(raw, &rawDoc); err != nil || rawDoc == nil {
		return AgyPlusPromptsResponse{}, http.StatusConflict, errors.New("prompts.json is corrupt; refusing to overwrite")
	}
	rawItems, ok := rawDoc["items"].([]any)
	if !ok {
		return AgyPlusPromptsResponse{}, http.StatusConflict, errors.New("prompts.json missing items array; refusing to overwrite")
	}

	found := false
	for i, entry := range rawItems {
		itemMap, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		itemID, _ := itemMap["id"].(string)
		if strings.TrimSpace(itemID) == targetID {
			itemMap["lastUsedAt"] = nowMs
			rawItems[i] = itemMap
			found = true
			break
		}
	}
	if !found {
		return loadAgyPlusPromptsSnapshot(), http.StatusNotFound, errors.New("prompt id not found")
	}
	rawDoc["items"] = rawItems

	encoded, err := json.MarshalIndent(rawDoc, "", "  ")
	if err != nil {
		return AgyPlusPromptsResponse{}, http.StatusInternalServerError, fmt.Errorf("marshal prompts.json: %w", err)
	}
	encoded = append(encoded, '\n')

	dir := filepath.Dir(p)
	var randBuf [4]byte
	_, _ = rand.Read(randBuf[:])
	tmpPath := filepath.Join(dir, fmt.Sprintf(".prompts.json.tmp.%d.%s", os.Getpid(), hex.EncodeToString(randBuf[:])))
	if err := os.WriteFile(tmpPath, encoded, 0o600); err != nil {
		return AgyPlusPromptsResponse{}, http.StatusInternalServerError, fmt.Errorf("write temp prompts.json: %w", err)
	}
	if err := os.Rename(tmpPath, p); err != nil {
		_ = os.Remove(tmpPath)
		return AgyPlusPromptsResponse{}, http.StatusInternalServerError, fmt.Errorf("replace prompts.json: %w", err)
	}

	invalidateAgyPlusPromptsCache()
	return loadAgyPlusPromptsSnapshot(), http.StatusOK, nil
}

// HandlePromptsUse serves POST /gateway/prompts/use to atomically update lastUsedAt in prompts.json
// so desktop agy-plus (which watches prompts.json) and all MGY clients stay in bidirectional sync.
func (p *Proxy) HandlePromptsUse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req agyPlusPromptUseRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	resp, status, err := recordAgyPlusPromptUse(req.ID, time.Now().UnixMilli())
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}
