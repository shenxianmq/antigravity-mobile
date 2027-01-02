package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestHandleNotesLifecycleAndUnknownFieldPreservation(t *testing.T) {
	dir := t.TempDir()
	notesPath := filepath.Join(dir, "notes.json")
	prevOverride := agyPlusNotesPathOverride
	agyPlusNotesPathOverride = notesPath
	invalidateAgyPlusNotesCache()
	t.Cleanup(func() {
		agyPlusNotesPathOverride = prevOverride
		invalidateAgyPlusNotesCache()
	})

	p := &Proxy{}

	// 1. Missing file is available=true with empty items and autoArchiveOnUse=true
	rec := httptest.NewRecorder()
	p.HandleNotes(rec, httptest.NewRequest(http.MethodGet, "/gateway/notes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET missing notes status = %d", rec.Code)
	}
	var snap AgyPlusNotesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !snap.Available || !snap.Settings.AutoArchiveOnUse || snap.ActiveCount != 0 {
		t.Fatalf("unexpected initial snap: %+v", snap)
	}

	// Seed file with unknown top-level field to verify lossless write
	seed := `{"version":1,"customMeta":"keep-me","settings":{"autoArchiveOnUse":true},"items":[]}`
	if err := os.WriteFile(notesPath, []byte(seed), 0o600); err != nil {
		t.Fatalf("write seed: %v", err)
	}
	invalidateAgyPlusNotesCache()

	// 2. Add two notes
	add1 := httptest.NewRecorder()
	p.HandleNotes(add1, httptest.NewRequest(http.MethodPost, "/gateway/notes", bytes.NewBufferString(`{"content":"给手机端加素笺","workspace":"antigravity-mobile"}`)))
	if add1.Code != http.StatusOK {
		t.Fatalf("POST /gateway/notes status = %d, body = %s", add1.Code, add1.Body.String())
	}
	if err := json.Unmarshal(add1.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode add1: %v", err)
	}
	if snap.ActiveCount != 1 || len(snap.Items) != 1 {
		t.Fatalf("expected 1 active note, got %+v", snap)
	}
	id1 := snap.Items[0].ID

	// 3. Pin & edit note
	upd := httptest.NewRecorder()
	p.HandleNotesAction(upd, httptest.NewRequest(http.MethodPost, "/gateway/notes/action", bytes.NewBufferString(`{"action":"update","id":"`+id1+`","content":"给手机端加素笺（更新）","pinned":true}`)))
	if upd.Code != http.StatusOK {
		t.Fatalf("update status = %d, body = %s", upd.Code, upd.Body.String())
	}
	if err := json.Unmarshal(upd.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode upd: %v", err)
	}
	if !snap.Items[0].Pinned || snap.Items[0].Content != "给手机端加素笺（更新）" {
		t.Fatalf("unexpected updated item: %+v", snap.Items[0])
	}

	// 4. Use note with autoArchiveOnUse=true -> moves to archived
	useRec := httptest.NewRecorder()
	p.HandleNotesAction(useRec, httptest.NewRequest(http.MethodPost, "/gateway/notes/action", bytes.NewBufferString(`{"action":"use","id":"`+id1+`"}`)))
	if useRec.Code != http.StatusOK {
		t.Fatalf("use status = %d", useRec.Code)
	}
	if err := json.Unmarshal(useRec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode use: %v", err)
	}
	if snap.ActiveCount != 0 || snap.ArchivedCount != 1 {
		t.Fatalf("expected active=0 archived=1, got %+v", snap)
	}

	// 5. Restore & toggle autoArchiveOnUse=false
	restRec := httptest.NewRecorder()
	p.HandleNotesAction(restRec, httptest.NewRequest(http.MethodPost, "/gateway/notes/action", bytes.NewBufferString(`{"action":"restore","id":"`+id1+`"}`)))
	if restRec.Code != http.StatusOK {
		t.Fatalf("restore status = %d", restRec.Code)
	}
	setRec := httptest.NewRecorder()
	p.HandleNotesAction(setRec, httptest.NewRequest(http.MethodPost, "/gateway/notes/action", bytes.NewBufferString(`{"action":"set_settings","autoArchiveOnUse":false}`)))
	if setRec.Code != http.StatusOK {
		t.Fatalf("set_settings status = %d", setRec.Code)
	}
	useKeep := httptest.NewRecorder()
	p.HandleNotesAction(useKeep, httptest.NewRequest(http.MethodPost, "/gateway/notes/action", bytes.NewBufferString(`{"action":"use","id":"`+id1+`"}`)))
	if err := json.Unmarshal(useKeep.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode useKeep: %v", err)
	}
	if snap.ActiveCount != 1 || snap.Settings.AutoArchiveOnUse {
		t.Fatalf("expected active=1 with autoArchiveOnUse=false, got %+v", snap)
	}

	// 6. Verify unknown top-level field preserved on disk
	rawDisk, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatalf("read disk: %v", err)
	}
	var diskMap map[string]any
	if err := json.Unmarshal(rawDisk, &diskMap); err != nil {
		t.Fatalf("unmarshal disk: %v", err)
	}
	if diskMap["customMeta"] != "keep-me" {
		t.Fatalf("customMeta lost: %+v", diskMap)
	}

	// 7. Corrupt file refuses overwrite (409)
	if err := os.WriteFile(notesPath, []byte("{broken json"), 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	invalidateAgyPlusNotesCache()
	corruptRec := httptest.NewRecorder()
	p.HandleNotes(corruptRec, httptest.NewRequest(http.MethodPost, "/gateway/notes", bytes.NewBufferString(`{"content":"should fail"}`)))
	if corruptRec.Code != http.StatusConflict {
		t.Fatalf("corrupt POST status = %d, want 409", corruptRec.Code)
	}
}
