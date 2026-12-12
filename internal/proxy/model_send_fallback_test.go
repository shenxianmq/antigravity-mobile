package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"antigravity-mobile/internal/testutil"
)

func seedLiveModelsForSendTest(t *testing.T, raw map[string]upstreamModel, curated []string, defaultID string, roles *orchestratorRoles) {
	t.Helper()
	options, byID, byEnum := buildModelTables(raw, curated)
	rawOptions := append([]ModelOption(nil), options...)
	var orchSpecs map[string]orchestratorSpec
	var orchByPlannerEnum map[string]string
	var execOptions []ModelOption
	if roles != nil && roles.Enabled {
		execOptions = collectAllOrchestratorExecutorOptions(rawOptions, byID, roles)
		options, orchSpecs, orchByPlannerEnum = expandOrchestratorOptions(options, byID, roles, "")
	}
	gen := liveModels.currentGen()
	liveModels.setWithOrchestratorMetaIfGen(gen, options, rawOptions, byID, byEnum, defaultID, orchSpecs, orchByPlannerEnum, roles, execOptions, "")
	internalByID, unavailableIDs := buildAuxiliaryModelTables(raw)
	liveModels.setAuxiliaryTablesIfGen(gen, internalByID, unavailableIDs)
}

func TestResolveSendableModel_ColdStartPassthrough(t *testing.T) {
	resetLiveModels(t)

	for _, tc := range []struct {
		req      string
		wantEnum string
	}{
		{"gemini-4-neon-xhigh", "MODEL_PLACEHOLDER_M535"},
		{"MODEL_PLACEHOLDER_M535", "MODEL_PLACEHOLDER_M535"},
		{"gemini-pro-orchestrator-neon-xhigh", "MODEL_PLACEHOLDER_M535"},
	} {
		got := liveModels.resolveSendableModel(tc.req)
		if got.Downgraded {
			t.Errorf("cold start (%q) unexpectedly downgraded: %+v", tc.req, got)
		}
		if got.Enum != tc.wantEnum {
			t.Errorf("cold start (%q) enum = %q, want %q", tc.req, got.Enum, tc.wantEnum)
		}
	}
	if def := liveModels.defaultSendableModelID("gemini-3.8-flash-high"); def != "gemini-3.8-flash-high" {
		t.Errorf("cold start default = %q, want gemini-3.8-flash-high", def)
	}
}

func TestResolveSendableModel_M535DowngradesToSameFamilyHigh(t *testing.T) {
	resetLiveModels(t)
	g := "MODEL_PROVIDER_GOOGLE"
	a := "MODEL_PROVIDER_ANTHROPIC"
	seedLiveModelsForSendTest(t, map[string]upstreamModel{
		"gemini-4-neon-high":   {DisplayName: "Gemini 4 Neon (High)", Model: "MODEL_PLACEHOLDER_M532", ModelProvider: g, Recommended: true},
		"gemini-4-neon-medium": {DisplayName: "Gemini 4 Neon (Medium)", Model: "MODEL_PLACEHOLDER_M533", ModelProvider: g, Recommended: true},
		"claude-opus-5-5-high": {DisplayName: "Claude Opus 5.5 (High)", Model: "MODEL_PLACEHOLDER_M402", ModelProvider: a, Recommended: true},
	}, []string{"gemini-4-neon-high", "gemini-4-neon-medium", "claude-opus-5-5-high"}, "gemini-4-neon-high", nil)

	for _, req := range []string{"gemini-4-neon-xhigh", "MODEL_PLACEHOLDER_M535"} {
		got := liveModels.resolveSendableModel(req)
		if !got.Downgraded || got.Reason != "not_in_live_models" {
			t.Errorf("resolveSendableModel(%q) = %+v, want Downgraded=true reason=not_in_live_models", req, got)
		}
		if got.Enum != "MODEL_PLACEHOLDER_M532" || got.CanonicalName != "gemini-4-neon-high" {
			t.Errorf("resolveSendableModel(%q) = (%q, %q), want (MODEL_PLACEHOLDER_M532, gemini-4-neon-high)", req, got.Enum, got.CanonicalName)
		}
	}

	// Already-available model stays untouched.
	ok := liveModels.resolveSendableModel("gemini-4-neon-medium")
	if ok.Downgraded || ok.Enum != "MODEL_PLACEHOLDER_M533" {
		t.Errorf("valid model unexpectedly altered: %+v", ok)
	}
}

func TestResolveSendableModel_OlderDesktopFallsBackWithinSameProvider(t *testing.T) {
	resetLiveModels(t)
	g := "MODEL_PROVIDER_GOOGLE"
	a := "MODEL_PROVIDER_ANTHROPIC"
	seedLiveModelsForSendTest(t, map[string]upstreamModel{
		"gemini-4-carbon-high":  {DisplayName: "Gemini 4 Carbon (High)", Model: "MODEL_PLACEHOLDER_M427", ModelProvider: g, Recommended: true},
		"gemini-3.8-flash-high": {DisplayName: "Gemini 3.8 Flash (High)", Model: "MODEL_PLACEHOLDER_M318", ModelProvider: g, Recommended: true, TagTitle: "Leaving Soon"},
		"claude-sonnet-4-6":     {DisplayName: "Claude Sonnet 4.6 (Thinking)", Model: "MODEL_PLACEHOLDER_M35", ModelProvider: a, Recommended: true},
	}, []string{"gemini-4-carbon-high", "gemini-3.8-flash-high", "claude-sonnet-4-6"}, "gemini-4-carbon-high", nil)

	// Missing Neon family stays inside Gemini provider -> picks Carbon High.
	gotG := liveModels.resolveSendableModel("MODEL_PLACEHOLDER_M535")
	if !gotG.Downgraded || gotG.Enum != "MODEL_PLACEHOLDER_M427" || gotG.CanonicalName != "gemini-4-carbon-high" {
		t.Errorf("missing Gemini family fallback = %+v, want gemini-4-carbon-high (M427)", gotG)
	}

	// Missing Claude Opus 5.5 stays inside Claude provider -> picks Claude Sonnet 4.6.
	gotC := liveModels.resolveSendableModel("claude-opus-5-5-high")
	if !gotC.Downgraded || gotC.Enum != "MODEL_PLACEHOLDER_M35" || gotC.CanonicalName != "claude-sonnet-4-6" {
		t.Errorf("missing Claude family fallback = %+v, want claude-sonnet-4-6 (M35)", gotC)
	}

	// Leaving Soon model remains sendable without downgrade.
	gotLS := liveModels.resolveSendableModel("gemini-3.8-flash-high")
	if gotLS.Downgraded || gotLS.Enum != "MODEL_PLACEHOLDER_M318" {
		t.Errorf("Leaving Soon model should stay sendable: %+v", gotLS)
	}
}

func TestResolveSendableModel_MarkedUnavailableModelDowngradesButKeepsDisplay(t *testing.T) {
	resetLiveModels(t)
	g := "MODEL_PROVIDER_GOOGLE"
	seedLiveModelsForSendTest(t, map[string]upstreamModel{
		"gemini-4-neon-xhigh": {DisplayName: "Gemini 4 Neon (XHigh)", Model: "MODEL_PLACEHOLDER_M535", ModelProvider: g, Recommended: true, TagTitle: "Unavailable"},
		"gemini-4-neon-high":  {DisplayName: "Gemini 4 Neon (High)", Model: "MODEL_PLACEHOLDER_M532", ModelProvider: g, Recommended: true},
	}, []string{"gemini-4-neon-xhigh", "gemini-4-neon-high"}, "gemini-4-neon-high", nil)

	// History display name resolution remains intact.
	if name := liveModels.displayName("MODEL_PLACEHOLDER_M535"); name != "Gemini 4 Neon (XHigh)" {
		t.Errorf("displayName(M535) = %q, want Gemini 4 Neon (XHigh)", name)
	}

	for _, req := range []string{"gemini-4-neon-xhigh", "MODEL_PLACEHOLDER_M535"} {
		got := liveModels.resolveSendableModel(req)
		if !got.Downgraded || got.Reason != "marked_unavailable" {
			t.Errorf("unavailable (%q) = %+v, want Downgraded=true reason=marked_unavailable", req, got)
		}
		if got.Enum != "MODEL_PLACEHOLDER_M532" || got.CanonicalName != "gemini-4-neon-high" {
			t.Errorf("unavailable (%q) resolved to (%q, %q), want (M532, gemini-4-neon-high)", req, got.Enum, got.CanonicalName)
		}
	}
}

func TestResolveSendableModel_OrchestratorDowngrade(t *testing.T) {
	t.Run("same family effort downgrade keeps Orchestrator mode", func(t *testing.T) {
		resetLiveModels(t)
		g := "MODEL_PROVIDER_GOOGLE"
		roles := &orchestratorRoles{
			Enabled:       true,
			Orchestrators: []string{"gemini-4-neon"},
			Executors:     []string{"gemini-4-hydrogen"},
		}
		seedLiveModelsForSendTest(t, map[string]upstreamModel{
			"gemini-4-neon-high":           {DisplayName: "Gemini 4 Neon (High)", Model: "MODEL_PLACEHOLDER_M532", ModelProvider: g, Recommended: true},
			"gemini-4-neon-medium":         {DisplayName: "Gemini 4 Neon (Medium)", Model: "MODEL_PLACEHOLDER_M533", ModelProvider: g, Recommended: true},
			"gemini-4-hydrogen-high":       {DisplayName: "Gemini 4 Hydrogen (High)", Model: "MODEL_PLACEHOLDER_M525", ModelProvider: g, Recommended: true},
			"gemini-pro-orchestrator-neon": {DisplayName: "Orchestrator (Neon)", Model: "MODEL_PLACEHOLDER_M537", ModelProvider: g, Recommended: true},
		}, []string{"gemini-4-neon-high", "gemini-4-neon-medium", "gemini-4-hydrogen-high", "gemini-pro-orchestrator-neon"}, "gemini-4-neon-high", roles)

		got := liveModels.resolveSendableModel("gemini-pro-orchestrator-neon-xhigh")
		if !got.Downgraded || got.CanonicalName != "gemini-pro-orchestrator-neon-high" || got.Enum != "MODEL_PLACEHOLDER_M532" {
			t.Fatalf("orchestrator effort fallback = %+v, want gemini-pro-orchestrator-neon-high (M532)", got)
		}
	})

	t.Run("non-Orchestrator account degrades to regular same-family model keeping effort", func(t *testing.T) {
		resetLiveModels(t)
		g := "MODEL_PROVIDER_GOOGLE"
		seedLiveModelsForSendTest(t, map[string]upstreamModel{
			"gemini-4-neon-high":   {DisplayName: "Gemini 4 Neon (High)", Model: "MODEL_PLACEHOLDER_M532", ModelProvider: g, Recommended: true},
			"gemini-4-neon-medium": {DisplayName: "Gemini 4 Neon (Medium)", Model: "MODEL_PLACEHOLDER_M533", ModelProvider: g, Recommended: true},
		}, []string{"gemini-4-neon-high", "gemini-4-neon-medium"}, "gemini-4-neon-high", nil)

		gotHigh := liveModels.resolveSendableModel("gemini-pro-orchestrator-neon-high")
		if !gotHigh.Downgraded || gotHigh.CanonicalName != "gemini-4-neon-high" || gotHigh.Enum != "MODEL_PLACEHOLDER_M532" {
			t.Fatalf("orchestrator-neon-high on Pro = %+v, want gemini-4-neon-high (M532)", gotHigh)
		}

		gotXHigh := liveModels.resolveSendableModel("gemini-pro-orchestrator-neon-xhigh")
		if !gotXHigh.Downgraded || gotXHigh.CanonicalName != "gemini-4-neon-high" || gotXHigh.Enum != "MODEL_PLACEHOLDER_M532" {
			t.Fatalf("orchestrator-neon-xhigh on Pro = %+v, want gemini-4-neon-high (M532)", gotXHigh)
		}
	})
}

func TestResolveSendableModel_UnknownCustomIDPassthrough(t *testing.T) {
	resetLiveModels(t)
	g := "MODEL_PROVIDER_GOOGLE"
	seedLiveModelsForSendTest(t, map[string]upstreamModel{
		"gemini-4-neon-high": {DisplayName: "Gemini 4 Neon (High)", Model: "MODEL_PLACEHOLDER_M532", ModelProvider: g, Recommended: true},
	}, []string{"gemini-4-neon-high"}, "gemini-4-neon-high", nil)

	got := liveModels.resolveSendableModel("completely-custom-unregistered-id")
	if got.Downgraded || got.Enum != "" {
		t.Errorf("unknown custom id should not synthesize an enum: %+v", got)
	}
}

func TestSendUserCascadeMessage_DowngradesUnavailableModelAndStaleConfig(t *testing.T) {
	resetLiveModels(t)
	testutil.TempHome(t)

	var mu sync.Mutex
	var captured []map[string]interface{}

	p := newFakeLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetAvailableModels"):
			_, _ = w.Write([]byte(`{
				"response": {
					"defaultAgentModelId": "gemini-4-neon-high",
					"models": {
						"gemini-4-neon-high": {"displayName":"Gemini 4 Neon (High)","model":"MODEL_PLACEHOLDER_M532","modelProvider":"MODEL_PROVIDER_GOOGLE","recommended":true},
						"gemini-4-carbon-high": {"displayName":"Gemini 4 Carbon (High)","model":"MODEL_PLACEHOLDER_M427","modelProvider":"MODEL_PROVIDER_GOOGLE","recommended":true}
					},
					"agentModelSorts": [{"displayName":"Recommended","groups":[{"modelIds":["gemini-4-neon-high","gemini-4-carbon-high"]}]}]
				}
			}`))
		case strings.HasSuffix(r.URL.Path, "/GetMendelFlags"):
			_, _ = w.Write([]byte(`{"experimentConfig":{"experiments":[]}}`))
		case strings.HasSuffix(r.URL.Path, "/SendUserCascadeMessage"):
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			captured = append(captured, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}
	})

	// Case 1: explicit unavailable model ID ("gemini-4-neon-xhigh") -> M532.
	req1 := httptest.NewRequest(http.MethodPost, "/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		strings.NewReader(`{"cascadeId":"cas-m535-1","model":"gemini-4-neon-xhigh","items":[{"text":"hello 1"}]}`))
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	p.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("case 1 status = %d, body = %s", rec1.Code, rec1.Body.String())
	}

	// Case 2: raw unavailable protobuf enum ("MODEL_PLACEHOLDER_M535") -> M532.
	req2 := httptest.NewRequest(http.MethodPost, "/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		strings.NewReader(`{"cascadeId":"cas-m535-2","model":"MODEL_PLACEHOLDER_M535","items":[{"text":"hello 2"}]}`))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	p.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("case 2 status = %d, body = %s", rec2.Code, rec2.Body.String())
	}

	// Case 3: no targetModel, but existing cascadeConfig carries stale M535 + planExecuteConfig -> sanitized to M532 & stripped.
	req3 := httptest.NewRequest(http.MethodPost, "/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		strings.NewReader(`{
			"cascadeId": "cas-m535-3",
			"items": [{"text": "hello 3"}],
			"cascadeConfig": {
				"plannerConfig": {
					"planModel": "MODEL_PLACEHOLDER_M535",
					"requestedModel": {"model": "MODEL_PLACEHOLDER_M535"},
					"modelName": "gemini-pro-orchestrator-neon-xhigh",
					"planExecuteConfig": {"executionModel": "MODEL_PLACEHOLDER_M525"}
				}
			}
		}`))
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	p.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("case 3 status = %d, body = %s", rec3.Code, rec3.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("captured %d upstream sends, want 3", len(captured))
	}
	for i, body := range captured {
		cfg, _ := body["cascadeConfig"].(map[string]interface{})
		pCfg, _ := cfg["plannerConfig"].(map[string]interface{})
		if pCfg["planModel"] != "MODEL_PLACEHOLDER_M532" {
			t.Errorf("case %d planModel = %v, want MODEL_PLACEHOLDER_M532", i+1, pCfg["planModel"])
		}
		rm, _ := pCfg["requestedModel"].(map[string]interface{})
		if rm["model"] != "MODEL_PLACEHOLDER_M532" {
			t.Errorf("case %d requestedModel.model = %v, want MODEL_PLACEHOLDER_M532", i+1, rm["model"])
		}
		if _, hasPE := pCfg["planExecuteConfig"]; hasPE {
			t.Errorf("case %d unexpectedly kept planExecuteConfig on non-Orchestrator LS: %v", i+1, pCfg["planExecuteConfig"])
		}
	}
	if recModel, _ := GetCascadeModel("cas-m535-1"); recModel != "gemini-4-neon-high" {
		t.Errorf("recorded cascade model = %q, want gemini-4-neon-high", recModel)
	}
}

func TestHandleCreateConversation_DowngradesUnavailableModelAndOrchestrator(t *testing.T) {
	resetLiveModels(t)
	testutil.TempHome(t)

	var mu sync.Mutex
	var startReq map[string]interface{}
	var annReq map[string]interface{}
	var sendReq map[string]interface{}

	p := newFakeLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetAvailableModels"):
			_, _ = w.Write([]byte(`{
				"response": {
					"defaultAgentModelId": "gemini-4-neon-high",
					"models": {
						"gemini-4-neon-high": {"displayName":"Gemini 4 Neon (High)","model":"MODEL_PLACEHOLDER_M532","modelProvider":"MODEL_PROVIDER_GOOGLE","recommended":true}
					},
					"agentModelSorts": [{"displayName":"Recommended","groups":[{"modelIds":["gemini-4-neon-high"]}]}]
				}
			}`))
		case strings.HasSuffix(r.URL.Path, "/GetMendelFlags"):
			_, _ = w.Write([]byte(`{"experimentConfig":{"experiments":[]}}`))
		case strings.HasSuffix(r.URL.Path, "/StartCascade"):
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			startReq = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"cascadeId":"created-cas-1"}`))
		case strings.HasSuffix(r.URL.Path, "/UpdateConversationAnnotations"):
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			annReq = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/SendUserCascadeMessage"):
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sendReq = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})

	req := httptest.NewRequest(http.MethodPost, "/gateway/conversations/create",
		bytes.NewBufferString(`{"model":"gemini-pro-orchestrator-neon-xhigh","prompt":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.HandleCreateCascade(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d, body = %s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if startReq["requestedModel"] != "MODEL_PLACEHOLDER_M532" {
		t.Errorf("StartCascade requestedModel = %v, want MODEL_PLACEHOLDER_M532", startReq["requestedModel"])
	}
	anns, _ := annReq["annotations"].(map[string]interface{})
	if anns["planExecute"] != false {
		t.Errorf("UpdateConversationAnnotations planExecute = %v, want false after downgrade", anns["planExecute"])
	}
	cfg, _ := sendReq["cascadeConfig"].(map[string]interface{})
	pCfg, _ := cfg["plannerConfig"].(map[string]interface{})
	if pCfg["planModel"] != "MODEL_PLACEHOLDER_M532" {
		t.Errorf("initial send planModel = %v, want MODEL_PLACEHOLDER_M532", pCfg["planModel"])
	}
	if _, hasPE := pCfg["planExecuteConfig"]; hasPE {
		t.Errorf("initial send should not carry planExecuteConfig after downgrade")
	}
}

func TestRevertToCascadeStep_DowngradesStaleModel(t *testing.T) {
	resetLiveModels(t)
	testutil.TempHome(t)

	var mu sync.Mutex
	var revertReq map[string]interface{}

	p := newFakeLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetAvailableModels"):
			_, _ = w.Write([]byte(`{
				"response": {
					"defaultAgentModelId": "gemini-4-neon-high",
					"models": {
						"gemini-4-neon-high": {"displayName":"Gemini 4 Neon (High)","model":"MODEL_PLACEHOLDER_M532","modelProvider":"MODEL_PROVIDER_GOOGLE","recommended":true}
					},
					"agentModelSorts": [{"displayName":"Recommended","groups":[{"modelIds":["gemini-4-neon-high"]}]}]
				}
			}`))
		case strings.HasSuffix(r.URL.Path, "/GetMendelFlags"):
			_, _ = w.Write([]byte(`{"experimentConfig":{"experiments":[]}}`))
		case strings.HasSuffix(r.URL.Path, "/RevertToCascadeStep"):
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			revertReq = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})

	cid := "revert-cas-m535"
	SetCascadeModel(cid, "gemini-4-neon-xhigh", nil)
	t.Cleanup(func() { SetCascadeModel(cid, "", nil) })

	port, token := p.ActiveUpstream()
	if _, err := p.ExecuteRevertContext(context.Background(), cid, 1, nil, true, port, token); err != nil {
		t.Fatalf("ExecuteRevertContext failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	overrideCfg, _ := revertReq["overrideConfig"].(map[string]interface{})
	pCfg, _ := overrideCfg["plannerConfig"].(map[string]interface{})
	if pCfg["planModel"] != "MODEL_PLACEHOLDER_M532" {
		t.Errorf("RevertToCascadeStep planModel = %v, want MODEL_PLACEHOLDER_M532", pCfg["planModel"])
	}
}

func TestSanitizeCascadeConfigModelForSend_RevalidatesQueuedPayloadAfterAccountSwitch(t *testing.T) {
	resetLiveModels(t)
	g := "MODEL_PROVIDER_GOOGLE"

	// Simulate Account B live models (no M535).
	seedLiveModelsForSendTest(t, map[string]upstreamModel{
		"gemini-4-neon-high": {DisplayName: "Gemini 4 Neon (High)", Model: "MODEL_PLACEHOLDER_M532", ModelProvider: g, Recommended: true},
	}, []string{"gemini-4-neon-high"}, "gemini-4-neon-high", nil)

	queuedCfg := map[string]interface{}{
		"plannerConfig": map[string]interface{}{
			"planModel":      "MODEL_PLACEHOLDER_M535",
			"requestedModel": map[string]interface{}{"model": "MODEL_PLACEHOLDER_M535"},
			"modelName":      "gemini-4-neon-xhigh",
		},
	}
	patched, recModel, changed := sanitizeCascadeConfigModelForSend(queuedCfg, "queued-cas-1", "ManagedQueueDispatch")
	if !changed {
		t.Fatal("expected stale M535 queued config to be sanitized")
	}
	if recModel != "gemini-4-neon-high" {
		t.Errorf("recModel = %q, want gemini-4-neon-high", recModel)
	}
	pCfg, _ := patched.(map[string]interface{})["plannerConfig"].(map[string]interface{})
	if pCfg["planModel"] != "MODEL_PLACEHOLDER_M532" {
		t.Errorf("sanitized planModel = %v, want MODEL_PLACEHOLDER_M532", pCfg["planModel"])
	}
}
