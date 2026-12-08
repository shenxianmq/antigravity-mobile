package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"antigravity-mobile/internal/inspector"
)

func TestCascadeMoveStoreAndHandler(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("MULTIGRAVITY_DATA_DIR", tmp)
	invalidateConversationOverridesCache()
	t.Cleanup(invalidateConversationOverridesCache)

	p := NewProxy(inspector.NewInspector(5 * time.Second))

	cid1 := "11111111-1111-4111-8111-111111111111"
	cid2 := "22222222-2222-4222-8222-222222222222"
	targetPID := "33333333-3333-4333-8333-333333333333"

	// 1. Move batch to target workspace
	body := `{"cascadeIds":["` + cid1 + `","` + cid2 + `"],"projectId":"` + targetPID + `"}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/cascade/move", bytes.NewBufferString(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /gateway/cascade/move status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Read overrides back via GET
	recGet := httptest.NewRecorder()
	p.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/gateway/cascade/move", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /gateway/cascade/move status=%d body=%s", recGet.Code, recGet.Body.String())
	}
	var got struct {
		OK        bool                                     `json:"ok"`
		Overrides map[string]ConversationWorkspaceOverride `json:"overrides"`
	}
	if err := json.Unmarshal(recGet.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode GET response: %v", err)
	}
	if got.Overrides[cid1].ProjectID != targetPID || got.Overrides[cid2].ProjectID != targetPID {
		t.Fatalf("unexpected overrides: %+v", got.Overrides)
	}

	// 3. Move cid2 to standalone chat ("chat" alias -> "outside-of-project")
	recChat := httptest.NewRecorder()
	p.ServeHTTP(recChat, httptest.NewRequest(http.MethodPost, "/gateway/cascade/move", bytes.NewBufferString(`{"cascadeId":"`+cid2+`","projectId":"chat"}`)))
	if recChat.Code != http.StatusOK {
		t.Fatalf("move to chat failed: %d %s", recChat.Code, recChat.Body.String())
	}
	ovs := loadConversationWorkspaceOverrides()
	if ovs[cid2].ProjectID != "outside-of-project" {
		t.Fatalf("expected outside-of-project, got %q", ovs[cid2].ProjectID)
	}

	// 4. Reset cid1 back to original upstream workspace
	recReset := httptest.NewRecorder()
	p.ServeHTTP(recReset, httptest.NewRequest(http.MethodPost, "/gateway/cascade/move", bytes.NewBufferString(`{"cascadeId":"`+cid1+`","reset":true}`)))
	if recReset.Code != http.StatusOK {
		t.Fatalf("reset failed: %d %s", recReset.Code, recReset.Body.String())
	}
	ovs = loadConversationWorkspaceOverrides()
	if _, exists := ovs[cid1]; exists {
		t.Fatalf("expected cid1 override removed after reset")
	}
	if ovs[cid2].ProjectID != "outside-of-project" {
		t.Fatalf("expected cid2 override preserved after cid1 reset")
	}
}

func TestPatchJetboxSummariesProtoFrame(t *testing.T) {
	cidMoved := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	cidUntouched := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	oldPID := "11111111-1111-4111-8111-111111111111"
	newPID := "99999999-9999-4999-8999-999999999999"

	// Build a minimal CascadeTrajectorySummary proto with summary(f1)="hello", metadata(f17)={project_id(f18)=oldPID, init_state(f3)="keep"}
	buildSummary := func(title, pid, initState string) []byte {
		var meta []byte
		meta = appendProtoBytesField(meta, 3, []byte(initState))
		if pid != "" {
			meta = appendProtoBytesField(meta, 18, []byte(pid))
		}
		var sum []byte
		sum = appendProtoBytesField(sum, 1, []byte(title))
		sum = appendProtoBytesField(sum, 17, meta)
		return sum
	}

	var frame []byte
	frame = append(frame, buildJetboxSummariesUpdateProtoEntry(cidMoved, buildSummary("Moved Chat", oldPID, "state-1"))...)
	frame = append(frame, buildJetboxSummariesUpdateProtoEntry(cidUntouched, buildSummary("Stay Chat", oldPID, "state-2"))...)

	captured := make(map[string][]byte)
	overrides := map[string]ConversationWorkspaceOverride{
		cidMoved: {ProjectID: newPID},
	}

	patched, changed := patchJetboxSummariesProtoFrame(frame, overrides, func(cid string, raw []byte) {
		captured[cid] = raw
	})
	if !changed {
		t.Fatalf("expected frame to be modified")
	}
	if len(captured) != 2 {
		t.Fatalf("expected 2 captured raw summaries, got %d", len(captured))
	}

	// Parse patched entries and assert cidMoved has newPID while preserving title & initState, and cidUntouched retains oldPID.
	gotPIDs := map[string]string{}
	gotTitles := map[string]string{}
	i := 0
	for i < len(patched) {
		tag, next, ok := consumeProtoVarint(patched, i)
		if !ok {
			t.Fatalf("bad tag at %d", i)
		}
		end, ok := skipProtoField(patched, next, tag&7)
		if !ok {
			t.Fatalf("bad field at %d", i)
		}
		ln, start, _ := consumeProtoVarint(patched, next)
		entry := patched[start : start+int(ln)]
		cid, sum, okSum := parseJetboxSummariesMapEntry(entry)
		if !okSum {
			t.Fatalf("failed to parse map entry")
		}
		// Inspect sum fields 1 (title) and 17->18 (project_id)
		j := 0
		for j < len(sum) {
			st, sn, _ := consumeProtoVarint(sum, j)
			se, _ := skipProtoField(sum, sn, st&7)
			if st>>3 == 1 && st&7 == 2 {
				sl, ss, _ := consumeProtoVarint(sum, sn)
				gotTitles[cid] = string(sum[ss : ss+int(sl)])
			}
			if st>>3 == 17 && st&7 == 2 {
				ml, ms, _ := consumeProtoVarint(sum, sn)
				meta := sum[ms : ms+int(ml)]
				k := 0
				for k < len(meta) {
					mt, mn, _ := consumeProtoVarint(meta, k)
					me, _ := skipProtoField(meta, mn, mt&7)
					if mt>>3 == 18 && mt&7 == 2 {
						pl, ps, _ := consumeProtoVarint(meta, mn)
						gotPIDs[cid] = string(meta[ps : ps+int(pl)])
					}
					k = me
				}
			}
			j = se
		}
		i = end
	}

	if gotPIDs[cidMoved] != newPID {
		t.Fatalf("cidMoved project_id = %q, want %q", gotPIDs[cidMoved], newPID)
	}
	if gotTitles[cidMoved] != "Moved Chat" {
		t.Fatalf("cidMoved title corrupted: %q", gotTitles[cidMoved])
	}
	if gotPIDs[cidUntouched] != oldPID {
		t.Fatalf("cidUntouched project_id = %q, want %q", gotPIDs[cidUntouched], oldPID)
	}
}

func TestPatchConnectWSSummariesFrame(t *testing.T) {
	frame := []byte(`{"streamId":"s-1","type":"data","payload":{"updates":{"cid-moved":{"summary":"Moved","trajectoryMetadata":{"projectId":"old-proj","workspaceUris":["file:///a"]},"extraField":123},"cid-empty-pid":{"summary":"Ready","trajectoryMetadata":{"workspaceUris":["file:///work/oss"]}},"cid-untouched":{"summary":"Stay","trajectoryMetadata":{"projectId":"keep-proj"}}}}}`)
	overrides := map[string]ConversationWorkspaceOverride{
		"cid-moved": {ProjectID: "new-proj"},
	}
	fallback := func(uris []string) string {
		for _, u := range uris {
			if u == "file:///work/oss" {
				return "oss-proj"
			}
		}
		return ""
	}
	captured := map[string]int{}
	patched, changed := patchConnectWSSummariesFrame(frame, overrides, fallback, func(cid string, raw json.RawMessage) {
		captured[cid] = len(raw)
	})
	if !changed {
		t.Fatal("expected frame to be patched")
	}
	if len(captured) != 3 {
		t.Fatalf("expected 3 captured raw summaries, got %d", len(captured))
	}
	var out struct {
		StreamID string `json:"streamId"`
		Type     string `json:"type"`
		Payload  struct {
			Updates map[string]struct {
				ExtraField         int `json:"extraField"`
				TrajectoryMetadata struct {
					ProjectID string `json:"projectId"`
				} `json:"trajectoryMetadata"`
			} `json:"updates"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(patched, &out); err != nil {
		t.Fatalf("unmarshal patched frame: %v", err)
	}
	if out.StreamID != "s-1" || out.Type != "data" {
		t.Fatalf("envelope corrupted: %+v", out)
	}
	if got := out.Payload.Updates["cid-moved"].TrajectoryMetadata.ProjectID; got != "new-proj" {
		t.Fatalf("cid-moved projectId=%q, want new-proj", got)
	}
	if got := out.Payload.Updates["cid-moved"].ExtraField; got != 123 {
		t.Fatalf("unknown field lost: extraField=%d", got)
	}
	if got := out.Payload.Updates["cid-empty-pid"].TrajectoryMetadata.ProjectID; got != "oss-proj" {
		t.Fatalf("cid-empty-pid projectId=%q, want oss-proj", got)
	}
	if got := out.Payload.Updates["cid-untouched"].TrajectoryMetadata.ProjectID; got != "keep-proj" {
		t.Fatalf("cid-untouched projectId=%q, want keep-proj", got)
	}
}
