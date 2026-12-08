package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"antigravity-mobile/internal/config"
)

// HiddenWorkspaceEntry records a workspace intentionally hidden from the user's lists.
// Removing/hiding a workspace NEVER deletes or modifies any user source files on host disk.
type HiddenWorkspaceEntry struct {
	Key       string `json:"key"`
	ProjectID string `json:"projectId,omitempty"`
	URI       string `json:"uri,omitempty"`
	Path      string `json:"path,omitempty"`
	Name      string `json:"name,omitempty"`
	HiddenAt  string `json:"hiddenAt"`
}

// HiddenWorkspacesStore persists hidden workspaces across all clients via Go Gateway roaming storage.
type HiddenWorkspacesStore struct {
	Version   int                             `json:"version"`
	UpdatedAt string                          `json:"updated_at,omitempty"`
	Hidden    map[string]HiddenWorkspaceEntry `json:"hidden"`
}

var (
	hiddenWorkspacesMu    sync.RWMutex
	cachedHiddenPath      string
	cachedHiddenMTime     time.Time
	cachedHiddenSize      int64
	cachedHiddenEntries   map[string]HiddenWorkspaceEntry
)

func getHiddenWorkspacesFilePath() string {
	return filepath.Join(config.GetDataDir(), "hidden_workspaces.json")
}

func cloneHiddenWorkspacesMap(src map[string]HiddenWorkspaceEntry) map[string]HiddenWorkspaceEntry {
	out := make(map[string]HiddenWorkspaceEntry, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func canonicalHiddenWorkspaceKey(rawKey, projectID, rawURI, rawPath, name string) string {
	rk := strings.TrimSpace(rawKey)
	if rk != "" {
		if rk == "chat" {
			return "chat"
		}
		if strings.HasPrefix(rk, "project:") {
			pid := strings.TrimSpace(strings.TrimPrefix(rk, "project:"))
			if pid != "" && pid != "outside-of-project" {
				return "project:" + pid
			}
		} else if strings.HasPrefix(rk, "folder:") {
			inner := strings.TrimSpace(strings.TrimPrefix(rk, "folder:"))
			if nk := normalizeWorkspaceKey(inner); nk != "" {
				return "folder:" + nk
			}
		} else if strings.HasPrefix(rk, "path:") {
			inner := strings.TrimSpace(strings.TrimPrefix(rk, "path:"))
			if nk := normalizeWorkspaceKey(inner); nk != "" {
				return "path:" + nk
			}
		} else if strings.HasPrefix(rk, "name:") {
			inner := strings.TrimSpace(strings.TrimPrefix(rk, "name:"))
			if inner != "" {
				return "name:" + strings.ToLower(inner)
			}
		} else if nk := normalizeWorkspaceKey(rk); nk != "" {
			return "path:" + nk
		}
	}
	if pid := strings.TrimSpace(projectID); pid != "" && pid != "outside-of-project" {
		return "project:" + pid
	}
	if u := normalizeWorkspaceKey(rawURI); u != "" {
		return "folder:" + u
	}
	if p := normalizeWorkspaceKey(rawPath); p != "" {
		return "path:" + p
	}
	if n := strings.TrimSpace(name); n != "" {
		return "name:" + strings.ToLower(n)
	}
	return ""
}

func loadHiddenWorkspaces() map[string]HiddenWorkspaceEntry {
	filePath := getHiddenWorkspacesFilePath()
	fi, err := os.Stat(filePath)
	if err != nil {
		return make(map[string]HiddenWorkspaceEntry)
	}

	hiddenWorkspacesMu.RLock()
	if cachedHiddenEntries != nil &&
		cachedHiddenPath == filePath &&
		cachedHiddenMTime.Equal(fi.ModTime()) &&
		cachedHiddenSize == fi.Size() {
		cp := cloneHiddenWorkspacesMap(cachedHiddenEntries)
		hiddenWorkspacesMu.RUnlock()
		return cp
	}
	hiddenWorkspacesMu.RUnlock()

	hiddenWorkspacesMu.Lock()
	defer hiddenWorkspacesMu.Unlock()

	data, err := os.ReadFile(filePath)
	if err != nil {
		return make(map[string]HiddenWorkspaceEntry)
	}

	var store HiddenWorkspacesStore
	if err := json.Unmarshal(data, &store); err != nil {
		slog.Warn(fmt.Sprintf("[Projects] Warning: failed to parse hidden workspaces from %s", filePath), "err", err)
		return make(map[string]HiddenWorkspaceEntry)
	}
	if store.Hidden == nil {
		store.Hidden = make(map[string]HiddenWorkspaceEntry)
	}
	cachedHiddenPath = filePath
	cachedHiddenMTime = fi.ModTime()
	cachedHiddenSize = fi.Size()
	cachedHiddenEntries = cloneHiddenWorkspacesMap(store.Hidden)
	return cloneHiddenWorkspacesMap(store.Hidden)
}

func sortedHiddenWorkspacesList(entries map[string]HiddenWorkspaceEntry) []HiddenWorkspaceEntry {
	out := make([]HiddenWorkspaceEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].HiddenAt != out[j].HiddenAt {
			return out[i].HiddenAt > out[j].HiddenAt
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func hiddenEntryMatches(entry HiddenWorkspaceEntry, projectID, rawURI, rawPath, name string) bool {
	pid := strings.TrimSpace(projectID)
	if pid == "outside-of-project" {
		pid = ""
	}
	normURI := normalizeWorkspaceKey(rawURI)
	normPath := normalizeWorkspaceKey(rawPath)
	lowerName := strings.ToLower(strings.TrimSpace(name))

	if pid != "" && (entry.Key == "project:"+pid || (entry.ProjectID != "" && entry.ProjectID == pid)) {
		return true
	}
	entryNormURI := normalizeWorkspaceKey(entry.URI)
	entryNormPath := normalizeWorkspaceKey(entry.Path)
	if normURI != "" && (entry.Key == "folder:"+normURI || entry.Key == "path:"+normURI || (entryNormURI != "" && entryNormURI == normURI) || (entryNormPath != "" && entryNormPath == normURI)) {
		return true
	}
	if normPath != "" && (entry.Key == "path:"+normPath || entry.Key == "folder:"+normPath || (entryNormPath != "" && entryNormPath == normPath) || (entryNormURI != "" && entryNormURI == normPath)) {
		return true
	}
	if lowerName != "" && entry.Key == "name:"+lowerName {
		return true
	}
	return false
}

func isWorkspaceHidden(hidden map[string]HiddenWorkspaceEntry, projectID, rawURI, rawPath, name string) bool {
	if len(hidden) == 0 {
		return false
	}
	for _, entry := range hidden {
		if hiddenEntryMatches(entry, projectID, rawURI, rawPath, name) {
			return true
		}
	}
	return false
}

func persistHiddenWorkspacesLocked(filePath string, store HiddenWorkspacesStore) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create data directory: %w", err)
	}
	store.Version = 1
	store.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	buf, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode hidden workspaces: %w", err)
	}
	tmpFile := filePath + ".tmp"
	if err := os.WriteFile(tmpFile, buf, 0644); err != nil {
		return fmt.Errorf("failed to write temp hidden workspaces file: %w", err)
	}
	if err := os.Rename(tmpFile, filePath); err != nil {
		return fmt.Errorf("failed to replace hidden workspaces file: %w", err)
	}
	if fi, statErr := os.Stat(filePath); statErr == nil {
		cachedHiddenPath = filePath
		cachedHiddenMTime = fi.ModTime()
		cachedHiddenSize = fi.Size()
		cachedHiddenEntries = cloneHiddenWorkspacesMap(store.Hidden)
	} else {
		cachedHiddenEntries = nil
	}
	return nil
}

func saveHiddenWorkspace(entry HiddenWorkspaceEntry) ([]HiddenWorkspaceEntry, error) {
	key := canonicalHiddenWorkspaceKey(entry.Key, entry.ProjectID, entry.URI, entry.Path, entry.Name)
	if key == "" || key == "chat" {
		return nil, fmt.Errorf("invalid workspace key")
	}
	entry.Key = key
	entry.ProjectID = strings.TrimSpace(entry.ProjectID)
	if entry.ProjectID == "outside-of-project" {
		entry.ProjectID = ""
	}
	entry.URI = strings.TrimSpace(entry.URI)
	entry.Path = strings.TrimSpace(entry.Path)
	entry.Name = strings.TrimSpace(entry.Name)
	if entry.Path == "" && strings.HasPrefix(entry.URI, "file://") {
		entry.Path = uriToPath(entry.URI)
	}
	if entry.Name == "" {
		if entry.Path != "" {
			entry.Name = filepath.Base(entry.Path)
		} else if entry.URI != "" {
			entry.Name = workspaceNameFromURI(entry.URI)
		} else if entry.ProjectID != "" {
			entry.Name = entry.ProjectID
		}
	}
	entry.HiddenAt = time.Now().UTC().Format(time.RFC3339)

	hiddenWorkspacesMu.Lock()
	defer hiddenWorkspacesMu.Unlock()

	filePath := getHiddenWorkspacesFilePath()
	store := HiddenWorkspacesStore{Version: 1, Hidden: make(map[string]HiddenWorkspaceEntry)}
	if data, err := os.ReadFile(filePath); err == nil {
		_ = json.Unmarshal(data, &store)
		if store.Hidden == nil {
			store.Hidden = make(map[string]HiddenWorkspaceEntry)
		}
	}
	if _, exists := store.Hidden[key]; !exists && len(store.Hidden) >= 512 {
		return nil, fmt.Errorf("too many hidden workspaces (max 512)")
	}
	store.Hidden[key] = entry
	if err := persistHiddenWorkspacesLocked(filePath, store); err != nil {
		return nil, err
	}
	return sortedHiddenWorkspacesList(store.Hidden), nil
}

func removeHiddenWorkspace(rawKey, projectID, rawURI, rawPath, name string) ([]HiddenWorkspaceEntry, error) {
	canonKey := canonicalHiddenWorkspaceKey(rawKey, projectID, rawURI, rawPath, name)

	hiddenWorkspacesMu.Lock()
	defer hiddenWorkspacesMu.Unlock()

	filePath := getHiddenWorkspacesFilePath()
	store := HiddenWorkspacesStore{Version: 1, Hidden: make(map[string]HiddenWorkspaceEntry)}
	if data, err := os.ReadFile(filePath); err == nil {
		_ = json.Unmarshal(data, &store)
		if store.Hidden == nil {
			store.Hidden = make(map[string]HiddenWorkspaceEntry)
		}
	}
	for k, e := range store.Hidden {
		if (canonKey != "" && k == canonKey) || hiddenEntryMatches(e, projectID, rawURI, rawPath, name) {
			delete(store.Hidden, k)
		}
	}
	if err := persistHiddenWorkspacesLocked(filePath, store); err != nil {
		return nil, err
	}
	return sortedHiddenWorkspacesList(store.Hidden), nil
}

// removeWorkspaceFromOrderPrefs strips hidden workspace identifiers from pinned/custom/expand/collapse
// folder lists so hidden workspaces do not leave dangling pins or order entries.
func (p *Proxy) removeWorkspaceFromOrderPrefs(keys ...string) {
	if p == nil || len(keys) == 0 {
		return
	}
	dropSet := make(map[string]struct{}, len(keys)*2)
	for _, k := range keys {
		c := canonicalizeFolderID(k)
		if c != "" && c != "chat" {
			dropSet[c] = struct{}{}
		}
	}
	if len(dropSet) == 0 {
		return
	}
	filterSlice := func(in []string) ([]string, bool) {
		if len(in) == 0 {
			return in, false
		}
		out := make([]string, 0, len(in))
		changed := false
		for _, item := range in {
			if _, drop := dropSet[canonicalizeFolderID(item)]; drop {
				changed = true
				continue
			}
			out = append(out, item)
		}
		return out, changed
	}

	s := &p.conversationOrder
	s.mu.Lock()
	s.ensureLoadedLocked()
	changed := false
	var c1, c2, c3, c4 bool
	s.prefs.PinnedFolderIDs, c1 = filterSlice(s.prefs.PinnedFolderIDs)
	s.prefs.ExpandedFolderIDs, c2 = filterSlice(s.prefs.ExpandedFolderIDs)
	s.prefs.CollapsedFolderIDs, c3 = filterSlice(s.prefs.CollapsedFolderIDs)
	s.prefs.CustomFolderOrder, c4 = filterSlice(s.prefs.CustomFolderOrder)
	changed = c1 || c2 || c3 || c4
	if changed {
		s.prefs.Rev++
		s.prefs.UpdatedAtMs = time.Now().UnixMilli()
		_ = s.saveLocked()
	}
	ts := s.prefs.UpdatedAtMs
	s.mu.Unlock()

	if changed {
		p.events.NotifyConversationOrderChanged()
		emitConversationOrderHubChange(ts)
	}
}

func (p *Proxy) findMatchingWorkspaceCascadeIDs(projectID, rawURI, rawPath string, explicit []string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, id := range explicit {
		id = strings.TrimSpace(id)
		if cascadeIDRe.MatchString(id) {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	if len(out) > 0 {
		return out
	}

	p.mu.RLock()
	port := p.activePort
	token := p.activeToken
	p.mu.RUnlock()
	if port <= 0 {
		return out
	}

	trajectories, err := p.fetchTrajectoriesSummary(port, token)
	if err != nil || len(trajectories) == 0 {
		return out
	}
	pid := strings.TrimSpace(projectID)
	if pid == "outside-of-project" {
		pid = ""
	}
	normURI := normalizeWorkspaceKey(rawURI)
	normPath := normalizeWorkspaceKey(rawPath)

	for cid, item := range trajectories {
		if !cascadeIDRe.MatchString(cid) {
			continue
		}
		if item.TrajectoryMetadata != nil {
			if strings.TrimSpace(item.TrajectoryMetadata.ParentConversationID) != "" || item.TrajectoryMetadata.NestingDepth > 0 {
				continue
			}
		}
		matched := false
		if pid != "" && item.TrajectoryMetadata != nil && strings.TrimSpace(item.TrajectoryMetadata.ProjectID) == pid {
			matched = true
		}
		if !matched && (normURI != "" || normPath != "") {
			var uris []string
			if item.TrajectoryMetadata != nil {
				uris = append(uris, item.TrajectoryMetadata.WorkspaceUris...)
			}
			for _, w := range item.Workspaces {
				if w.WorkspaceFolderAbsoluteUri != "" {
					uris = append(uris, w.WorkspaceFolderAbsoluteUri)
				}
			}
			for _, u := range uris {
				nu := normalizeWorkspaceKey(u)
				if nu == "" {
					continue
				}
				if (normURI != "" && nu == normURI) || (normPath != "" && nu == normPath) {
					matched = true
					break
				}
			}
		}
		if matched {
			if _, ok := seen[cid]; !ok {
				seen[cid] = struct{}{}
				out = append(out, cid)
			}
		}
	}
	return out
}

// ProjectVisibilityRequest represents payload for POST /gateway/projects/visibility.
type ProjectVisibilityRequest struct {
	Action                     string   `json:"action"` // "hide" | "unhide" | "delete_sessions"
	Key                        string   `json:"key,omitempty"`
	ProjectID                  string   `json:"projectId,omitempty"`
	URI                        string   `json:"uri,omitempty"`
	Path                       string   `json:"path,omitempty"`
	Name                       string   `json:"name,omitempty"`
	ArchiveConversations       bool     `json:"archiveConversations,omitempty"`
	DeleteConversations        bool     `json:"deleteConversations,omitempty"`
	ConfirmDeleteConversations bool     `json:"confirmDeleteConversations,omitempty"`
	CascadeIDs                 []string `json:"cascadeIds,omitempty"`
}

// HandleProjectVisibility handles GET & POST /gateway/projects/visibility.
// Safety Red Line: NEVER deletes or mutates host source-code directories on disk.
func (p *Proxy) HandleProjectVisibility(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		hidden := sortedHiddenWorkspacesList(loadHiddenWorkspaces())
		resp := map[string]interface{}{
			"version": 1,
			"rev":     p.events.currentProjectsRev(),
			"hidden":  hidden,
		}
		data, _ := json.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return

	case http.MethodPost:
		var req ProjectVisibilityRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
			writeJSONError(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		action := strings.ToLower(strings.TrimSpace(req.Action))
		if action == "" {
			action = "hide"
		}
		canonKey := canonicalHiddenWorkspaceKey(req.Key, req.ProjectID, req.URI, req.Path, req.Name)
		if canonKey == "" || canonKey == "chat" {
			writeJSONError(w, "Cannot hide or remove the virtual independent chat workspace", http.StatusBadRequest)
			return
		}

		// Require explicit second-step confirmation flag before deleting any conversation histories.
		if (action == "delete_sessions" || req.DeleteConversations) && !req.ConfirmDeleteConversations {
			writeJSONError(w, "confirmDeleteConversations=true is required to delete conversation histories", http.StatusBadRequest)
			return
		}

		var (
			hiddenList []HiddenWorkspaceEntry
			err        error
			affected   int
		)

		switch action {
		case "hide":
			hiddenList, err = saveHiddenWorkspace(HiddenWorkspaceEntry{
				Key:       canonKey,
				ProjectID: req.ProjectID,
				URI:       req.URI,
				Path:      req.Path,
				Name:      req.Name,
			})
			if err != nil {
				writeJSONError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			// Clean dangling folder pins/order entries.
			folderCandidates := []string{req.Key, canonKey}
			if req.ProjectID != "" {
				folderCandidates = append(folderCandidates, "project:"+req.ProjectID)
			}
			if req.URI != "" {
				folderCandidates = append(folderCandidates, "folder:"+req.URI)
			}
			p.removeWorkspaceFromOrderPrefs(folderCandidates...)

			if req.DeleteConversations && req.ConfirmDeleteConversations {
				affected = p.deleteWorkspaceConversationsSafely(r.Context(), req.ProjectID, req.URI, req.Path, req.CascadeIDs)
			} else if req.ArchiveConversations {
				affected = p.archiveWorkspaceConversationsSafely(r.Context(), req.ProjectID, req.URI, req.Path, req.CascadeIDs)
			}

		case "unhide":
			hiddenList, err = removeHiddenWorkspace(req.Key, req.ProjectID, req.URI, req.Path, req.Name)
			if err != nil {
				writeJSONError(w, err.Error(), http.StatusInternalServerError)
				return
			}

		case "delete_sessions":
			affected = p.deleteWorkspaceConversationsSafely(r.Context(), req.ProjectID, req.URI, req.Path, req.CascadeIDs)
			hiddenList = sortedHiddenWorkspacesList(loadHiddenWorkspaces())

		default:
			writeJSONError(w, "Unsupported action (expected hide, unhide, or delete_sessions)", http.StatusBadRequest)
			return
		}

		p.invalidateProjectsCache()
		p.invalidateEnrichedListCache()
		p.notifyEnrichedListChanged()
		p.events.NotifyProjectsChanged()

		resp := map[string]interface{}{
			"status":                "ok",
			"action":                action,
			"key":                   canonKey,
			"affectedConversations": affected,
			"hidden":                hiddenList,
		}
		data, _ := json.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (p *Proxy) archiveWorkspaceConversationsSafely(ctx context.Context, projectID, rawURI, rawPath string, explicit []string) int {
	ids := p.findMatchingWorkspaceCascadeIDs(projectID, rawURI, rawPath, explicit)
	if len(ids) == 0 {
		return 0
	}
	count := 0
	for _, cid := range ids {
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, status, err := p.callUpstreamRPC(callCtx, "UpdateConversationAnnotations", map[string]interface{}{
			"cascadeId":        cid,
			"annotations":      map[string]interface{}{"archived": true},
			"mergeAnnotations": true,
		})
		cancel()
		if err == nil && status >= 200 && status < 300 {
			count++
		}
	}
	return count
}

// deleteWorkspaceConversationsSafely deletes ONLY conversation trajectories (via upstream RPC
// and Antigravity brain/conversation metadata) — NEVER touches the user's host workspace folder.
func (p *Proxy) deleteWorkspaceConversationsSafely(ctx context.Context, projectID, rawURI, rawPath string, explicit []string) int {
	ids := p.findMatchingWorkspaceCascadeIDs(projectID, rawURI, rawPath, explicit)
	if len(ids) == 0 {
		return 0
	}
	count := 0
	for _, cid := range ids {
		if !cascadeIDRe.MatchString(cid) {
			continue
		}
		RecordDeletedCascade(cid)
		callCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		_, status, err := p.callUpstreamRPC(callCtx, "DeleteCascadeTrajectory", map[string]interface{}{
			"cascadeId": cid,
		})
		cancel()
		if err == nil && status >= 200 && status < 300 {
			p.liveTextTranslator.PurgeCascade(cid)
			ClearTrajectoryCache(cid)
			ClearCascadeMuted(cid)
			p.summariesHub.DeleteEntry(cid)
			p.notifySideQuestionDeleted(cid)
			count++
		} else {
			RemoveDeletedCascadeTombstone(cid)
		}
	}
	return count
}
