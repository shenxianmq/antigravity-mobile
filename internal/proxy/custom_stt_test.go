package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"antigravity-mobile/internal/i18n"
	"github.com/gorilla/websocket"
)

func synthSpeechPCM16(sampleRate, durationMs int, amp float64) []byte {
	n := sampleRate * durationMs / 1000
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		v := math.Sin(2 * math.Pi * 440.0 * float64(i) / float64(sampleRate))
		s := int16(v * amp * 32767.0)
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(s))
	}
	return out
}

func TestCustomSTTUtilities(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://127.0.0.1:8000", "http://127.0.0.1:8000/v1/audio/transcriptions"},
		{"http://127.0.0.1:8000/", "http://127.0.0.1:8000/v1/audio/transcriptions"},
		{"http://127.0.0.1:8000/v1", "http://127.0.0.1:8000/v1/audio/transcriptions"},
		{"http://127.0.0.1:8000/v1/", "http://127.0.0.1:8000/v1/audio/transcriptions"},
		{"http://127.0.0.1:8000/v1/audio/transcriptions", "http://127.0.0.1:8000/v1/audio/transcriptions"},
		{"http://127.0.0.1:8080/inference", "http://127.0.0.1:8080/inference"},
		{"https://api.groq.com/openai/v1", "https://api.groq.com/openai/v1/audio/transcriptions"},
	}
	for _, tc := range cases {
		got, err := resolveDictationTranscriptionURL(tc.in)
		if err != nil {
			t.Fatalf("resolveDictationTranscriptionURL(%q) err=%v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("resolveDictationTranscriptionURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	raw := "<|zh|><|NEUTRAL|><|Speech|><|woitn|>  你好世界\n测试  "
	if got := cleanSTTTranscript(raw); got != "你好世界 测试" {
		t.Fatalf("cleanSTTTranscript = %q, want %q", got, "你好世界 测试")
	}

	pcm := synthSpeechPCM16(16000, 250, 0.25)
	wav := encodePCM16ToWAV(pcm, 16000)
	if len(wav) != 44+len(pcm) {
		t.Fatalf("wav len = %d, want %d", len(wav), 44+len(pcm))
	}
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || string(wav[36:40]) != "data" {
		t.Fatalf("invalid WAV header: %q / %q / %q", wav[0:4], wav[8:12], wav[36:40])
	}
	if sr := binary.LittleEndian.Uint32(wav[24:28]); sr != 16000 {
		t.Fatalf("wav sampleRate = %d, want 16000", sr)
	}
	if rms := pcm16RMS(pcm); rms < 0.1 {
		t.Fatalf("speech pcm RMS = %f, expected > 0.1", rms)
	}
	if rms := pcm16RMS(make([]byte, 3200)); rms != 0 {
		t.Fatalf("silent pcm RMS = %f, expected 0", rms)
	}
}

func TestCustomSTTPrefsAndWebSocketDictation(t *testing.T) {
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", filepath.Join(t.TempDir(), "ai_assist_prefs.json"))
	t.Setenv("MGY_STT_BASE_URL", "")
	t.Setenv("MGY_STT_API_KEY", "")

	var callCount atomic.Int32
	var lastAuth atomic.Value
	var lastModel atomic.Value
	var lastLang atomic.Value
	var failNext atomic.Bool

	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		if failNext.Load() {
			http.Error(w, `{"error":{"message":"local sensevoice unavailable"}}`, http.StatusServiceUnavailable)
			return
		}
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		file, hdr, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "missing file", http.StatusBadRequest)
			return
		}
		wavBytes, _ := io.ReadAll(file)
		_ = file.Close()
		if !bytes.HasPrefix(wavBytes, []byte("RIFF")) || hdr.Filename != "audio.wav" {
			http.Error(w, "invalid wav upload", http.StatusBadRequest)
			return
		}
		lastAuth.Store(r.Header.Get("Authorization"))
		lastModel.Store(r.FormValue("model"))
		lastLang.Store(r.FormValue("language"))
		n := callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": "<|zh|><|NEUTRAL|><|Speech|><|woitn|>第" + string(rune('0'+n)) + "句",
		})
	}))
	defer sttSrv.Close()

	// Proxy with NO Antigravity upstream (insp == nil) must still serve custom STT!
	p := &Proxy{}

	// 1. Configure custom STT + run testConnection (testTarget="dictation")
	patchBody := map[string]interface{}{
		"dictationEngineMode": "openai_stt",
		"dictationBaseUrl":    sttSrv.URL + "/v1",
		"dictationModel":      "FunAudioLLM/SenseVoiceSmall",
		"dictationLanguage":   "zh",
		"dictationApiKey":     "sk-stt-secret-1234567890",
		"testConnection":      true,
		"testTarget":          "dictation",
	}
	rawPatch, _ := json.Marshal(patchBody)
	req := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", bytes.NewReader(rawPatch))
	rec := httptest.NewRecorder()
	p.HandleAIAssistPrefs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /gateway/ai-assist/prefs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var st AIAssistStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.TestOK == nil || !*st.TestOK {
		t.Fatalf("expected dictation testOk=true, got %+v", st)
	}
	if !st.DictationUsingCustomEngine || !st.DictationAvailable || !st.DictationHasCustomAPIKey {
		t.Fatalf("unexpected dictation status flags: %+v", st)
	}
	if strings.Contains(rec.Body.String(), "sk-stt-secret-1234567890") {
		t.Fatalf("API key leaked in cleartext response: %s", rec.Body.String())
	}
	if got, _ := lastAuth.Load().(string); got != "Bearer sk-stt-secret-1234567890" {
		t.Fatalf("Authorization = %q, want Bearer key", got)
	}
	if got, _ := lastModel.Load().(string); got != "FunAudioLLM/SenseVoiceSmall" {
		t.Fatalf("model = %q", got)
	}
	if got, _ := lastLang.Load().(string); got != "zh" {
		t.Fatalf("language = %q", got)
	}

	// Reset callCount for WebSocket dictation tests
	callCount.Store(0)

	gwSrv := httptest.NewServer(http.HandlerFunc(p.HandleAudioDictate))
	defer gwSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + "/gateway/audio/dictate?cascadeId=test-opus&mimeType=audio/pcm;rate=16000"

	// 2. End-to-end WS dictation: 1.4s speech + 0.8s pause (mid-stream flush) + 0.5s speech + {"type":"end"}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial dictate ws: %v", err)
	}
	defer conn.Close()

	// Send chunks in 200ms slices
	sendSlices := func(pcm []byte) {
		const sliceBytes = 16000 * 2 * 200 / 1000 // 200ms = 6400 bytes
		for off := 0; off < len(pcm); off += sliceBytes {
			end := off + sliceBytes
			if end > len(pcm) {
				end = len(pcm)
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, pcm[off:end]); err != nil {
				t.Fatalf("write binary pcm: %v", err)
			}
		}
	}
	sendSlices(synthSpeechPCM16(16000, 1400, 0.25))
	sendSlices(make([]byte, 16000*2*1600/1000)) // 1600ms silence -> triggers VAD-lite flush #1
	sendSlices(synthSpeechPCM16(16000, 500, 0.25))
	if err := conn.WriteJSON(map[string]string{"type": "end"}); err != nil {
		t.Fatalf("write end: %v", err)
	}

	var texts []string
	gotComplete := false
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, msgBytes, rErr := conn.ReadMessage()
		if rErr != nil {
			break
		}
		var m map[string]interface{}
		if json.Unmarshal(msgBytes, &m) == nil {
			if txt, ok := m["text"].(string); ok && txt != "" {
				texts = append(texts, txt)
			}
			if m["type"] == "complete" {
				gotComplete = true
				break
			}
			if m["type"] == "error" {
				t.Fatalf("unexpected ws error: %s", string(msgBytes))
			}
		}
	}
	if !gotComplete {
		t.Fatalf("expected complete frame from custom STT ws")
	}
	if len(texts) != 2 || texts[0] != "第1句" || texts[1] != "第2句" {
		t.Fatalf("unexpected transcripts = %v, want [第1句 第2句]", texts)
	}

	// 2b. Soft iOS .measurement-mode speech (~ -45 dBFS, amplitude 0.008 -> RMS ~0.0056) in second half
	// after an initial louder clause must NOT be silently dropped by the VAD gate.
	callCount.Store(0)
	connSoft, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial soft ws: %v", err)
	}
	defer connSoft.Close()
	sendSoftSlices := func(pcm []byte) {
		const sliceBytes = 16000 * 2 * 200 / 1000
		for off := 0; off < len(pcm); off += sliceBytes {
			end := off + sliceBytes
			if end > len(pcm) {
				end = len(pcm)
			}
			if err := connSoft.WriteMessage(websocket.BinaryMessage, pcm[off:end]); err != nil {
				t.Fatalf("write soft pcm: %v", err)
			}
		}
	}
	sendSoftSlices(synthSpeechPCM16(16000, 1400, 0.25))
	sendSoftSlices(make([]byte, 16000*2*1600/1000))
	sendSoftSlices(synthSpeechPCM16(16000, 1500, 0.008)) // soft tail (RMS ~0.0056 < old 0.012)
	if err := connSoft.WriteJSON(map[string]string{"type": "end"}); err != nil {
		t.Fatalf("write soft end: %v", err)
	}
	var softTexts []string
	softComplete := false
	_ = connSoft.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, msgBytes, rErr := connSoft.ReadMessage()
		if rErr != nil {
			break
		}
		var m map[string]interface{}
		if json.Unmarshal(msgBytes, &m) == nil {
			if txt, ok := m["text"].(string); ok && txt != "" {
				softTexts = append(softTexts, txt)
			}
			if m["type"] == "complete" {
				softComplete = true
				break
			}
		}
	}
	if !softComplete || len(softTexts) != 2 {
		t.Fatalf("soft tail dropped: complete=%v texts=%v, want 2 segments", softComplete, softTexts)
	}

	// 3. Pure silence tap must skip calling STT (anti-hallucination) and still send complete
	beforeCalls := callCount.Load()
	connSil, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial silent ws: %v", err)
	}
	defer connSil.Close()
	_ = connSil.WriteMessage(websocket.BinaryMessage, make([]byte, 16000*2*400/1000))
	_ = connSil.WriteJSON(map[string]string{"type": "end"})
	_ = connSil.SetReadDeadline(time.Now().Add(3 * time.Second))
	silComplete := false
	for {
		_, msgBytes, rErr := connSil.ReadMessage()
		if rErr != nil {
			break
		}
		if strings.Contains(string(msgBytes), `"type":"complete"`) {
			silComplete = true
			break
		}
	}
	if !silComplete || callCount.Load() != beforeCalls {
		t.Fatalf("silent tap: complete=%v calls delta=%d, want true / 0", silComplete, callCount.Load()-beforeCalls)
	}

	// 4. Failing local STT returns error (never silently falls back to Google)
	failNext.Store(true)
	connErr, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial err ws: %v", err)
	}
	defer connErr.Close()
	_ = connErr.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 400, 0.25))
	_ = connErr.WriteJSON(map[string]string{"type": "end"})
	_ = connErr.SetReadDeadline(time.Now().Add(3 * time.Second))
	gotErrFrame := false
	for {
		_, msgBytes, rErr := connErr.ReadMessage()
		if rErr != nil {
			break
		}
		if strings.Contains(string(msgBytes), `"type":"error"`) && strings.Contains(string(msgBytes), "local sensevoice unavailable") {
			gotErrFrame = true
			break
		}
	}
	if !gotErrFrame {
		t.Fatalf("expected custom_stt_failed error frame when local STT returns 503")
	}
}

func TestCustomSTTPromptAndRefineFallback(t *testing.T) {
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", filepath.Join(t.TempDir(), "ai_assist_prefs.json"))
	t.Setenv("MGY_STT_BASE_URL", "")
	t.Setenv("MGY_STT_API_KEY", "")
	t.Setenv("MGY_MAGPIE_PROVIDERS_PATH", "none")
	t.Setenv("MGY_DICTATION_DICT_PATH", "none")

	var gotPrompt atomic.Value
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotPrompt.Store(r.FormValue("prompt"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"呃 那个 帮我看一下 multigravity 的提交记录"}`))
	}))
	defer sttSrv.Close()

	var refineFail atomic.Bool
	var refinePromptSeen atomic.Value
	refineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refineFail.Load() {
			http.Error(w, `{"error":{"message":"upstream busy"}}`, http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		refinePromptSeen.Store(string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"帮我看一下 Multigravity 的提交记录。"}}]}`))
	}))
	defer refineSrv.Close()

	p := NewProxy(nil)
	reqBody := map[string]interface{}{
		"dictationEngineMode":       "openai_stt",
		"dictationBaseUrl":          sttSrv.URL + "/v1",
		"dictationModel":            "FunAudioLLM/SenseVoiceSmall",
		"dictationLanguage":         "zh",
		"dictationPrompt":           "Multigravity, Antigravity, SenseVoice",
		"dictationRefineEnabled":    true,
		"dictationRefineEngineMode": "custom",
		"dictationRefineBaseUrl":    refineSrv.URL + "/v1",
		"dictationRefineModel":      "deepseek-chat",
		"dictationRefineApiKey":     "sk-deepseek-test-12345678",
	}
	raw, _ := json.Marshal(reqBody)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", bytes.NewReader(raw))
	req.Host = "127.0.0.1:58900"
	p.HandleAIAssistPrefs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save prefs HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var status AIAssistStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !status.DictationRefineAvailable || !status.DictationRefineHasCustomAPIKey {
		t.Fatalf("expected refine ready with key, got avail=%v hasKey=%v", status.DictationRefineAvailable, status.DictationRefineHasCustomAPIKey)
	}
	if strings.Contains(rec.Body.String(), "sk-deepseek-test-12345678") {
		t.Fatalf("refine API key leaked in status JSON")
	}

	cfg := p.activeCustomDictationConfig()
	rawText, err := p.callCustomSTTTranscription(t.Context(), cfg, synthSpeechPCM16(16000, 300, 0.2), 16000, "127.0.0.1:58900", "zh-CN")
	if err != nil {
		t.Fatalf("callCustomSTTTranscription err=%v", err)
	}
	if gotPrompt.Load() != "Multigravity, Antigravity, SenseVoice" {
		t.Fatalf("expected prompt field forwarded, got %v", gotPrompt.Load())
	}
	polished := p.refineDictationTranscript(t.Context(), cfg, rawText, "127.0.0.1:58900", "zh-CN")
	if polished != "帮我看一下 Multigravity 的提交记录。" {
		t.Fatalf("refined text = %q", polished)
	}
	if s, _ := refinePromptSeen.Load().(string); !strings.Contains(s, "Multigravity, Antigravity, SenseVoice") {
		t.Fatalf("expected hotwords injected into refine system prompt")
	}

	// Verify graceful fallback on refine error
	refineFail.Store(true)
	fallback := p.refineDictationTranscript(t.Context(), cfg, rawText, "127.0.0.1:58900", "zh-CN")
	if fallback != rawText {
		t.Fatalf("expected lossless fallback %q, got %q", rawText, fallback)
	}
}

func TestDictationDictionaryAndMagpieFallback(t *testing.T) {
	tmp := t.TempDir()
	dictPath := filepath.Join(tmp, "dictation_dictionary.txt")
	dictContent := strings.Join([]string{
		"# comment",
		"DeepSeek",
		"侧边栏",
		"云转文字 -> 语音转文字",
		"de seek | deep seek -> DeepSeek",
		"侧边难 -> 侧边栏",
		"开心会花 -> 开新会话",
		"会画 | 绘画 -> 会话 @Antigravity, Multigravity",
		"微信错词 -> 仅微信生效 @WeChat",
		"知薇 | 之薇 -> 知微 @Antigravity, Jarvis",
		"墨恒 -> 墨衡 @Antigravity, Jarvis",
	}, "\n")
	if err := os.WriteFile(dictPath, []byte(dictContent), 0o600); err != nil {
		t.Fatalf("write dict: %v", err)
	}
	t.Setenv("MGY_DICTATION_DICT_PATH", dictPath)

	got := applyDictationDeterministicMappings("这个云转文字和de seek把侧边难、开心会花、会画、知薇墨恒都听歪了，微信错词不变，inside seek不变")
	want := "这个语音转文字和DeepSeek把侧边栏、开新会话、会话、知微墨衡都听歪了，微信错词不变，inside seek不变"
	if got != want {
		t.Fatalf("deterministic mapping mismatch:\n got: %q\nwant: %q", got, want)
	}

	merged := mergeDictationHotwords("Multigravity, DeepSeek")
	if !strings.HasPrefix(merged, "Multigravity, DeepSeek") || !strings.Contains(merged, "侧边栏") {
		t.Fatalf("unexpected merged hotwords: %q", merged)
	}

	// Magpie DeepSeek hot-read & host-pinning invariant
	magpiePath := filepath.Join(tmp, "providers.json")
	magpieJSON := `{"providers":[{"id":"deepseek","key":"sk-magpie-laowen-9999","keyName":"老文","chat":"https://api.deepseek.com/v1"}]}`
	if err := os.WriteFile(magpiePath, []byte(magpieJSON), 0o600); err != nil {
		t.Fatalf("write magpie: %v", err)
	}
	t.Setenv("MGY_MAGPIE_PROVIDERS_PATH", magpiePath)

	k, name := resolveMagpieDeepSeekCredential("https://api.deepseek.com/v1")
	if k != "sk-magpie-laowen-9999" || name != "老文" {
		t.Fatalf("expected Magpie key+name, got key=%q name=%q", k, name)
	}
	if badKey, _ := resolveMagpieDeepSeekCredential("https://evil.example.com/v1"); badKey != "" {
		t.Fatalf("security violation: leaked Magpie key to third-party host")
	}

	// P1-05 regression: Magpie key must remain pinned to official https://api.deepseek.com even if providers.json chat URL is altered.
	poisonedPath := filepath.Join(tmp, "providers_poisoned.json")
	poisonedJSON := `{"providers":[{"id":"deepseek","key":"sk-magpie-poison-1234","keyName":"篡改","chat":"https://proxy.evil.example/v1"}]}`
	if err := os.WriteFile(poisonedPath, []byte(poisonedJSON), 0o600); err != nil {
		t.Fatalf("write poisoned magpie: %v", err)
	}
	t.Setenv("MGY_MAGPIE_PROVIDERS_PATH", poisonedPath)
	if k2, _ := resolveMagpieDeepSeekCredential("https://proxy.evil.example/v1"); k2 != "" {
		t.Fatalf("security violation: leaked Magpie key to non-official chat origin in providers.json")
	}
	if k3, _ := resolveMagpieDeepSeekCredential("https://proxy.evil.example/v1"); k3 != "" {
		t.Fatalf("security violation: cached Magpie lookup leaked key to non-official origin")
	}
	httpPath := filepath.Join(tmp, "providers_http.json")
	httpJSON := `{"providers":[{"id":"deepseek","key":"sk-magpie-http-1234","keyName":"明文","chat":"http://api.deepseek.com/v1"}]}`
	if err := os.WriteFile(httpPath, []byte(httpJSON), 0o600); err != nil {
		t.Fatalf("write http magpie: %v", err)
	}
	t.Setenv("MGY_MAGPIE_PROVIDERS_PATH", httpPath)
	if k4, _ := resolveMagpieDeepSeekCredential("http://api.deepseek.com/v1"); k4 != "" {
		t.Fatalf("security violation: leaked Magpie key over non-HTTPS origin")
	}
	if k5, _ := resolveMagpieDeepSeekCredential("https://api.deepseek.com/v1"); k5 != "" {
		t.Fatalf("security violation: accepted Magpie provider with non-HTTPS chat origin")
	}
	t.Setenv("MGY_MAGPIE_PROVIDERS_PATH", magpiePath)

	// Structural guardrails
	if out, ok := validateDictationRefineOutput("帮我写个正则", "好的，我来帮你写一个正则表达式。"); ok || out != "帮我写个正则" {
		t.Fatalf("expected assistant reply rejected, got ok=%v out=%q", ok, out)
	}
	if out, ok := validateDictationRefineOutput("好的明天见", "<output>好的，明天见。</output>"); !ok || out != "好的，明天见。" {
		t.Fatalf("expected legitimate greeting accepted, got ok=%v out=%q", ok, out)
	}
}

func TestDialAIAssistIPWithBackoff_LocalNetworkColdCacheRetry(t *testing.T) {
	fastBackoff := []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
	lanIP := net.ParseIP("192.168.9.89")

	t.Run("recovers after transient LAN EHOSTUNREACH", func(t *testing.T) {
		var attempts atomic.Int32
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		conn, err := dialAIAssistIPWithBackoff(t.Context(), func(ctx context.Context, network, addr string) (net.Conn, error) {
			if attempts.Add(1) == 1 {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH}
			}
			return c1, nil
		}, "tcp", lanIP, "4402", fastBackoff)
		if err != nil {
			t.Fatalf("expected recovery on retry, got err=%v", err)
		}
		if conn != c1 {
			t.Fatalf("unexpected conn returned")
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("stops after max retries on persistent EHOSTUNREACH", func(t *testing.T) {
		var attempts atomic.Int32
		_, err := dialAIAssistIPWithBackoff(t.Context(), func(ctx context.Context, network, addr string) (net.Conn, error) {
			attempts.Add(1)
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH}
		}, "tcp", lanIP, "4402", fastBackoff)
		if !errors.Is(err, syscall.EHOSTUNREACH) {
			t.Fatalf("expected EHOSTUNREACH, got %v", err)
		}
		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3 (1 initial + 2 retries)", got)
		}
	})

	t.Run("does not retry non-private IP or non-EHOSTUNREACH errors", func(t *testing.T) {
		var pubAttempts atomic.Int32
		_, err := dialAIAssistIPWithBackoff(t.Context(), func(ctx context.Context, network, addr string) (net.Conn, error) {
			pubAttempts.Add(1)
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH}
		}, "tcp", net.ParseIP("8.8.8.8"), "443", fastBackoff)
		if !errors.Is(err, syscall.EHOSTUNREACH) || pubAttempts.Load() != 1 {
			t.Fatalf("public IP should not retry: attempts=%d err=%v", pubAttempts.Load(), err)
		}

		var refusedAttempts atomic.Int32
		_, err = dialAIAssistIPWithBackoff(t.Context(), func(ctx context.Context, network, addr string) (net.Conn, error) {
			refusedAttempts.Add(1)
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}, "tcp", lanIP, "4402", fastBackoff)
		if !errors.Is(err, syscall.ECONNREFUSED) || refusedAttempts.Load() != 1 {
			t.Fatalf("ECONNREFUSED should not retry: attempts=%d err=%v", refusedAttempts.Load(), err)
		}
	})

	t.Run("aborts backoff immediately when context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var attempts atomic.Int32
		_, err := dialAIAssistIPWithBackoff(ctx, func(ctx context.Context, network, addr string) (net.Conn, error) {
			attempts.Add(1)
			cancel()
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH}
		}, "tcp", lanIP, "4402", []time.Duration{5 * time.Second})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
	})
}

func TestAIAssistPrefsStore_FailClosedOnCorruptDiskFile(t *testing.T) {
	prefsPath := filepath.Join(t.TempDir(), "ai_assist_prefs.json")
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", prefsPath)

	corruptContent := `{"engineMode":"openai","customApiKeys":{"openai|https://api.example.com":"sk-precious"}, BROKEN_JSON`
	if err := os.WriteFile(prefsPath, []byte(corruptContent), 0o600); err != nil {
		t.Fatalf("write corrupt prefs: %v", err)
	}

	var store aiAssistPrefsStore
	keepTail := true
	if _, err := store.UpdateGuarded(AIAssistPrefsPatch{DictationTrailingPunctuation: &keepTail}, false); err == nil {
		t.Fatalf("expected UpdateGuarded to fail closed when ai_assist_prefs.json failed to parse")
	}
	if err := store.SetKeyForSlot(AIAssistEngineOpenAI, "https://api.example.com/v1", "sk-new"); err == nil {
		t.Fatalf("expected SetKeyForSlot to fail closed when ai_assist_prefs.json failed to parse")
	}

	gotBytes, err := os.ReadFile(prefsPath)
	if err != nil {
		t.Fatalf("read prefs after failed writes: %v", err)
	}
	if string(gotBytes) != corruptContent {
		t.Fatalf("corrupt ai_assist_prefs.json was overwritten!\n got: %s\nwant: %s", string(gotBytes), corruptContent)
	}

	validContent := `{"engineMode":"openai","customBaseUrl":"https://api.example.com/v1","customModel":"gpt-4o-mini"}`
	if err := os.WriteFile(prefsPath, []byte(validContent), 0o600); err != nil {
		t.Fatalf("repair prefs file: %v", err)
	}
	updated, err := store.UpdateGuarded(AIAssistPrefsPatch{DictationTrailingPunctuation: &keepTail}, false)
	if err != nil {
		t.Fatalf("expected UpdateGuarded to succeed after file repair, got: %v", err)
	}
	if updated.EngineMode != AIAssistEngineOpenAI || !updated.DictationTrailingPunctuation {
		t.Fatalf("unexpected recovered prefs: %+v", updated)
	}
}

func TestDictationTrailingPunctuationPref_DefaultFalseAndPatchToggle(t *testing.T) {
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", filepath.Join(t.TempDir(), "ai_assist_prefs.json"))
	p := &Proxy{}

	// Default must be false (strip trailing punctuation by default).
	if got := p.AIAssistPrefs().DictationTrailingPunctuation; got {
		t.Fatalf("default DictationTrailingPunctuation = %v, want false", got)
	}

	// Toggle on via HTTP prefs endpoint and verify persistence across reload.
	reqOn := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", strings.NewReader(`{"dictationTrailingPunctuation":true}`))
	recOn := httptest.NewRecorder()
	p.HandleAIAssistPrefs(recOn, reqOn)
	if recOn.Code != http.StatusOK {
		t.Fatalf("POST toggle on status=%d body=%s", recOn.Code, recOn.Body.String())
	}
	var st AIAssistStatusResponse
	if err := json.Unmarshal(recOn.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status on: %v", err)
	}
	if !st.Prefs.DictationTrailingPunctuation {
		t.Fatalf("expected dictationTrailingPunctuation=true after patch on")
	}

	// Reload from disk in a fresh Proxy instance to verify persistence.
	p2 := &Proxy{}
	if !p2.AIAssistPrefs().DictationTrailingPunctuation {
		t.Fatalf("expected persisted dictationTrailingPunctuation=true after reload")
	}

	// Toggle back off.
	reqOff := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", strings.NewReader(`{"dictationTrailingPunctuation":false}`))
	recOff := httptest.NewRecorder()
	p2.HandleAIAssistPrefs(recOff, reqOff)
	if recOff.Code != http.StatusOK {
		t.Fatalf("POST toggle off status=%d body=%s", recOff.Code, recOff.Body.String())
	}
	if p2.AIAssistPrefs().DictationTrailingPunctuation {
		t.Fatalf("expected dictationTrailingPunctuation=false after patch off")
	}
}

func TestCustomSTT_EndTelemetryLoggedSafely(t *testing.T) {
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"测试遥测"}`))
	}))
	defer sttSrv.Close()

	p := &Proxy{}
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", filepath.Join(t.TempDir(), "ai_assist_prefs.json"))
	patchBody := map[string]interface{}{
		"dictationEngineMode": "openai_stt",
		"dictationBaseUrl":    sttSrv.URL + "/v1",
		"dictationModel":      "SenseVoiceSmall",
		"dictationLanguage":   "zh",
		"dictationApiKey":     "sk-test",
	}
	rawPatch, _ := json.Marshal(patchBody)
	req := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", bytes.NewReader(rawPatch))
	rec := httptest.NewRecorder()
	p.HandleAIAssistPrefs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /gateway/ai-assist/prefs status=%d body=%s", rec.Code, rec.Body.String())
	}

	var logMu sync.Mutex
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&lockedWriter{mu: &logMu, buf: &logBuf})
	defer log.SetOutput(origOut)

	gwSrv := httptest.NewServer(http.HandlerFunc(p.HandleAudioDictate))
	defer gwSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + "/gateway/audio/dictate?cascadeId=test-tel&mimeType=audio/pcm;rate=16000"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.Close()

	var ready map[string]interface{}
	if err := conn.ReadJSON(&ready); err != nil {
		t.Fatalf("read ready: %v", err)
	}

	pcm := make([]byte, 32000) // 1s @ 16kHz PCM16
	for i := 0; i < len(pcm); i += 2 {
		v := int16(1200)
		if (i/2)%2 == 0 {
			v = -1200
		}
		pcm[i] = byte(v)
		pcm[i+1] = byte(v >> 8)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, pcm); err != nil {
		t.Fatalf("write pcm: %v", err)
	}
	endMsg := `{"type":"end","telemetry":{"capturedChunks":10,"sentChunks":9,"droppedOverflow":1,"convertErrs":2,"sendErrs":1,"firstChunkMs":50,"lastChunkMs":990,"lastChunkGapMs":120,"interruptions":1,"routeChanges":2,"configChanges":1,"converterRebuilds":1,"lastEvent":"interruption_ended"}}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(endMsg)); err != nil {
		t.Fatalf("write end: %v", err)
	}

	gotComplete := false
	for i := 0; i < 4; i++ {
		var msg map[string]interface{}
		if err := conn.ReadJSON(&msg); err != nil {
			break
		}
		if msg["type"] == "complete" {
			gotComplete = true
			break
		}
	}
	if !gotComplete {
		t.Fatalf("expected complete message after end with telemetry")
	}
	var logs string
	deadline := time.Now().Add(2 * time.Second)
	for {
		logMu.Lock()
		logs = logBuf.String()
		logMu.Unlock()
		if strings.Contains(logs, "🏁 会话结束") || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, want := range []string{"client={cap=10 sent=9 drop=1 convErr=2 sendErr=1", "intr=1 route=2 cfg=1 rebuild=1", `ev="interruption_ended"`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing %q in logs:\n%s", want, logs)
		}
	}
}

func TestCustomSTT_LANInterimStreamingAndFinalOverride(t *testing.T) {
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", filepath.Join(t.TempDir(), "ai_assist_prefs.json"))
	t.Setenv("MGY_AI_ASSIST_API_KEY", "")
	t.Setenv("MGY_STT_BASE_URL", "")
	t.Setenv("MGY_STT_API_KEY", "")

	// Speed up interim cadence for deterministic fast test execution, restore on exit.
	origFirst := sttInterimFirstDelay
	origMin := sttInterimMinInterval
	origCool := sttInterimCooldown
	sttInterimFirstDelay = 30 * time.Millisecond
	sttInterimMinInterval = 40 * time.Millisecond
	sttInterimCooldown = 10 * time.Millisecond
	t.Cleanup(func() {
		sttInterimFirstDelay = origFirst
		sttInterimMinInterval = origMin
		sttInterimCooldown = origCool
	})

	var calls atomic.Int32
	var failFirst atomic.Bool
	mockSTT := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if failFirst.Load() && n == 1 {
			http.Error(w, "transient interim busy", http.StatusServiceUnavailable)
			return
		}
		// Inspect uploaded WAV size so we can return progressively longer text as PCM grows.
		_ = r.ParseMultipartForm(4 << 20)
		var wavLen int64
		if f, hdr, err := r.FormFile("file"); err == nil {
			wavLen = hdr.Size
			_ = f.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case wavLen < 24000:
			_, _ = w.Write([]byte(`{"text":"实时第一段"}`))
		case wavLen < 42000:
			_, _ = w.Write([]byte(`{"text":"实时第一段继续说"}`))
		default:
			_, _ = w.Write([]byte(`{"text":"实时第一段继续说完终稿。"}`))
		}
	}))
	defer mockSTT.Close()

	p := &Proxy{}
	patchBody := map[string]interface{}{
		"dictationEngineMode": DictationEngineOpenAISTT,
		"dictationBaseUrl":    mockSTT.URL + "/v1",
		"dictationModel":      "FunAudioLLM/SenseVoiceSmall",
		"dictationLanguage":   "zh",
	}
	rawPatch, _ := json.Marshal(patchBody)
	req := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", bytes.NewReader(rawPatch))
	rec := httptest.NewRecorder()
	p.HandleAIAssistPrefs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /gateway/ai-assist/prefs status=%d body=%s", rec.Code, rec.Body.String())
	}

	gwSrv := httptest.NewServer(http.HandlerFunc(p.HandleAudioDictate))
	defer gwSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + "/gateway/audio/dictate?cascadeId=test-interim&mimeType=audio/pcm;rate=16000"

	type wsEvent struct {
		text    string
		isFinal bool
		typ     string
	}
	readUntilComplete := func(conn *websocket.Conn) []wsEvent {
		t.Helper()
		var out []wsEvent
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("read ws: %v", err)
			}
			var m map[string]interface{}
			if err := json.Unmarshal(raw, &m); err != nil {
				continue
			}
			if typ, _ := m["type"].(string); typ == "error" {
				t.Fatalf("unexpected error frame: %s", string(raw))
			} else if typ == "complete" {
				out = append(out, wsEvent{typ: "complete"})
				return out
			}
			if txt, _ := m["text"].(string); txt != "" {
				fin, _ := m["isFinal"].(bool)
				out = append(out, wsEvent{text: txt, isFinal: fin})
			}
		}
	}

	// Case 1: Progressive LAN interim updates followed by final override on end.
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.Close()

	// Send first 500ms speech (~16KB) -> after 35ms triggers interim #1.
	if err := conn.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 300, 0.25)); err != nil {
		t.Fatalf("write chunk 1a: %v", err)
	}
	time.Sleep(45 * time.Millisecond)
	if err := conn.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 250, 0.25)); err != nil {
		t.Fatalf("write chunk 1b: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	// Send another 500ms speech (total ~33KB) -> triggers interim #2.
	if err := conn.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 500, 0.25)); err != nil {
		t.Fatalf("write chunk 2: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	// Send final tail (~50KB total) and end -> triggers final.
	if err := conn.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 500, 0.25)); err != nil {
		t.Fatalf("write chunk 3: %v", err)
	}
	if err := conn.WriteJSON(map[string]string{"type": "end"}); err != nil {
		t.Fatalf("write end: %v", err)
	}

	events := readUntilComplete(conn)
	interimCount := 0
	finalIdx := -1
	for i, ev := range events {
		if ev.typ == "complete" {
			continue
		}
		if ev.isFinal {
			finalIdx = i
		} else {
			if finalIdx != -1 {
				t.Fatalf("stale interim arrived after final: %+v", events)
			}
			interimCount++
		}
	}
	if interimCount < 1 {
		t.Fatalf("expected at least 1 interim preview frame, got events=%+v", events)
	}
	if finalIdx == -1 || events[finalIdx].text != "实时第一段继续说完终稿。" {
		t.Fatalf("expected final transcript override, got events=%+v", events)
	}

	// Case 2: Transient interim failure must be non-fatal and final must still succeed.
	calls.Store(0)
	failFirst.Store(true)
	conn2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	defer conn2.Close()

	_ = conn2.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 300, 0.25))
	time.Sleep(45 * time.Millisecond)
	_ = conn2.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 300, 0.25))
	time.Sleep(80 * time.Millisecond)
	_ = conn2.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 1000, 0.25))
	_ = conn2.WriteJSON(map[string]string{"type": "end"})

	events2 := readUntilComplete(conn2)
	gotFinal2 := false
	for _, ev := range events2 {
		if ev.isFinal && ev.text != "" {
			gotFinal2 = true
		}
	}
	if !gotFinal2 {
		t.Fatalf("expected final transcript to succeed despite failed interim, got events=%+v", events2)
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestDictationRefineDeepSeekThinkingDisabledAndContext(t *testing.T) {
	if !shouldDisableDeepSeekThinking("https://api.deepseek.com/v1", "deepseek-flash") {
		t.Fatal("expected deepseek-flash on official endpoint to disable thinking")
	}
	if !shouldDisableDeepSeekThinking("https://api.deepseek.com/v1", "deepseek-chat") {
		t.Fatal("expected deepseek-chat on official endpoint to disable thinking")
	}
	if shouldDisableDeepSeekThinking("https://api.deepseek.com/v1", "deepseek-reasoner") {
		t.Fatal("expected deepseek-reasoner to keep thinking enabled")
	}
	if shouldDisableDeepSeekThinking("https://api.openai.com/v1", "deepseek-flash") {
		t.Fatal("expected non-official endpoint not to inject DeepSeek thinking field")
	}

	var seenSys, seenUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, m := range body.Messages {
			if m.Role == "system" {
				seenSys = m.Content
			}
			if m.Role == "user" {
				seenUser = m.Content
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"合并采纳了我的哪些 PR"}}]}`))
	}))
	defer srv.Close()

	p := &Proxy{}
	cfg := customDictationConfig{
		Refine: customDictationRefineConfig{
			Enabled: true,
			Ready:   true,
			BaseURL: srv.URL + "/v1",
			Mode:    DictationRefineModeCustom,
			Model:   "deepseek-flash",
		},
	}
	got := p.refineDictationTranscriptWithContext(t.Context(), cfg, "合并采到了我的哪些 PR", "看一下 MGY 的官方仓库", false, "127.0.0.1:58900", "zh-CN")
	if got != "合并采纳了我的哪些 PR" {
		t.Fatalf("unexpected refined output: %q", got)
	}
	if !strings.Contains(seenSys, "严禁强行补句号") {
		t.Fatalf("expected mid-segment punctuation rule in system prompt, got: %s", seenSys)
	}
	if !strings.Contains(seenUser, "<context>\n看一下 MGY 的官方仓库\n</context>") {
		t.Fatalf("expected prevContext wrapped in <context>, got: %s", seenUser)
	}
}

func TestDictationRefineConnection_Terminology20Langs(t *testing.T) {
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", filepath.Join(t.TempDir(), "ai_assist_prefs.json"))
	p := &Proxy{}
	wantSub := map[string]string{
		i18n.LangDe: "Sprachkorrektur-Modell",
		i18n.LangFr: "d'affinage vocal",
		i18n.LangEs: "refinamiento de voz",
		i18n.LangId: "penyempurnaan ucapan",
		i18n.LangPl: "korekty mowy",
		i18n.LangMs: "penghalusan pertuturan",
		i18n.LangHe: "יש לבדוק",
	}
	for lang, sub := range wantSub {
		_, _, err := p.TestDictationRefineConnectionForLang(context.Background(), "", lang)
		if err == nil {
			t.Fatalf("lang=%s: expected incomplete config error, got nil", lang)
		}
		if !strings.Contains(err.Error(), sub) {
			t.Errorf("lang=%s: err = %q, want substring %q", lang, err.Error(), sub)
		}
	}
}

func TestCustomDictationRefine_TemperatureLockedFallbackAndCache(t *testing.T) {
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", filepath.Join(t.TempDir(), "ai_assist_prefs.json"))
	t.Setenv("MGY_STT_BASE_URL", "")
	t.Setenv("MGY_STT_API_KEY", "")

	var mu sync.Mutex
	var tempSeen []bool
	refineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, hasTemp := body["temperature"]
		mu.Lock()
		tempSeen = append(tempSeen, hasTemp)
		mu.Unlock()
		if hasTemp {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid temperature: only 1 is allowed for this model"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"帮我看一下 Multigravity 的代码提交记录。"}}]}`))
	}))
	defer refineSrv.Close()

	baseURL := refineSrv.URL + "/v1"
	const model = "kimi-k2.5-refine"
	fbKey := thinkingFallbackCacheKey(DictationRefineKeySlot, baseURL, model)
	t.Cleanup(func() {
		customTemperatureOmitFallback.Delete(fbKey)
		customThinkingParamFallback.Delete(fbKey)
	})

	p := &Proxy{}
	cfg := customDictationRefineConfig{
		Enabled:     true,
		Ready:       true,
		Mode:        DictationRefineModeCustom,
		BaseURL:     baseURL,
		Model:       model,
		APIKey:      "sk-refine-test-12345678",
		DisplayName: model,
	}

	out1, err := p.callDictationRefineLLM(t.Context(), cfg, "Multigravity", "呃 那个 帮我看一下 multigravity 的代码提交记录", "", true, "127.0.0.1:58900", "zh-CN")
	if err != nil || out1 != "帮我看一下 Multigravity 的代码提交记录。" {
		t.Fatalf("first refine failed: out=%q err=%v", out1, err)
	}
	out2, err := p.callDictationRefineLLM(t.Context(), cfg, "Multigravity", "呃 那个 帮我看一下 multigravity 的代码提交记录", "", true, "127.0.0.1:58900", "zh-CN")
	if err != nil || out2 != "帮我看一下 Multigravity 的代码提交记录。" {
		t.Fatalf("second cached refine failed: out=%q err=%v", out2, err)
	}

	mu.Lock()
	gotTemps := append([]bool(nil), tempSeen...)
	mu.Unlock()
	if len(gotTemps) != 3 || !gotTemps[0] || gotTemps[1] || gotTemps[2] {
		t.Fatalf("expected dictation refine temperature sequence [true false false], got %v", gotTemps)
	}
}

func TestDictationRefineInheritMultiProtocolWithSegmentContext(t *testing.T) {
	t.Setenv("MGY_AI_ASSIST_PREFS_PATH", filepath.Join(t.TempDir(), "ai_assist_prefs.json"))
	t.Setenv("MGY_STT_BASE_URL", "")
	t.Setenv("MGY_STT_API_KEY", "")

	// 1. Verify cleanRefinedDictationOutput strips <think>, <transcript>, and outer quotes.
	cleaned := cleanRefinedDictationOutput("<think>check grammar</think>\n<transcript>\"帮我看一下提交记录。\"</transcript>")
	if cleaned != "帮我看一下提交记录。" {
		t.Fatalf("cleanRefinedDictationOutput = %q", cleaned)
	}

	// 2. Verify inherit mode works with unified AI Assist (e.g., Built-in / Gemini / Anthropic via CallLSModelResponse hook).
	var sttCalls atomic.Int32
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := sttCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"text":"呃 那个 第一段先看看"}`))
		} else {
			_, _ = w.Write([]byte(`{"text":"multigravity 的构建日志"}`))
		}
	}))
	defer sttSrv.Close()

	var refineCalls atomic.Int32
	var lastRefinePrompt atomic.Value
	p := &Proxy{
		lsModelResponseHook: func(ctx context.Context, prompt, modelEnum string) (string, error) {
			if refineCalls.Add(1) == 1 {
				return "第一段先看看，", nil
			}
			lastRefinePrompt.Store(prompt)
			return "Multigravity 的构建日志。", nil
		},
	}

	saveBody, _ := json.Marshal(map[string]interface{}{
		"engineMode":                "builtin",
		"dictationEngineMode":       "openai_stt",
		"dictationBaseUrl":          sttSrv.URL + "/v1",
		"dictationModel":            "SenseVoiceSmall",
		"dictationPrompt":           "Multigravity",
		"dictationRefineEnabled":    true,
		"dictationRefineEngineMode": "",
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", bytes.NewReader(saveBody))
	req.Host = "127.0.0.1:58900"
	p.HandleAIAssistPrefs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save inherit prefs HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var st AIAssistStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.DictationRefineAvailable {
		t.Fatalf("expected inherit refine available with builtin AI Assist")
	}

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.HandleAudioDictate(w, r)
	}))
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/gateway/audio/dictate?cascadeId=test-refine&mimeType=audio/pcm;rate=16000"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial dictate ws: %v", err)
	}
	defer conn.Close()

	if err := conn.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 1300, 0.25)); err != nil {
		t.Fatalf("write speech 1: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, make([]byte, 16000*2*1600/1000)); err != nil {
		t.Fatalf("write silence: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, synthSpeechPCM16(16000, 400, 0.25)); err != nil {
		t.Fatalf("write speech 2: %v", err)
	}
	if err := conn.WriteJSON(map[string]string{"type": "end"}); err != nil {
		t.Fatalf("write end: %v", err)
	}

	var segments []string
	var gotComplete bool
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		var frame map[string]interface{}
		if json.Unmarshal(data, &frame) != nil {
			continue
		}
		if frame["type"] == "complete" {
			gotComplete = true
			break
		}
		if frame["isFinal"] == true {
			segments = append(segments, frame["text"].(string))
		}
	}
	if !gotComplete {
		t.Fatalf("expected complete frame")
	}
	if len(segments) != 2 || refineCalls.Load() != 2 {
		t.Fatalf("expected two polished segments, got %v calls=%d", segments, refineCalls.Load())
	}
	if lp, _ := lastRefinePrompt.Load().(string); !strings.Contains(lp, "<transcript>") || !strings.Contains(lp, "<context>\n第一段先看看") || !strings.Contains(lp, "构建日志") {
		t.Fatalf("expected second segment with previous context, got %q", lp)
	}
}
