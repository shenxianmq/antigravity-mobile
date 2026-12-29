package proxy

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

var globalAgyPlusPromptsCache agyPlusPromptsCache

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

// HandlePrompts serves GET /gateway/prompts (read-only mirror of agy-plus prompts.json).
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
