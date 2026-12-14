package proxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type subagentStateRecord struct {
	ConversationID string `json:"conversationId"`
	State          string `json:"state"`
	Descriptor     struct {
		TypeName string `json:"typeName"`
	} `json:"subagentDescriptor"`
}

const (
	maxSubagentStateCacheEntries = 2048
	subagentStateMissingTTL      = 15 * time.Second
)

type cachedSubagentFile struct {
	modNano int64
	size    int64
	rec     subagentStateRecord
	valid   bool
}

type cachedSubagentDirEntry struct {
	missing          bool
	dirModNano       int64
	checkedAt        time.Time
	lastUsedAt       time.Time
	files            map[string]cachedSubagentFile
	records          []subagentStateRecord
	hasTeamwork      bool
	hasAliveTeamwork bool
}

var (
	subagentStateCacheMu    sync.Mutex
	subagentStateCache      = make(map[string]cachedSubagentDirEntry)
	subagentStateCacheLimit = maxSubagentStateCacheEntries
)

func isTeamworkSubagentType(typeName string) bool {
	return typeName == "teamwork" || strings.HasPrefix(typeName, "teamwork_")
}

func evictOldestSubagentStateCacheLocked() {
	limit := subagentStateCacheLimit
	if limit <= 0 {
		limit = maxSubagentStateCacheEntries
	}
	if len(subagentStateCache) < limit {
		return
	}
	type keyAge struct {
		key string
		at  time.Time
	}
	items := make([]keyAge, 0, len(subagentStateCache))
	for k, v := range subagentStateCache {
		at := v.lastUsedAt
		if at.IsZero() {
			at = v.checkedAt
		}
		items = append(items, keyAge{key: k, at: at})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].at.Before(items[j].at)
	})
	evictCount := len(items) / 2
	if evictCount < 1 {
		evictCount = 1
	}
	for i := 0; i < evictCount; i++ {
		delete(subagentStateCache, items[i].key)
	}
}

func parseSubagentStateFile(filePath, fileName string, fi os.FileInfo) cachedSubagentFile {
	entry := cachedSubagentFile{
		modNano: fi.ModTime().UnixNano(),
		size:    fi.Size(),
	}
	data, rErr := os.ReadFile(filePath)
	if rErr != nil || len(data) == 0 {
		return entry
	}
	var rec subagentStateRecord
	if json.Unmarshal(data, &rec) != nil {
		return entry
	}
	rec.State = strings.TrimSpace(rec.State)
	rec.Descriptor.TypeName = strings.TrimSpace(rec.Descriptor.TypeName)
	rec.ConversationID = strings.TrimSpace(rec.ConversationID)
	if rec.ConversationID == "" {
		rec.ConversationID = strings.TrimSuffix(fileName, ".json")
	}
	if !cascadeIDRe.MatchString(rec.ConversationID) {
		return entry
	}
	entry.rec = rec
	entry.valid = true
	return entry
}

func summarizeSubagentFiles(files map[string]cachedSubagentFile) ([]subagentStateRecord, bool, bool) {
	if len(files) == 0 {
		return nil, false, false
	}
	records := make([]subagentStateRecord, 0, len(files))
	hasTeamwork := false
	hasAliveTeamwork := false
	for _, f := range files {
		if !f.valid {
			continue
		}
		records = append(records, f.rec)
		if isTeamworkSubagentType(f.rec.Descriptor.TypeName) {
			hasTeamwork = true
			if f.rec.State == "SUBAGENT_STATE_ALIVE" {
				hasAliveTeamwork = true
			}
		}
	}
	return records, hasTeamwork, hasAliveTeamwork
}

func isCanceledSummaryState(status, terminationReason string) bool {
	if status == "CASCADE_RUN_STATUS_CANCELING" {
		return true
	}
	return status == "CASCADE_RUN_STATUS_IDLE" && terminationReason == "EXECUTOR_TERMINATION_REASON_USER_CANCELED"
}

func readSubagentStateRecords(brainBase, ownerID string) []subagentStateRecord {
	return readSubagentStateRecordsFor(brainBase, ownerID, false)
}

func readSubagentStateRecordsFor(brainBase, ownerID string, trackAllAlive bool) []subagentStateRecord {
	if brainBase == "" || ownerID == "" || !cascadeIDRe.MatchString(ownerID) {
		return nil
	}
	cacheKey := brainBase + "\x00" + ownerID
	subDir := filepath.Join(brainBase, ownerID, ".system_generated", "subagents")
	now := time.Now()

	subagentStateCacheMu.Lock()
	cached, hasCached := subagentStateCache[cacheKey]
	if hasCached && cached.missing && now.Sub(cached.checkedAt) < subagentStateMissingTTL {
		cached.lastUsedAt = now
		subagentStateCache[cacheKey] = cached
		subagentStateCacheMu.Unlock()
		return nil
	}
	subagentStateCacheMu.Unlock()

	dirInfo, err := os.Stat(subDir)
	if err != nil {
		if os.IsNotExist(err) {
			subagentStateCacheMu.Lock()
			if _, exists := subagentStateCache[cacheKey]; !exists {
				evictOldestSubagentStateCacheLocked()
			}
			subagentStateCache[cacheKey] = cachedSubagentDirEntry{
				missing:    true,
				checkedAt:  now,
				lastUsedAt: now,
			}
			subagentStateCacheMu.Unlock()
		}
		return nil
	}
	if !dirInfo.IsDir() {
		return nil
	}
	dirModNano := dirInfo.ModTime().UnixNano()

	// Fast path: directory mtime unchanged (no files added or removed).
	if hasCached && !cached.missing && cached.dirModNano == dirModNano {
		// Non-teamwork depth-1 directories never mutate in-place into teamwork.
		if !cached.hasTeamwork && !trackAllAlive {
			subagentStateCacheMu.Lock()
			if cur, ok := subagentStateCache[cacheKey]; ok && !cur.missing && cur.dirModNano == dirModNano {
				cur.lastUsedAt = now
				subagentStateCache[cacheKey] = cur
			}
			subagentStateCacheMu.Unlock()
			return cached.records
		}

		// Teamwork directory (depth-1 or depth-2): check only previously ALIVE files
		// with single os.Stat to catch in-place overwrites (e.g. ALIVE -> KILLED).
		var changedFiles map[string]cachedSubagentFile
		var removedFiles []string
		for name, f := range cached.files {
			if !f.valid || f.rec.State != "SUBAGENT_STATE_ALIVE" {
				continue
			}
			if !trackAllAlive && !isTeamworkSubagentType(f.rec.Descriptor.TypeName) {
				continue
			}
			filePath := filepath.Join(subDir, name)
			fi, sErr := os.Stat(filePath)
			if sErr != nil {
				if os.IsNotExist(sErr) {
					removedFiles = append(removedFiles, name)
				}
				continue
			}
			if fi.IsDir() {
				removedFiles = append(removedFiles, name)
				continue
			}
			if fi.ModTime().UnixNano() != f.modNano || fi.Size() != f.size {
				if changedFiles == nil {
					changedFiles = make(map[string]cachedSubagentFile)
				}
				changedFiles[name] = parseSubagentStateFile(filePath, name, fi)
			}
		}

		if len(changedFiles) == 0 && len(removedFiles) == 0 {
			subagentStateCacheMu.Lock()
			if cur, ok := subagentStateCache[cacheKey]; ok && !cur.missing && cur.dirModNano == dirModNano {
				cur.lastUsedAt = now
				subagentStateCache[cacheKey] = cur
			}
			subagentStateCacheMu.Unlock()
			return cached.records
		}

		newFiles := make(map[string]cachedSubagentFile, len(cached.files))
		for k, v := range cached.files {
			newFiles[k] = v
		}
		for _, name := range removedFiles {
			delete(newFiles, name)
		}
		for name, f := range changedFiles {
			newFiles[name] = f
		}
		records, hasTeamwork, hasAliveTeamwork := summarizeSubagentFiles(newFiles)
		subagentStateCacheMu.Lock()
		if _, exists := subagentStateCache[cacheKey]; !exists {
			evictOldestSubagentStateCacheLocked()
		}
		subagentStateCache[cacheKey] = cachedSubagentDirEntry{
			dirModNano:       dirModNano,
			checkedAt:        now,
			lastUsedAt:       now,
			files:            newFiles,
			records:          records,
			hasTeamwork:      hasTeamwork,
			hasAliveTeamwork: hasAliveTeamwork,
		}
		subagentStateCacheMu.Unlock()
		return records
	}

	// Directory mtime changed or cold cache: ReadDir and incrementally reuse unchanged files.
	entries, rErr := os.ReadDir(subDir)
	if rErr != nil {
		return nil
	}

	prevFiles := cached.files
	if !hasCached || cached.missing {
		prevFiles = nil
	}
	newFiles := make(map[string]cachedSubagentFile, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		name := entry.Name()
		fi, iErr := entry.Info()
		if iErr != nil || fi.IsDir() {
			continue
		}
		modNano := fi.ModTime().UnixNano()
		size := fi.Size()
		if prevFiles != nil {
			if prev, ok := prevFiles[name]; ok && prev.modNano == modNano && prev.size == size {
				newFiles[name] = prev
				continue
			}
		}
		newFiles[name] = parseSubagentStateFile(filepath.Join(subDir, name), name, fi)
	}

	records, hasTeamwork, hasAliveTeamwork := summarizeSubagentFiles(newFiles)
	subagentStateCacheMu.Lock()
	if _, exists := subagentStateCache[cacheKey]; !exists {
		evictOldestSubagentStateCacheLocked()
	}
	subagentStateCache[cacheKey] = cachedSubagentDirEntry{
		dirModNano:       dirModNano,
		checkedAt:        now,
		lastUsedAt:       now,
		files:            newFiles,
		records:          records,
		hasTeamwork:      hasTeamwork,
		hasAliveTeamwork: hasAliveTeamwork,
	}
	subagentStateCacheMu.Unlock()
	return records
}

func activeTeamworkChildrenInBrain(
	brainBase, rootID string,
	rawStatuses map[string]string,
	rawTerminationReasons map[string]string,
) []string {
	if brainBase == "" || rootID == "" || !cascadeIDRe.MatchString(rootID) {
		return nil
	}
	if isCanceledSummaryState(rawStatuses[rootID], rawTerminationReasons[rootID]) {
		return nil
	}

	topLevel := readSubagentStateRecordsFor(brainBase, rootID, false)
	if len(topLevel) == 0 {
		return nil
	}

	aliveSet := make(map[string]struct{})
	for _, coord := range topLevel {
		if coord.Descriptor.TypeName != "teamwork" || coord.State != "SUBAGENT_STATE_ALIVE" {
			continue
		}
		coordID := coord.ConversationID
		if isCanceledSummaryState(rawStatuses[coordID], rawTerminationReasons[coordID]) {
			continue
		}
		for _, child := range readSubagentStateRecordsFor(brainBase, coordID, true) {
			// Exclude teamwork_interviewer because interview prompt-draft confirmation
			// intentionally pauses for user approval in the root conversation.
			if child.State != "SUBAGENT_STATE_ALIVE" || child.Descriptor.TypeName == "teamwork_interviewer" {
				continue
			}
			if isCanceledSummaryState(rawStatuses[child.ConversationID], rawTerminationReasons[child.ConversationID]) {
				continue
			}
			aliveSet[child.ConversationID] = struct{}{}
		}
	}
	if len(aliveSet) == 0 {
		return nil
	}
	out := make([]string, 0, len(aliveSet))
	for id := range aliveSet {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func activeTeamworkChildrenInDirs(
	candidates []string,
	rootID string,
	rawStatuses map[string]string,
	rawTerminationReasons map[string]string,
) []string {
	if rootID == "" || !cascadeIDRe.MatchString(rootID) {
		return nil
	}
	if isCanceledSummaryState(rawStatuses[rootID], rawTerminationReasons[rootID]) {
		return nil
	}
	for _, agDir := range candidates {
		if alive := activeTeamworkChildrenInBrain(filepath.Join(agDir, "brain"), rootID, rawStatuses, rawTerminationReasons); len(alive) > 0 {
			return alive
		}
	}
	return nil
}

func hasActiveTeamworkExecutionInDirs(
	candidates []string,
	rootID string,
	rawStatuses map[string]string,
	rawTerminationReasons map[string]string,
) bool {
	return len(activeTeamworkChildrenInDirs(candidates, rootID, rawStatuses, rawTerminationReasons)) > 0
}

// ActiveTeamworkChildren returns sorted conversation IDs of alive non-interviewer
// Teamwork execution children (e.g. teamwork_orchestrator / teamwork_victory_auditor)
// belonging to rootID. It reads only subagent state metadata and never conversation content.
func ActiveTeamworkChildren(
	rootID string,
	rawStatuses map[string]string,
	rawTerminationReasons map[string]string,
) []string {
	return activeTeamworkChildrenInDirs(antigravityHomeCandidates(), rootID, rawStatuses, rawTerminationReasons)
}

// HasActiveTeamworkExecution reports whether rootID owns a Teamwork run whose execution
// or verification subagent is still alive on disk (even when all trajectories momentarily report IDLE).
func HasActiveTeamworkExecution(
	rootID string,
	rawStatuses map[string]string,
	rawTerminationReasons map[string]string,
) bool {
	return len(ActiveTeamworkChildren(rootID, rawStatuses, rawTerminationReasons)) > 0
}
