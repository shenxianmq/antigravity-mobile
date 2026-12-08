package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"antigravity-mobile/internal/config"
)

const (
	conversationOverridesFileName = "conversation_workspace_overrides.json"
	maxConversationOverrides      = 8192
)

// ConversationWorkspaceOverride records a roaming workspace reassignment for a conversation.
type ConversationWorkspaceOverride struct {
	ProjectID string `json:"projectId"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// ConversationWorkspaceOverridesStore is persisted in ~/.multigravity/conversation_workspace_overrides.json.
type ConversationWorkspaceOverridesStore struct {
	Version   int                                      `json:"version"`
	UpdatedAt string                                   `json:"updated_at,omitempty"`
	Overrides map[string]ConversationWorkspaceOverride `json:"overrides"`
}

type cascadeMoveEvent struct {
	CascadeIDs []string
	ProjectID  string
	Reset      bool
}

var (
	conversationOverridesMu    sync.RWMutex
	cachedOverridesPath        string
	cachedOverridesMTime       time.Time
	cachedOverridesSize        int64
	cachedOverridesMap         map[string]ConversationWorkspaceOverride
	conversationOverridesDirty bool
)

func getConversationOverridesFilePath() string {
	return filepath.Join(config.GetDataDir(), conversationOverridesFileName)
}

func cloneConversationOverridesMap(src map[string]ConversationWorkspaceOverride) map[string]ConversationWorkspaceOverride {
	out := make(map[string]ConversationWorkspaceOverride, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func invalidateConversationOverridesCache() {
	conversationOverridesMu.Lock()
	cachedOverridesMap = nil
	cachedOverridesPath = ""
	conversationOverridesDirty = true
	conversationOverridesMu.Unlock()
}

func loadConversationWorkspaceOverrides() map[string]ConversationWorkspaceOverride {
	filePath := getConversationOverridesFilePath()
	fi, err := os.Stat(filePath)
	if err != nil {
		return make(map[string]ConversationWorkspaceOverride)
	}

	conversationOverridesMu.RLock()
	if !conversationOverridesDirty &&
		cachedOverridesMap != nil &&
		cachedOverridesPath == filePath &&
		cachedOverridesMTime.Equal(fi.ModTime()) &&
		cachedOverridesSize == fi.Size() {
		cp := cloneConversationOverridesMap(cachedOverridesMap)
		conversationOverridesMu.RUnlock()
		return cp
	}
	conversationOverridesMu.RUnlock()

	conversationOverridesMu.Lock()
	defer conversationOverridesMu.Unlock()

	data, err := os.ReadFile(filePath)
	if err != nil {
		return make(map[string]ConversationWorkspaceOverride)
	}

	var store ConversationWorkspaceOverridesStore
	if err := json.Unmarshal(data, &store); err != nil {
		slog.Warn(fmt.Sprintf("[CascadeMove] Warning: failed to parse workspace overrides from %s", filePath), "err", err)
		return make(map[string]ConversationWorkspaceOverride)
	}
	if store.Overrides == nil {
		store.Overrides = make(map[string]ConversationWorkspaceOverride)
	}
	cleaned := make(map[string]ConversationWorkspaceOverride, len(store.Overrides))
	for cid, ov := range store.Overrides {
		cid = strings.TrimSpace(cid)
		pid := strings.TrimSpace(ov.ProjectID)
		if cid == "" || pid == "" {
			continue
		}
		cleaned[cid] = ConversationWorkspaceOverride{
			ProjectID: pid,
			UpdatedAt: strings.TrimSpace(ov.UpdatedAt),
		}
	}

	cachedOverridesPath = filePath
	cachedOverridesMTime = fi.ModTime()
	cachedOverridesSize = fi.Size()
	cachedOverridesMap = cloneConversationOverridesMap(cleaned)
	conversationOverridesDirty = false
	return cloneConversationOverridesMap(cleaned)
}

func setConversationWorkspaceOverrides(cascadeIDs []string, projectID string, reset bool) (int, error) {
	cleanIDs := make([]string, 0, len(cascadeIDs))
	seen := make(map[string]bool, len(cascadeIDs))
	for _, raw := range cascadeIDs {
		cid := strings.TrimSpace(raw)
		if cid == "" || seen[cid] {
			continue
		}
		if !cascadeIDRe.MatchString(cid) {
			return 0, fmt.Errorf("invalid cascadeId: %s", cid)
		}
		seen[cid] = true
		cleanIDs = append(cleanIDs, cid)
	}
	if len(cleanIDs) == 0 {
		return 0, fmt.Errorf("missing cascadeId")
	}

	targetPID := strings.TrimSpace(projectID)
	if !reset && targetPID == "" {
		return 0, fmt.Errorf("missing target projectId")
	}
	if !reset && (len(targetPID) > 128 || strings.ContainsAny(targetPID, "\r\n\t /\\")) {
		return 0, fmt.Errorf("invalid projectId")
	}

	conversationOverridesMu.Lock()
	defer conversationOverridesMu.Unlock()

	filePath := getConversationOverridesFilePath()
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, fmt.Errorf("failed to create data directory: %w", err)
	}

	store := ConversationWorkspaceOverridesStore{
		Version:   1,
		Overrides: make(map[string]ConversationWorkspaceOverride),
	}
	if data, err := os.ReadFile(filePath); err == nil {
		_ = json.Unmarshal(data, &store)
		if store.Overrides == nil {
			store.Overrides = make(map[string]ConversationWorkspaceOverride)
		}
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	if reset {
		for _, cid := range cleanIDs {
			delete(store.Overrides, cid)
		}
	} else {
		newCount := 0
		for _, cid := range cleanIDs {
			if _, exists := store.Overrides[cid]; !exists {
				newCount++
			}
		}
		if len(store.Overrides)+newCount > maxConversationOverrides {
			return 0, fmt.Errorf("too many workspace overrides (max %d)", maxConversationOverrides)
		}
		for _, cid := range cleanIDs {
			store.Overrides[cid] = ConversationWorkspaceOverride{
				ProjectID: targetPID,
				UpdatedAt: nowStr,
			}
		}
	}
	store.UpdatedAt = nowStr

	buf, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return 0, fmt.Errorf("failed to encode workspace overrides: %w", err)
	}
	if err := writeFileAtomic(filePath, buf, 0o644); err != nil {
		return 0, fmt.Errorf("failed to persist workspace overrides: %w", err)
	}

	if fi, statErr := os.Stat(filePath); statErr == nil {
		cachedOverridesPath = filePath
		cachedOverridesMTime = fi.ModTime()
		cachedOverridesSize = fi.Size()
		cachedOverridesMap = cloneConversationOverridesMap(store.Overrides)
		conversationOverridesDirty = false
	} else {
		cachedOverridesMap = nil
		conversationOverridesDirty = true
	}

	return len(cleanIDs), nil
}

func (p *Proxy) subscribeCascadeMove() chan cascadeMoveEvent {
	ch := make(chan cascadeMoveEvent, 16)
	p.cascadeMoveSubsMu.Lock()
	if p.cascadeMoveSubs == nil {
		p.cascadeMoveSubs = make(map[chan cascadeMoveEvent]struct{})
	}
	p.cascadeMoveSubs[ch] = struct{}{}
	p.cascadeMoveSubsMu.Unlock()
	return ch
}

func (p *Proxy) unsubscribeCascadeMove(ch chan cascadeMoveEvent) {
	p.cascadeMoveSubsMu.Lock()
	delete(p.cascadeMoveSubs, ch)
	p.cascadeMoveSubsMu.Unlock()
}

func (p *Proxy) broadcastCascadeMove(ev cascadeMoveEvent) {
	p.cascadeMoveSubsMu.Lock()
	for ch := range p.cascadeMoveSubs {
		select {
		case ch <- ev:
		default:
		}
	}
	p.cascadeMoveSubsMu.Unlock()
}

// MoveCascadeRequest represents payload for POST /gateway/cascade/move.
type MoveCascadeRequest struct {
	CascadeID  string   `json:"cascadeId,omitempty"`
	CascadeIDs []string `json:"cascadeIds,omitempty"`
	ProjectID  string   `json:"projectId,omitempty"`
	Reset      bool     `json:"reset,omitempty"`
}

// HandleCascadeMove serves GET and POST /gateway/cascade/move.
func (p *Proxy) HandleCascadeMove(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		overrides := loadConversationWorkspaceOverrides()
		writeJSONOK(w, map[string]interface{}{
			"ok":        true,
			"overrides": overrides,
		})
	case http.MethodPost:
		var req MoveCascadeRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 512*1024)).Decode(&req); err != nil {
			writeJSONError(w, "invalid request body", http.StatusBadRequest)
			return
		}
		ids := make([]string, 0, len(req.CascadeIDs)+1)
		if strings.TrimSpace(req.CascadeID) != "" {
			ids = append(ids, strings.TrimSpace(req.CascadeID))
		}
		for _, id := range req.CascadeIDs {
			if t := strings.TrimSpace(id); t != "" {
				ids = append(ids, t)
			}
		}

		targetPID := strings.TrimSpace(req.ProjectID)
		reset := req.Reset || targetPID == ""
		if !reset && (targetPID == "chat" || targetPID == "standalone") {
			targetPID = "outside-of-project"
		}

		movedCount, err := setConversationWorkspaceOverrides(ids, targetPID, reset)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadRequest)
			return
		}

		wsName := ""
		if !reset {
			if targetPID == "outside-of-project" {
				wsName = "Chat"
			} else {
				resolveWS := p.BuildWorkspaceResolver()
				wsName = resolveWS(targetPID, nil, nil).WorkspaceName
			}
		}

		p.invalidateProjectsCache()
		p.invalidateAllTrajectories()
		p.invalidateEnrichedListCache()
		p.notifyEnrichedListChanged()
		p.events.NotifyProjectsChanged()
		p.events.requestCheck()
		p.broadcastCascadeMove(cascadeMoveEvent{
			CascadeIDs: ids,
			ProjectID:  targetPID,
			Reset:      reset,
		})

		slog.Info(fmt.Sprintf("[CascadeMove] moved %d conversation(s) -> projectId=%q reset=%t", movedCount, targetPID, reset))
		writeJSONOK(w, map[string]interface{}{
			"ok":            true,
			"movedCount":    movedCount,
			"cascadeIds":    ids,
			"projectId":     targetPID,
			"reset":         reset,
			"workspaceName": wsName,
		})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Protobuf & JSON wire patchers for Desktop Web JetboxSubscribeToSummaries ---
//
// Antigravity 2.38 wire schema (verified against live Connect+proto stream):
//   JetboxSubscribeToSummariesResponse:
//     field 1 (bytes, repeated map entry): updates<string cascadeId, CascadeTrajectorySummary>
//       entry field 1 (string): cascadeId
//       entry field 2 (bytes):  CascadeTrajectorySummary
//         field 17 (bytes): CortexTrajectoryMetadata trajectory_metadata
//           field 18 (string): project_id

func consumeProtoVarint(b []byte, i int) (uint64, int, bool) {
	var val uint64
	var shift uint
	for i < len(b) && shift < 64 {
		c := b[i]
		i++
		val |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return val, i, true
		}
		shift += 7
	}
	return 0, i, false
}

func appendMoveProtoVarint(dst []byte, v uint64) []byte {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	return append(dst, tmp[:n]...)
}

func appendProtoBytesField(dst []byte, fieldNum uint64, val []byte) []byte {
	dst = appendMoveProtoVarint(dst, (fieldNum<<3)|2)
	dst = appendMoveProtoVarint(dst, uint64(len(val)))
	return append(dst, val...)
}

func skipProtoField(b []byte, i int, wireType uint64) (int, bool) {
	switch wireType {
	case 0:
		_, next, ok := consumeProtoVarint(b, i)
		return next, ok
	case 1:
		if i+8 > len(b) {
			return i, false
		}
		return i + 8, true
	case 2:
		ln, next, ok := consumeProtoVarint(b, i)
		if !ok || next+int(ln) > len(b) || int(ln) < 0 {
			return i, false
		}
		return next + int(ln), true
	case 5:
		if i+4 > len(b) {
			return i, false
		}
		return i + 4, true
	default:
		return i, false
	}
}

// patchTrajectoryMetadataProtoProjectID rewrites field 18 (project_id) inside CortexTrajectoryMetadata
// while preserving every other field byte-for-byte.
func patchTrajectoryMetadataProtoProjectID(metaBytes []byte, projectID string) []byte {
	out := make([]byte, 0, len(metaBytes)+len(projectID)+4)
	i := 0
	for i < len(metaBytes) {
		fieldStart := i
		tag, next, ok := consumeProtoVarint(metaBytes, i)
		if !ok {
			return metaBytes
		}
		fnum := tag >> 3
		wtype := tag & 7
		end, ok := skipProtoField(metaBytes, next, wtype)
		if !ok {
			return metaBytes
		}
		if fnum == 18 && wtype == 2 {
			// Strip old project_id; replaced below.
			i = end
			continue
		}
		out = append(out, metaBytes[fieldStart:end]...)
		i = end
	}
	if projectID != "" {
		out = appendProtoBytesField(out, 18, []byte(projectID))
	}
	return out
}

// patchCascadeSummaryProtoProjectID rewrites field 17 -> field 18 inside CascadeTrajectorySummary
// while preserving all other fields byte-for-byte.
func patchCascadeSummaryProtoProjectID(summaryBytes []byte, projectID string) []byte {
	out := make([]byte, 0, len(summaryBytes)+len(projectID)+8)
	foundMeta := false
	i := 0
	for i < len(summaryBytes) {
		fieldStart := i
		tag, next, ok := consumeProtoVarint(summaryBytes, i)
		if !ok {
			return summaryBytes
		}
		fnum := tag >> 3
		wtype := tag & 7
		end, ok := skipProtoField(summaryBytes, next, wtype)
		if !ok {
			return summaryBytes
		}
		if fnum == 17 && wtype == 2 {
			ln, payloadStart, ok2 := consumeProtoVarint(summaryBytes, next)
			if !ok2 || payloadStart+int(ln) != end {
				out = append(out, summaryBytes[fieldStart:end]...)
			} else {
				patchedMeta := patchTrajectoryMetadataProtoProjectID(summaryBytes[payloadStart:end], projectID)
				out = appendProtoBytesField(out, 17, patchedMeta)
				foundMeta = true
			}
			i = end
			continue
		}
		out = append(out, summaryBytes[fieldStart:end]...)
		i = end
	}
	if !foundMeta && projectID != "" {
		patchedMeta := patchTrajectoryMetadataProtoProjectID(nil, projectID)
		out = appendProtoBytesField(out, 17, patchedMeta)
	}
	return out
}

func buildJetboxSummariesUpdateProtoEntry(cascadeID string, summaryBytes []byte) []byte {
	entry := make([]byte, 0, len(cascadeID)+len(summaryBytes)+12)
	entry = appendProtoBytesField(entry, 1, []byte(cascadeID))
	entry = appendProtoBytesField(entry, 2, summaryBytes)
	return appendProtoBytesField(nil, 1, entry)
}

// patchJetboxSummariesProtoFrame inspects a JetboxSubscribeToSummariesResponse protobuf payload,
// optionally recording raw upstream summaries in captureRaw, and rewrites project_id for any
// cascade present in overrides.
func patchJetboxSummariesProtoFrame(
	payload []byte,
	overrides map[string]ConversationWorkspaceOverride,
	captureRaw func(cascadeID string, rawSummary []byte),
) ([]byte, bool) {
	if len(payload) == 0 {
		return payload, false
	}
	var out []byte
	modified := false
	i := 0
	for i < len(payload) {
		fieldStart := i
		tag, next, ok := consumeProtoVarint(payload, i)
		if !ok {
			return payload, false
		}
		fnum := tag >> 3
		wtype := tag & 7
		end, ok := skipProtoField(payload, next, wtype)
		if !ok {
			return payload, false
		}
		if fnum == 1 && wtype == 2 {
			ln, entryStart, ok2 := consumeProtoVarint(payload, next)
			if ok2 && entryStart+int(ln) == end {
				entryBytes := payload[entryStart:end]
				cid, summaryBytes, hasSummary := parseJetboxSummariesMapEntry(entryBytes)
				if cid != "" && hasSummary {
					if captureRaw != nil {
						cp := make([]byte, len(summaryBytes))
						copy(cp, summaryBytes)
						captureRaw(cid, cp)
					}
					if ov, hasOv := overrides[cid]; hasOv && ov.ProjectID != "" {
						if !modified {
							out = make([]byte, 0, len(payload)+64)
							out = append(out, payload[:fieldStart]...)
							modified = true
						}
						patchedSummary := patchCascadeSummaryProtoProjectID(summaryBytes, ov.ProjectID)
						out = append(out, buildJetboxSummariesUpdateProtoEntry(cid, patchedSummary)...)
						i = end
						continue
					}
				}
			}
		}
		if modified {
			out = append(out, payload[fieldStart:end]...)
		}
		i = end
	}
	if !modified {
		return payload, false
	}
	return out, true
}

func parseJetboxSummariesMapEntry(entry []byte) (string, []byte, bool) {
	var cid string
	var summary []byte
	var hasSummary bool
	i := 0
	for i < len(entry) {
		tag, next, ok := consumeProtoVarint(entry, i)
		if !ok {
			break
		}
		fnum := tag >> 3
		wtype := tag & 7
		end, ok := skipProtoField(entry, next, wtype)
		if !ok {
			break
		}
		if wtype == 2 {
			ln, valStart, ok2 := consumeProtoVarint(entry, next)
			if ok2 && valStart+int(ln) == end {
				if fnum == 1 {
					cid = string(entry[valStart:end])
				} else if fnum == 2 {
					summary = entry[valStart:end]
					hasSummary = true
				}
			}
		}
		i = end
	}
	return cid, summary, hasSummary
}

func patchJetboxSummariesJSONFrame(
	payload []byte,
	overrides map[string]ConversationWorkspaceOverride,
	captureRaw func(cascadeID string, rawSummary []byte),
) ([]byte, bool) {
	if len(payload) == 0 {
		return payload, false
	}
	var rawEnv map[string]json.RawMessage
	if err := json.Unmarshal(payload, &rawEnv); err != nil {
		return payload, false
	}
	updatesRaw, ok := rawEnv["updates"]
	if !ok || len(bytes.TrimSpace(updatesRaw)) == 0 {
		return payload, false
	}
	var updates map[string]json.RawMessage
	if err := json.Unmarshal(updatesRaw, &updates); err != nil || len(updates) == 0 {
		return payload, false
	}
	modified := false
	for cid, rawSum := range updates {
		trimmed := bytes.TrimSpace(rawSum)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		if captureRaw != nil {
			cp := make([]byte, len(trimmed))
			copy(cp, trimmed)
			captureRaw(cid, cp)
		}
		ov, hasOv := overrides[cid]
		if !hasOv || ov.ProjectID == "" {
			continue
		}
		if patched, ok := patchJSONSummaryProjectID(trimmed, ov.ProjectID); ok {
			updates[cid] = patched
			modified = true
		}
	}
	if !modified {
		return payload, false
	}
	newUpdates, err := json.Marshal(updates)
	if err != nil {
		return payload, false
	}
	rawEnv["updates"] = newUpdates
	out, err := json.Marshal(rawEnv)
	if err != nil {
		return payload, false
	}
	return out, true
}

func patchJSONSummaryProjectID(rawSummary []byte, projectID string) (json.RawMessage, bool) {
	var m map[string]interface{}
	if err := json.Unmarshal(rawSummary, &m); err != nil || m == nil {
		return nil, false
	}
	meta, _ := m["trajectoryMetadata"].(map[string]interface{})
	if meta == nil {
		meta = make(map[string]interface{})
	}
	meta["projectId"] = projectID
	m["trajectoryMetadata"] = meta
	out, err := json.Marshal(m)
	if err != nil {
		return nil, false
	}
	return out, true
}

func encodeConnectEnvelopeWithFlag(flag byte, data []byte) []byte {
	buf := make([]byte, 5+len(data))
	buf[0] = flag
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(data)))
	copy(buf[5:], data)
	return buf
}

func gunzipBytes(src []byte) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	return io.ReadAll(io.LimitReader(gr, 32*1024*1024))
}

func gzipBytes(src []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(src); err != nil {
		_ = gw.Close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// handleJetboxSubscribeToSummaries proxies Desktop Web's JetboxSubscribeToSummaries Connect stream
// while transparently rewriting trajectoryMetadata.projectId from roaming workspace overrides and
// pushing live incremental update frames whenever POST /gateway/cascade/move fires.
func (p *Proxy) handleJetboxSubscribeToSummaries(w http.ResponseWriter, r *http.Request, rp http.Handler, reqPath string, port int, token string) {
	client := p.streamingHTTPClient()
	if client == nil || port <= 0 {
		fwdReq := r.Clone(r.Context())
		fwdReq.URL.Path = reqPath
		rp.ServeHTTP(w, fwdReq)
		return
	}

	reqBody, err := io.ReadAll(io.LimitReader(r.Body, 1024*1024))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	upURL := fmt.Sprintf("https://127.0.0.1:%d%s", port, reqPath)
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upURL, bytes.NewReader(reqBody))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for k, vv := range r.Header {
		switch strings.ToLower(k) {
		case "host", "connection", "content-length", "accept-encoding", "connect-accept-encoding", "cookie", "authorization":
			continue
		}
		for _, v := range vv {
			upReq.Header.Add(k, v)
		}
	}
	if token != "" {
		upReq.Header.Set("x-codeium-csrf-token", token)
	}

	resp, err := client.Do(upReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vv := range resp.Header {
		switch strings.ToLower(k) {
		case "connection", "transfer-encoding", "content-length":
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	isProto := strings.Contains(ct, "application/connect+proto")
	isJSON := strings.Contains(ct, "application/connect+json")
	if resp.StatusCode != http.StatusOK || (!isProto && !isJSON) {
		_, _ = io.Copy(w, resp.Body)
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	isGzipEnc := strings.EqualFold(strings.TrimSpace(resp.Header.Get("Connect-Content-Encoding")), "gzip")

	var (
		writeMu sync.Mutex
		rawMu   sync.RWMutex
		rawSeen = make(map[string][]byte)
		doneCh  = make(chan struct{})
	)
	defer close(doneCh)

	writeEnvelope := func(flag byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		frame := encodeConnectEnvelopeWithFlag(flag, payload)
		if _, werr := w.Write(frame); werr != nil {
			return werr
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	captureRaw := func(cid string, raw []byte) {
		rawMu.Lock()
		rawSeen[cid] = raw
		rawMu.Unlock()
	}

	// Listen for live POST /gateway/cascade/move events and push immediate patched update frames!
	moveCh := p.subscribeCascadeMove()
	defer p.unsubscribeCascadeMove(moveCh)
	go func() {
		for {
			select {
			case <-doneCh:
				return
			case <-r.Context().Done():
				return
			case ev := <-moveCh:
				overrides := loadConversationWorkspaceOverrides()
				var payload []byte
				if isProto {
					var buf []byte
					rawMu.RLock()
					for _, cid := range ev.CascadeIDs {
						orig, ok := rawSeen[cid]
						if !ok || len(orig) == 0 {
							continue
						}
						summaryToSend := orig
						if ov, hasOv := overrides[cid]; hasOv && ov.ProjectID != "" {
							summaryToSend = patchCascadeSummaryProtoProjectID(orig, ov.ProjectID)
						}
						buf = append(buf, buildJetboxSummariesUpdateProtoEntry(cid, summaryToSend)...)
					}
					rawMu.RUnlock()
					payload = buf
				} else {
					updates := make(map[string]json.RawMessage)
					rawMu.RLock()
					for _, cid := range ev.CascadeIDs {
						orig, ok := rawSeen[cid]
						if !ok || len(orig) == 0 {
							continue
						}
						if ov, hasOv := overrides[cid]; hasOv && ov.ProjectID != "" {
							if patched, ok2 := patchJSONSummaryProjectID(orig, ov.ProjectID); ok2 {
								updates[cid] = patched
								continue
							}
						}
						updates[cid] = json.RawMessage(orig)
					}
					rawMu.RUnlock()
					if len(updates) > 0 {
						payload, _ = json.Marshal(map[string]interface{}{"updates": updates})
					}
				}
				if len(payload) == 0 {
					continue
				}
				outFlag := byte(0)
				if isGzipEnc {
					if gz, gerr := gzipBytes(payload); gerr == nil {
						payload = gz
						outFlag = 1
					}
				}
				_ = writeEnvelope(outFlag, payload)
			}
		}
	}()

	for {
		flag, body, rerr := readConnectEnvelope(resp.Body)
		if rerr != nil {
			return
		}
		// Connect end-of-stream frames carry flag bit 0x02; forward untouched.
		if flag&0x02 != 0 {
			_ = writeEnvelope(flag, body)
			return
		}

		unpacked := body
		wasCompressed := flag&0x01 != 0
		if wasCompressed {
			if isGzipEnc {
				if plain, gerr := gunzipBytes(body); gerr == nil {
					unpacked = plain
				} else {
					if werr := writeEnvelope(flag, body); werr != nil {
						return
					}
					continue
				}
			} else {
				if werr := writeEnvelope(flag, body); werr != nil {
					return
				}
				continue
			}
		}

		overrides := loadConversationWorkspaceOverrides()
		var patched []byte
		var changed bool
		if isProto {
			patched, changed = patchJetboxSummariesProtoFrame(unpacked, overrides, captureRaw)
		} else {
			patched, changed = patchJetboxSummariesJSONFrame(unpacked, overrides, captureRaw)
		}

		outFlag := flag
		outPayload := body
		if changed {
			if wasCompressed && isGzipEnc {
				if gz, gerr := gzipBytes(patched); gerr == nil {
					outPayload = gz
				} else {
					outFlag = flag &^ 0x01
					outPayload = patched
				}
			} else {
				outPayload = patched
			}
		}
		if werr := writeEnvelope(outFlag, outPayload); werr != nil {
			return
		}
	}
}

// --- Desktop Web /connect-websocket JSON JetboxSubscribeToSummaries patcher ---

// resolveProjectIDForWorkspaceURIs resolves a registered project UUID matching any of the given
// workspace URIs. Used only when an upstream summary omits trajectoryMetadata.projectId (for example,
// a freshly created 0-step workspace session) so it stays inside its workspace folder on Desktop Web.
func (p *Proxy) resolveProjectIDForWorkspaceURIs(uris []string) string {
	if len(uris) == 0 {
		return ""
	}
	projects, err := p.GetProjects()
	if err != nil || len(projects) == 0 {
		return ""
	}
	norm := func(raw string) string {
		s := strings.TrimSpace(raw)
		s = strings.TrimPrefix(s, "file://")
		s = strings.TrimRight(s, "/")
		return s
	}
	byNorm := make(map[string]string, len(projects)*2)
	for _, proj := range projects {
		pid := strings.TrimSpace(proj.ID)
		if pid == "" || pid == "outside-of-project" {
			continue
		}
		if u := norm(proj.URI); u != "" {
			if _, exists := byNorm[u]; !exists {
				byNorm[u] = pid
			}
		}
		if fp := norm(proj.Path); fp != "" {
			if _, exists := byNorm[fp]; !exists {
				byNorm[fp] = pid
			}
		}
	}
	for _, u := range uris {
		if pid := byNorm[norm(u)]; pid != "" {
			return pid
		}
	}
	return ""
}

// patchCascadeSummaryJSONRaw rewrites trajectoryMetadata.projectId on a single CascadeTrajectorySummary
// JSON object while preserving all unknown fields losslessly.
func patchCascadeSummaryJSONRaw(raw json.RawMessage, targetPID string) (json.RawMessage, bool) {
	if len(raw) == 0 || targetPID == "" {
		return raw, false
	}
	var sumObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sumObj); err != nil || sumObj == nil {
		return raw, false
	}
	var metaObj map[string]json.RawMessage
	if metaRaw, ok := sumObj["trajectoryMetadata"]; ok && len(metaRaw) > 0 && string(bytes.TrimSpace(metaRaw)) != "null" {
		if err := json.Unmarshal(metaRaw, &metaObj); err != nil {
			return raw, false
		}
	}
	if metaObj == nil {
		metaObj = make(map[string]json.RawMessage)
	}
	var existingPID string
	if pidRaw, ok := metaObj["projectId"]; ok {
		_ = json.Unmarshal(pidRaw, &existingPID)
	}
	if existingPID == targetPID {
		return raw, false
	}
	encodedPID, err := json.Marshal(targetPID)
	if err != nil {
		return raw, false
	}
	metaObj["projectId"] = json.RawMessage(encodedPID)
	newMeta, err := json.Marshal(metaObj)
	if err != nil {
		return raw, false
	}
	sumObj["trajectoryMetadata"] = json.RawMessage(newMeta)
	out, err := json.Marshal(sumObj)
	if err != nil {
		return raw, false
	}
	return json.RawMessage(out), true
}

func extractSummaryWorkspaceURIsWhenProjectIDMissing(raw json.RawMessage) []string {
	if !bytes.Contains(raw, []byte("workspaceUris")) {
		return nil
	}
	var probe struct {
		TrajectoryMetadata struct {
			ProjectID     string   `json:"projectId"`
			WorkspaceURIs []string `json:"workspaceUris"`
		} `json:"trajectoryMetadata"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil
	}
	if strings.TrimSpace(probe.TrajectoryMetadata.ProjectID) != "" {
		return nil
	}
	return probe.TrajectoryMetadata.WorkspaceURIs
}

// patchConnectWSSummariesFrame rewrites trajectoryMetadata.projectId inside a Desktop Web
// /connect-websocket JSON data frame for JetboxSubscribeToSummaries:
//
//	{"streamId":"...","type":"data","payload":{"updates":{"<cid>":{...}}}}
func patchConnectWSSummariesFrame(
	frame []byte,
	overrides map[string]ConversationWorkspaceOverride,
	fallbackPIDByURI func([]string) string,
	captureRaw func(cid string, raw json.RawMessage),
) ([]byte, bool) {
	if !bytes.Contains(frame, []byte(`"updates"`)) {
		return frame, false
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(frame, &env); err != nil || env == nil {
		return frame, false
	}
	payloadRaw, ok := env["payload"]
	if !ok || len(payloadRaw) == 0 {
		return frame, false
	}
	var payloadObj map[string]json.RawMessage
	if err := json.Unmarshal(payloadRaw, &payloadObj); err != nil || payloadObj == nil {
		return frame, false
	}
	updatesRaw, ok := payloadObj["updates"]
	if !ok || len(updatesRaw) == 0 {
		return frame, false
	}
	var updates map[string]json.RawMessage
	if err := json.Unmarshal(updatesRaw, &updates); err != nil || len(updates) == 0 {
		return frame, false
	}

	changed := false
	for cid, rawSum := range updates {
		if captureRaw != nil && len(rawSum) > 0 {
			cp := append(json.RawMessage(nil), rawSum...)
			captureRaw(cid, cp)
		}
		targetPID := ""
		if ov, hasOv := overrides[cid]; hasOv && ov.ProjectID != "" {
			targetPID = ov.ProjectID
		} else if fallbackPIDByURI != nil {
			if uris := extractSummaryWorkspaceURIsWhenProjectIDMissing(rawSum); len(uris) > 0 {
				targetPID = fallbackPIDByURI(uris)
			}
		}
		if targetPID == "" {
			continue
		}
		if patchedSum, sumChanged := patchCascadeSummaryJSONRaw(rawSum, targetPID); sumChanged {
			updates[cid] = patchedSum
			changed = true
		}
	}
	if !changed {
		return frame, false
	}
	newUpdates, err := json.Marshal(updates)
	if err != nil {
		return frame, false
	}
	payloadObj["updates"] = json.RawMessage(newUpdates)
	newPayload, err := json.Marshal(payloadObj)
	if err != nil {
		return frame, false
	}
	env["payload"] = json.RawMessage(newPayload)
	out, err := json.Marshal(env)
	if err != nil {
		return frame, false
	}
	return out, true
}

func buildConnectWSSummaryPushFrame(streamID string, updates map[string]json.RawMessage) ([]byte, error) {
	return json.Marshal(map[string]interface{}{
		"streamId": streamID,
		"type":     "data",
		"payload": map[string]interface{}{
			"updates": updates,
		},
	})
}
