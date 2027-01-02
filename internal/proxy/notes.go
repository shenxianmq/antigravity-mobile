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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// agyPlusNotesPathOverride allows tests to redirect notes.json discovery to a temp file.
var agyPlusNotesPathOverride string

const agyPlusNotesMaxArchived = 60

// AgyPlusNoteItem mirrors one entry in ~/.gemini/antigravity/plugin_data/agy-plus/notes.json.
type AgyPlusNoteItem struct {
	ID             string `json:"id"`
	Content        string `json:"content"`
	Pinned         bool   `json:"pinned,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
	CreatedAt      int64  `json:"createdAt"`
	UpdatedAt      int64  `json:"updatedAt"`
	UsedAt         *int64 `json:"usedAt,omitempty"`
}

// AgyPlusNotesSettings mirrors notes.json settings.
type AgyPlusNotesSettings struct {
	AutoArchiveOnUse bool `json:"autoArchiveOnUse"`
}

// AgyPlusNotesResponse is returned by GET /gateway/notes, POST /gateway/notes, and POST /gateway/notes/action.
type AgyPlusNotesResponse struct {
	Version       int                  `json:"version"`
	Available     bool                 `json:"available"`
	Settings      AgyPlusNotesSettings `json:"settings"`
	ActiveCount   int                  `json:"activeCount"`
	ArchivedCount int                  `json:"archivedCount"`
	Items         []AgyPlusNoteItem    `json:"items"`
	UpdatedAt     int64                `json:"updatedAt,omitempty"`
	Error         string               `json:"error,omitempty"`
}

type agyPlusNotesStoreFile struct {
	Version  int                  `json:"version"`
	Settings *struct {
		AutoArchiveOnUse *bool `json:"autoArchiveOnUse"`
	} `json:"settings,omitempty"`
	Items []AgyPlusNoteItem `json:"items"`
}

type agyPlusNotesCache struct {
	mu      sync.Mutex
	path    string
	modNano int64
	size    int64
	resp    AgyPlusNotesResponse
	valid   bool
}

var (
	globalAgyPlusNotesCache   agyPlusNotesCache
	globalAgyPlusNotesWriteMu sync.Mutex
)

func resolveAgyPlusNotesPath() string {
	if agyPlusNotesPathOverride != "" {
		return agyPlusNotesPathOverride
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity", "plugin_data", "agy-plus", "notes.json")
}

func invalidateAgyPlusNotesCache() {
	globalAgyPlusNotesCache.mu.Lock()
	globalAgyPlusNotesCache.valid = false
	globalAgyPlusNotesCache.mu.Unlock()
}

func sortAgyPlusNotes(items []AgyPlusNoteItem) ([]AgyPlusNoteItem, int, int) {
	active := make([]AgyPlusNoteItem, 0, len(items))
	archived := make([]AgyPlusNoteItem, 0, len(items))
	for _, it := range items {
		if it.UsedAt != nil && *it.UsedAt > 0 {
			archived = append(archived, it)
		} else {
			it.UsedAt = nil
			active = append(active, it)
		}
	}
	sort.SliceStable(active, func(i, j int) bool {
		if active[i].Pinned != active[j].Pinned {
			return active[i].Pinned
		}
		return active[i].CreatedAt > active[j].CreatedAt
	})
	sort.SliceStable(archived, func(i, j int) bool {
		var ai, aj int64
		if archived[i].UsedAt != nil {
			ai = *archived[i].UsedAt
		}
		if archived[j].UsedAt != nil {
			aj = *archived[j].UsedAt
		}
		return ai > aj
	})
	if len(archived) > agyPlusNotesMaxArchived {
		archived = archived[:agyPlusNotesMaxArchived]
	}
	out := make([]AgyPlusNoteItem, 0, len(active)+len(archived))
	out = append(out, active...)
	out = append(out, archived...)
	return out, len(active), len(archived)
}

func normalizeAgyPlusNotesResponse(doc agyPlusNotesStoreFile, modMs int64) AgyPlusNotesResponse {
	autoArchive := true
	if doc.Settings != nil && doc.Settings.AutoArchiveOnUse != nil {
		autoArchive = *doc.Settings.AutoArchiveOnUse
	}
	seen := make(map[string]bool, len(doc.Items))
	normalized := make([]AgyPlusNoteItem, 0, len(doc.Items))
	now := time.Now().UnixMilli()
	for _, raw := range doc.Items {
		id := strings.TrimSpace(raw.ID)
		content := strings.TrimSpace(raw.Content)
		if id == "" || content == "" || seen[id] {
			continue
		}
		seen[id] = true
		createdAt := raw.CreatedAt
		if createdAt <= 0 {
			createdAt = now
		}
		updatedAt := raw.UpdatedAt
		if updatedAt <= 0 {
			updatedAt = createdAt
		}
		item := AgyPlusNoteItem{
			ID:             id,
			Content:        content,
			Pinned:         raw.Pinned,
			Workspace:      strings.TrimSpace(raw.Workspace),
			ConversationID: strings.TrimSpace(raw.ConversationID),
			CreatedAt:      createdAt,
			UpdatedAt:      updatedAt,
		}
		if raw.UsedAt != nil && *raw.UsedAt > 0 {
			v := *raw.UsedAt
			item.UsedAt = &v
		}
		normalized = append(normalized, item)
	}
	sorted, activeCount, archivedCount := sortAgyPlusNotes(normalized)
	version := doc.Version
	if version <= 0 {
		version = 1
	}
	return AgyPlusNotesResponse{
		Version:       version,
		Available:     true,
		Settings:      AgyPlusNotesSettings{AutoArchiveOnUse: autoArchive},
		ActiveCount:   activeCount,
		ArchivedCount: archivedCount,
		Items:         sorted,
		UpdatedAt:     modMs,
	}
}

func loadAgyPlusNotesSnapshot() AgyPlusNotesResponse {
	p := resolveAgyPlusNotesPath()
	empty := AgyPlusNotesResponse{
		Version:       1,
		Available:     false,
		Settings:      AgyPlusNotesSettings{AutoArchiveOnUse: true},
		ActiveCount:   0,
		ArchivedCount: 0,
		Items:         []AgyPlusNoteItem{},
	}
	if p == "" {
		return empty
	}
	info, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			// File not created yet is valid & ready for first write.
			empty.Available = true
			return empty
		}
		empty.Error = "stat notes.json failed"
		return empty
	}
	modNano := info.ModTime().UnixNano()
	size := info.Size()

	globalAgyPlusNotesCache.mu.Lock()
	if globalAgyPlusNotesCache.valid &&
		globalAgyPlusNotesCache.path == p &&
		globalAgyPlusNotesCache.modNano == modNano &&
		globalAgyPlusNotesCache.size == size {
		cached := globalAgyPlusNotesCache.resp
		globalAgyPlusNotesCache.mu.Unlock()
		return cached
	}
	globalAgyPlusNotesCache.mu.Unlock()

	raw, err := os.ReadFile(p)
	if err != nil {
		empty.Error = "read notes.json failed"
		return empty
	}
	var doc agyPlusNotesStoreFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		empty.Error = "notes.json invalid json"
		return empty
	}
	resp := normalizeAgyPlusNotesResponse(doc, info.ModTime().UnixMilli())

	globalAgyPlusNotesCache.mu.Lock()
	globalAgyPlusNotesCache.path = p
	globalAgyPlusNotesCache.modNano = modNano
	globalAgyPlusNotesCache.size = size
	globalAgyPlusNotesCache.resp = resp
	globalAgyPlusNotesCache.valid = true
	globalAgyPlusNotesCache.mu.Unlock()
	return resp
}

func mutateAgyPlusNotes(fn func(items []AgyPlusNoteItem, settings AgyPlusNotesSettings) ([]AgyPlusNoteItem, AgyPlusNotesSettings, int, error)) (AgyPlusNotesResponse, int, error) {
	globalAgyPlusNotesWriteMu.Lock()
	defer globalAgyPlusNotesWriteMu.Unlock()

	p := resolveAgyPlusNotesPath()
	if p == "" {
		return AgyPlusNotesResponse{}, http.StatusNotFound, errors.New("notes.json path unavailable")
	}

	rawDoc := map[string]any{
		"version": 1,
		"settings": map[string]any{
			"autoArchiveOnUse": true,
		},
		"items": []any{},
	}
	currentItems := []AgyPlusNoteItem{}
	currentSettings := AgyPlusNotesSettings{AutoArchiveOnUse: true}

	raw, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			return AgyPlusNotesResponse{}, http.StatusInternalServerError, fmt.Errorf("read notes.json: %w", err)
		}
	} else {
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
			return AgyPlusNotesResponse{}, http.StatusConflict, errors.New("notes.json is corrupt; refusing to overwrite")
		}
		if _, ok := parsed["items"].([]any); !ok {
			return AgyPlusNotesResponse{}, http.StatusConflict, errors.New("notes.json missing items array; refusing to overwrite")
		}
		var typed agyPlusNotesStoreFile
		if err := json.Unmarshal(raw, &typed); err != nil {
			return AgyPlusNotesResponse{}, http.StatusConflict, errors.New("notes.json invalid structure; refusing to overwrite")
		}
		norm := normalizeAgyPlusNotesResponse(typed, 0)
		rawDoc = parsed
		currentItems = norm.Items
		currentSettings = norm.Settings
	}

	nextItems, nextSettings, status, err := fn(currentItems, currentSettings)
	if err != nil {
		if status == 0 {
			status = http.StatusBadRequest
		}
		return loadAgyPlusNotesSnapshot(), status, err
	}

	sorted, _, _ := sortAgyPlusNotes(nextItems)
	rawDoc["version"] = 1
	settingsMap, _ := rawDoc["settings"].(map[string]any)
	if settingsMap == nil {
		settingsMap = map[string]any{}
	}
	settingsMap["autoArchiveOnUse"] = nextSettings.AutoArchiveOnUse
	rawDoc["settings"] = settingsMap
	rawDoc["items"] = sorted

	encoded, err := json.MarshalIndent(rawDoc, "", "  ")
	if err != nil {
		return AgyPlusNotesResponse{}, http.StatusInternalServerError, fmt.Errorf("marshal notes.json: %w", err)
	}
	encoded = append(encoded, '\n')

	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return AgyPlusNotesResponse{}, http.StatusInternalServerError, fmt.Errorf("mkdir notes dir: %w", err)
	}
	var randBuf [4]byte
	_, _ = rand.Read(randBuf[:])
	tmpPath := filepath.Join(dir, fmt.Sprintf(".notes.json.tmp.%d.%s", os.Getpid(), hex.EncodeToString(randBuf[:])))
	if err := os.WriteFile(tmpPath, encoded, 0o600); err != nil {
		return AgyPlusNotesResponse{}, http.StatusInternalServerError, fmt.Errorf("write temp notes.json: %w", err)
	}
	if err := os.Rename(tmpPath, p); err != nil {
		_ = os.Remove(tmpPath)
		return AgyPlusNotesResponse{}, http.StatusInternalServerError, fmt.Errorf("replace notes.json: %w", err)
	}

	invalidateAgyPlusNotesCache()
	return loadAgyPlusNotesSnapshot(), http.StatusOK, nil
}

func newAgyPlusNoteID(nowMs int64) string {
	var randBuf [2]byte
	_, _ = rand.Read(randBuf[:])
	return "n-" + strconv.FormatInt(nowMs, 36) + "-" + hex.EncodeToString(randBuf[:])
}

type agyPlusNoteCreateRequest struct {
	Content        string `json:"content"`
	Pinned         bool   `json:"pinned,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
}

type agyPlusNoteActionRequest struct {
	Action           string  `json:"action"`
	ID               string  `json:"id,omitempty"`
	Content          *string `json:"content,omitempty"`
	Pinned           *bool   `json:"pinned,omitempty"`
	Status           string  `json:"status,omitempty"`
	Archive          *bool   `json:"archive,omitempty"`
	AutoArchiveOnUse *bool   `json:"autoArchiveOnUse,omitempty"`
}

// HandleNotes serves GET /gateway/notes (read notes.json) and POST /gateway/notes (add note).
func (p *Proxy) HandleNotes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		resp := loadAgyPlusNotesSnapshot()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
		return
	case http.MethodPost:
		var req agyPlusNoteCreateRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		content := strings.TrimSpace(req.Content)
		if content == "" {
			http.Error(w, "note content is required", http.StatusBadRequest)
			return
		}
		nowMs := time.Now().UnixMilli()
		newItem := AgyPlusNoteItem{
			ID:             newAgyPlusNoteID(nowMs),
			Content:        content,
			Pinned:         req.Pinned,
			Workspace:      strings.TrimSpace(req.Workspace),
			ConversationID: strings.TrimSpace(req.ConversationID),
			CreatedAt:      nowMs,
			UpdatedAt:      nowMs,
		}
		resp, status, err := mutateAgyPlusNotes(func(items []AgyPlusNoteItem, settings AgyPlusNotesSettings) ([]AgyPlusNoteItem, AgyPlusNotesSettings, int, error) {
			return append([]AgyPlusNoteItem{newItem}, items...), settings, http.StatusOK, nil
		})
		if err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
		return
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
}

// HandleNotesAction serves POST /gateway/notes/action to atomically update/use/archive/restore/delete notes
// or persist notes settings in ~/.gemini/antigravity/plugin_data/agy-plus/notes.json.
func (p *Proxy) HandleNotesAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req agyPlusNoteActionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	action := strings.TrimSpace(req.Action)
	targetID := strings.TrimSpace(req.ID)
	nowMs := time.Now().UnixMilli()

	resp, status, err := mutateAgyPlusNotes(func(items []AgyPlusNoteItem, settings AgyPlusNotesSettings) ([]AgyPlusNoteItem, AgyPlusNotesSettings, int, error) {
		switch action {
		case "set_settings":
			if req.AutoArchiveOnUse != nil {
				settings.AutoArchiveOnUse = *req.AutoArchiveOnUse
			}
			return items, settings, http.StatusOK, nil

		case "clear_archived":
			next := make([]AgyPlusNoteItem, 0, len(items))
			for _, it := range items {
				if it.UsedAt == nil || *it.UsedAt <= 0 {
					next = append(next, it)
				}
			}
			return next, settings, http.StatusOK, nil

		case "use", "archive", "restore", "update", "delete":
			if targetID == "" {
				return nil, settings, http.StatusBadRequest, errors.New("note id is required")
			}
			idx := -1
			for i := range items {
				if items[i].ID == targetID {
					idx = i
					break
				}
			}
			if idx < 0 {
				return nil, settings, http.StatusNotFound, errors.New("note id not found")
			}
			if action == "delete" {
				next := append([]AgyPlusNoteItem{}, items[:idx]...)
				next = append(next, items[idx+1:]...)
				return next, settings, http.StatusOK, nil
			}
			next := append([]AgyPlusNoteItem{}, items...)
			item := next[idx]
			switch action {
			case "use":
				shouldArchive := settings.AutoArchiveOnUse
				if req.Archive != nil {
					shouldArchive = *req.Archive
				}
				if shouldArchive {
					v := nowMs
					item.UsedAt = &v
					item.UpdatedAt = nowMs
				}
			case "archive":
				v := nowMs
				item.UsedAt = &v
				item.UpdatedAt = nowMs
			case "restore":
				item.UsedAt = nil
				item.UpdatedAt = nowMs
			case "update":
				if req.Content != nil {
					trimmed := strings.TrimSpace(*req.Content)
					if trimmed == "" {
						return nil, settings, http.StatusBadRequest, errors.New("note content cannot be empty")
					}
					item.Content = trimmed
				}
				if req.Pinned != nil {
					item.Pinned = *req.Pinned
				}
				if req.Status == "archived" {
					v := nowMs
					item.UsedAt = &v
				} else if req.Status == "active" {
					item.UsedAt = nil
				}
				item.UpdatedAt = nowMs
			}
			next[idx] = item
			return next, settings, http.StatusOK, nil

		default:
			return nil, settings, http.StatusBadRequest, errors.New("unsupported notes action")
		}
	})
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}
