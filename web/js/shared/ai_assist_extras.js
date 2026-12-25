// Shared AI Assist Prefs Fetch Cache & Translation Diagnostic Logs UI for Web PWA
// Calls GET/DELETE /gateway/ai-assist/logs.
(() => {
  if (window.MgyAIAssistExtras) return;

  const _t = (s) => (typeof window.t === "function" ? window.t(s) : s);
  const _esc = (s) =>
    String(s ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");

  let lastSmartRoutePrefs = null;
  function fetchSharedAIAssistPrefs(force = false) {
    const now = Date.now();
    if (!force) {
      if (window.__MGY_AI_PREFS_CACHE__ && (now - window.__MGY_AI_PREFS_CACHE__.at) < 5000) {
        return Promise.resolve(window.__MGY_AI_PREFS_CACHE__.data);
      }
      if (window.__MGY_AI_PREFS_PROMISE__) {
        return window.__MGY_AI_PREFS_PROMISE__;
      }
    }
    const gen = window.__MGY_AI_PREFS_GEN__ || 0;
    const p = fetch("/gateway/ai-assist/prefs", {
      credentials: "same-origin",
      headers: { "X-MGY-AI-Assist-Capabilities": "translation-providers-v1,translation-providers-v2,translation-providers-v3" },
    })
      .then(async (res) => {
        if (!res || !res.ok) return null;
        const data = await res.json().catch(() => null);
        if (data && gen === (window.__MGY_AI_PREFS_GEN__ || 0)) {
          window.__MGY_AI_PREFS_CACHE__ = { data, at: Date.now() };
        }
        return data;
      })
      .catch(() => null)
      .finally(() => {
        if (window.__MGY_AI_PREFS_PROMISE__ === p) {
          window.__MGY_AI_PREFS_PROMISE__ = null;
        }
      });
    window.__MGY_AI_PREFS_PROMISE__ = p;
    return p;
  }

  window.__MGY_FETCH_AI_PREFS__ = fetchSharedAIAssistPrefs;

  async function openTranslationLogsModal() {
    let overlay = document.getElementById("sheet-ai-translation-logs");
    if (!overlay) {
      overlay = document.createElement("div");
      overlay.id = "sheet-ai-translation-logs";
      overlay.className = "ios-sheet-overlay hidden";
      overlay.setAttribute("role", "dialog");
      overlay.setAttribute("aria-modal", "true");
      overlay.innerHTML = `
        <div class="ios-sheet-card">
          <div class="sheet-grabber"></div>
          <div class="sheet-header">
            <h3 class="sheet-title">${_esc(_t("翻译日志与模块诊断"))}</h3>
            <button type="button" class="sheet-header-btn" id="btn-ai-logs-close" aria-label="${_esc(_t("关闭"))}">✕</button>
          </div>
          <div id="mgy-ai-logs-body" style="padding:12px 16px calc(18px + env(safe-area-inset-bottom, 0px));display:flex;flex-direction:column;gap:10px;max-height:78dvh;overflow-y:auto;"></div>
        </div>`;
      document.body.appendChild(overlay);
      const closeOverlay = () => {
        overlay._loadSeq = (overlay._loadSeq || 0) + 1;
        if (overlay._loadAbort) {
          try { overlay._loadAbort.abort(); } catch (_) {}
          overlay._loadAbort = null;
        }
        overlay.classList.add("hidden");
      };
      overlay.addEventListener("click", (e) => { if (e.target === overlay) closeOverlay(); });
      overlay.querySelector("#btn-ai-logs-close")?.addEventListener("click", closeOverlay);
    }

    let statusFilter = "";
    let moduleFilter = "";
    const bodyEl = overlay.querySelector("#mgy-ai-logs-body");

    const load = async () => {
      const mySeq = (overlay._loadSeq = (overlay._loadSeq || 0) + 1);
      if (overlay._loadAbort) {
        try { overlay._loadAbort.abort(); } catch (_) {}
      }
      const ctrl = typeof AbortController === "function" ? new AbortController() : null;
      overlay._loadAbort = ctrl;
      bodyEl.innerHTML = `<div class="sheet-state"><div class="ios-spinner"></div><p>${_esc(_t("加载翻译日志…"))}</p></div>`;
      try {
        const qs = new URLSearchParams({ limit: "100" });
        if (statusFilter) qs.set("status", statusFilter);
        if (moduleFilter) qs.set("module", moduleFilter);
        const res = await fetch(`/gateway/ai-assist/logs?${qs.toString()}`, { credentials: "same-origin", signal: ctrl?.signal });
        const d = await res.json().catch(() => ({}));
        if (overlay._loadSeq !== mySeq || overlay.classList?.contains?.("hidden")) return;
        const entries = Array.isArray(d.entries) ? d.entries : [];
        const byMod = d.byModule && typeof d.byModule === "object" ? Object.entries(d.byModule) : [];
        bodyEl.innerHTML = `
          <div style="display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap;">
            <div style="display:flex;gap:6px;flex-wrap:wrap;">
              ${[["", _t("全部")], ["error", _t("仅错误")], ["cache_hit", _t("缓存命中")]].map(([k, lbl]) => `
                <button type="button" class="conv-filter-pill${statusFilter === k ? " active" : ""}" data-log-st="${_esc(k)}">${_esc(lbl)}</button>
              `).join("")}
            </div>
            <div style="display:flex;gap:6px;">
              <button type="button" class="p3-mini-btn" id="btn-ai-logs-refresh">${_esc(_t("刷新"))}</button>
              <button type="button" class="p3-mini-btn danger" id="btn-ai-logs-clear">${_esc(_t("清空"))}</button>
            </div>
          </div>
          ${byMod.length ? `
            <div style="display:flex;gap:6px;flex-wrap:wrap;">
              <button type="button" class="conv-filter-pill${!moduleFilter ? " active" : ""}" data-log-mod="">${_esc(_t("全部模块"))} (${d.total || entries.length})</button>
              ${byMod.slice(0, 8).map(([m, c]) => `
                <button type="button" class="conv-filter-pill${moduleFilter === m ? " active" : ""}" data-log-mod="${_esc(m)}">${_esc(m)} (${c})</button>
              `).join("")}
            </div>` : ""}
          <div style="display:flex;flex-direction:column;gap:8px;">
            ${entries.length ? entries.map((e) => {
              const col = e.status === "error" ? "var(--ios-red,#ff453a)" : (e.status === "cache_hit" ? "var(--ios-blue,#0a84ff)" : "var(--ios-green,#30d158)");
              const samples = Array.isArray(e.samples) ? e.samples.slice(0, 2) : [];
              const provider = String(e.provider || e.engineMode || "").trim();
              const model = String(e.model || "").trim();
              const engine = provider.toLowerCase() === model.toLowerCase() ? provider : [provider, model].filter(Boolean).join(" / ");
              return `
                <div style="padding:10px 12px;border-radius:12px;background:var(--ios-secondary-bg,#1c1c1e);border:0.5px solid var(--ios-separator-subtle,rgba(128,128,128,0.24));display:flex;flex-direction:column;gap:4px;">
                  <div style="display:flex;align-items:center;justify-content:space-between;gap:8px;font-size:12.5px;">
                    <b style="overflow:hidden;text-overflow:ellipsis;white-space:nowrap;">${_esc(e.module || e.category || "translate")} · ${_esc(e.client || "")}</b>
                    <span class="monospaced" style="font-size:11px;color:${col};flex-shrink:0;">${_esc(e.status)} · ${Number(e.durationMs || 0)}ms</span>
                  </div>
                  <div class="monospaced" style="font-size:11px;color:var(--ios-secondary-label,#8e8e93);">
                    ${engine ? _esc(engine) + " · " : ""}${Number(e.translated || 0)}/${Number(e.requested || 0)} (cache ${Number(e.cacheHits || 0)})
                  </div>
                  ${e.error ? `<div style="font-size:11.5px;color:var(--ios-red,#ff453a);">${_esc(e.error)}</div>` : ""}
                  ${samples.map((s) => `<div style="font-size:11.5px;color:var(--ios-tertiary-label,#8e8e93);word-break:break-word;">${_esc(s.source)} → ${_esc(s.translated || "")}</div>`).join("")}
                </div>`;
            }).join("") : `<div class="p3-empty">${_esc(_t("暂无翻译日志记录"))}</div>`}
          </div>
        `;
        bodyEl.querySelectorAll("[data-log-st]").forEach((b) => {
          b.addEventListener("click", () => { statusFilter = b.getAttribute("data-log-st") || ""; load(); });
        });
        bodyEl.querySelectorAll("[data-log-mod]").forEach((b) => {
          b.addEventListener("click", () => { moduleFilter = b.getAttribute("data-log-mod") || ""; load(); });
        });
        bodyEl.querySelector("#btn-ai-logs-refresh")?.addEventListener("click", load);
        bodyEl.querySelector("#btn-ai-logs-clear")?.addEventListener("click", async () => {
          await fetch("/gateway/ai-assist/logs", { method: "DELETE", credentials: "same-origin" });
          if (overlay._loadSeq !== mySeq || overlay.classList?.contains?.("hidden")) return;
          window.showToast?.(_t("已清空翻译日志"));
          load();
        });
      } catch (err) {
        if (err?.name === "AbortError" || overlay._loadSeq !== mySeq || overlay.classList?.contains?.("hidden")) return;
        bodyEl.innerHTML = `<div class="p3-empty" style="color:var(--ios-red,#ff453a);">${_esc(err?.message || _t("加载失败"))}</div>`;
      } finally {
        if (overlay._loadAbort === ctrl) overlay._loadAbort = null;
      }
    };

    overlay.classList.remove("hidden");
    load();
  }

  function summarizeSmartRouteEngine(data) {
    if (!data || typeof data !== "object") return "Gemini 4 Hydrogen (High)";
    if (mode === "next_prompt") return _t("跟随提示词建议通道");
    if (mode === "ai_assist") return _t("跟随翻译通道");
    return data.resolvedEngineLabel || data.resolvedModelName || data.builtinModel || "Gemini 4 Hydrogen (High)";
  }

  async function refreshSmartRouteSummary(force = false) {
    try {
      const res = await fetch("/gateway/smart-route/prefs", { credentials: "same-origin" });
      if (!res || !res.ok) return null;
      const data = await res.json().catch(() => null);
      if (!data) return null;
      lastSmartRoutePrefs = data;
      const lbl = document.getElementById("settings-smart-route-engine-name");
      if (lbl) lbl.textContent = summarizeSmartRouteEngine(data);
      return data;
    } catch (_) {
      return null;
    }
  }

  async function openSmartRouteSettingsModal() {
    await refreshSmartRouteSummary(true);
    const data = lastSmartRoutePrefs || {
      engineMode: "builtin",
      builtinModel: "gemini-4-hydrogen-high",
      autoCountdownSec: 2,
      disambiguateCountdownSec: 5,
      showHistoryFolder: false,
      builtinModels: [{ id: "gemini-4-hydrogen-high", name: "Gemini 4 Hydrogen (High)", recommended: true }],
    };
    const builtinModels = Array.isArray(data.builtinModels) && data.builtinModels.length
      ? data.builtinModels
      : [{ id: "gemini-4-hydrogen-high", name: "Gemini 4 Hydrogen (High)", recommended: true }];

    let overlay = document.getElementById("sheet-smart-route-prefs");
    if (!overlay) {
      overlay = document.createElement("div");
      overlay.id = "sheet-smart-route-prefs";
      overlay.className = "ios-sheet-overlay hidden";
      overlay.setAttribute("role", "dialog");
      overlay.setAttribute("aria-modal", "true");
      overlay.innerHTML = `
        <div class="ios-sheet-card">
          <div class="sheet-grabber"></div>
          <div class="sheet-header">
            <h3 class="sheet-title">${_esc(_t("智能对话路由"))}</h3>
            <button type="button" class="sheet-header-btn" id="btn-sr-prefs-close" aria-label="${_esc(_t("关闭"))}">✕</button>
          </div>
          <div id="mgy-sr-prefs-body" style="padding:14px 16px calc(18px + env(safe-area-inset-bottom, 0px));display:flex;flex-direction:column;gap:12px;max-height:78dvh;overflow-y:auto;"></div>
        </div>`;
      document.body.appendChild(overlay);
      overlay.addEventListener("click", (e) => { if (e.target === overlay) overlay.classList.add("hidden"); });
      overlay.querySelector("#btn-sr-prefs-close")?.addEventListener("click", () => overlay.classList.add("hidden"));
    }

    let engineMode = String(data.engineMode || "builtin").trim().toLowerCase();
    let builtinModel = String(data.builtinModel || "gemini-4-hydrogen-high").trim();
    let customBaseUrl = String(data.customBaseUrl || "");
    let customModel = String(data.customModel || "");
    let customApiKey = "";
    let autoCountdownSec = Number.isFinite(Number(data.autoCountdownSec)) ? Number(data.autoCountdownSec) : 2;
    let disambiguateCountdownSec = Number.isFinite(Number(data.disambiguateCountdownSec)) ? Number(data.disambiguateCountdownSec) : 5;
    let showHistoryFolder = Boolean(data.showHistoryFolder);
    let feedback = "";
    let feedbackOk = true;

    const autoChoices = [-1, 0, 2, 3, 5, 10];
    const disambigChoices = [0, 3, 5, 8, 10, 15];
    const bodyEl = overlay.querySelector("#mgy-sr-prefs-body");

    const render = () => {
      const isCustom = engineMode === "openai" || engineMode === "gemini" || engineMode === "anthropic";
      bodyEl.innerHTML = `
        <div style="font-size:12.5px;color:var(--ios-secondary-label,#8e8e93);line-height:1.45;">
          ${_esc(_t("智能新对话的后台路由默认使用 Antigravity 内置 Gemini 4 Hydrogen (High)，独立于翻译通道，可自由切换内置模型或自定义外部接口。"))}
        </div>
        <div style="display:flex;flex-direction:column;gap:6px;">
          <label style="font-size:12px;color:var(--ios-secondary-label,#8e8e93);">${_esc(_t("路由推理通道"))}</label>
          <select id="sr-engine-mode" class="p3-input">
            <option value="builtin"${engineMode === "builtin" ? " selected" : ""}>${_esc(_t("Antigravity 内置（默认）"))}</option>
            <option value="next_prompt"${engineMode === "next_prompt" ? " selected" : ""}>${_esc(_t("跟随提示词建议通道"))}</option>
            <option value="ai_assist"${engineMode === "ai_assist" ? " selected" : ""}>${_esc(_t("跟随翻译通道"))}</option>
            <option value="openai"${engineMode === "openai" ? " selected" : ""}>${_esc(_t("OpenAI 兼容"))}</option>
            <option value="gemini"${engineMode === "gemini" ? " selected" : ""}>Gemini API</option>
            <option value="anthropic"${engineMode === "anthropic" ? " selected" : ""}>Anthropic</option>
          </select>
        </div>
        ${engineMode === "builtin" ? `
          <div style="display:flex;flex-direction:column;gap:6px;">
            <label style="font-size:12px;color:var(--ios-secondary-label,#8e8e93);">${_esc(_t("路由分配模型"))}</label>
            <select id="sr-builtin-model" class="p3-input">
              ${builtinModels.map((m) => `<option value="${_esc(m.id)}"${m.id === builtinModel ? " selected" : ""}>${_esc(m.name)}${m.recommended ? ` · ${_esc(_t("默认推荐"))}` : ""}</option>`).join("")}
            </select>
          </div>
        ` : ""}
        ${isCustom ? `
          <div style="display:flex;flex-direction:column;gap:6px;">
            <label style="font-size:12px;color:var(--ios-secondary-label,#8e8e93);">Base URL</label>
            <input id="sr-custom-url" type="url" class="p3-input monospaced" value="${_esc(customBaseUrl)}" placeholder="https://api.openai.com/v1" />
          </div>
          <div style="display:flex;flex-direction:column;gap:6px;">
            <label style="font-size:12px;color:var(--ios-secondary-label,#8e8e93);">API Key ${data.hasCustomApiKey && data.maskedApiKey ? `(${_esc(_t("已保存: ") + data.maskedApiKey)})` : ""}</label>
            <input id="sr-custom-key" type="password" class="p3-input monospaced" value="${_esc(customApiKey)}" placeholder="${_esc(_t("留空保持现有密钥"))}" autocomplete="off" />
          </div>
          <div style="display:flex;flex-direction:column;gap:6px;">
            <label style="font-size:12px;color:var(--ios-secondary-label,#8e8e93);">Model ID</label>
            <input id="sr-custom-model" type="text" class="p3-input monospaced" value="${_esc(customModel)}" placeholder="model-id" />
          </div>
        ` : ""}
        <div style="display:grid;grid-template-columns:1fr 1fr;gap:10px;">
          <div style="display:flex;flex-direction:column;gap:6px;">
            <label style="font-size:12px;color:var(--ios-secondary-label,#8e8e93);">${_esc(_t("自动进入倒计时"))}</label>
            <select id="sr-auto-sec" class="p3-input">
              ${autoChoices.map((s) => `<option value="${s}"${autoCountdownSec === s ? " selected" : ""}>${_esc(s < 0 ? _t("立即进入") : s === 0 ? _t("手动确认") : `${s}s`)}</option>`).join("")}
            </select>
          </div>
          <div style="display:flex;flex-direction:column;gap:6px;">
            <label style="font-size:12px;color:var(--ios-secondary-label,#8e8e93);">${_esc(_t("候选确认倒计时"))}</label>
            <select id="sr-disambig-sec" class="p3-input">
              ${disambigChoices.map((s) => `<option value="${s}"${disambiguateCountdownSec === s ? " selected" : ""}>${_esc(s === 0 ? _t("手动选择") : `${s}s`)}</option>`).join("")}
            </select>
          </div>
        </div>
        <label class="ios-cell between" style="padding:8px 0;cursor:pointer;">
          <span style="font-size:13.5px;">${_esc(_t("显示分配记录文件夹"))}</span>
          <input type="checkbox" id="sr-show-history" class="ios-switch-input"${showHistoryFolder ? " checked" : ""} />
        </label>
        ${feedback ? `<div style="font-size:12.5px;padding:9px 11px;border-radius:10px;background:${feedbackOk ? "rgba(48,209,88,0.14)" : "rgba(255,69,58,0.14)"};color:${feedbackOk ? "var(--ios-green,#30d158)" : "var(--ios-red,#ff453a)"};">${_esc(feedback)}</div>` : ""}
        <button type="button" id="btn-sr-prefs-save" class="v233-btn primary" style="width:100%;padding:10px;">${_esc(_t("保存配置"))}</button>
        <button type="button" id="btn-sr-open-history" class="v233-btn" style="width:100%;padding:9px;">${_esc(_t("查看路由历史与调试明细"))}</button>
      `;

      bodyEl.querySelector("#btn-sr-open-history")?.addEventListener("click", () => {
        overlay.classList.add("hidden");
        openSmartRouteHistoryModal();
      });

      bodyEl.querySelector("#sr-engine-mode")?.addEventListener("change", (e) => { engineMode = e.target.value; feedback = ""; render(); });
      bodyEl.querySelector("#sr-builtin-model")?.addEventListener("change", (e) => { builtinModel = e.target.value; });
      bodyEl.querySelector("#sr-custom-url")?.addEventListener("input", (e) => { customBaseUrl = e.target.value; });
      bodyEl.querySelector("#sr-custom-key")?.addEventListener("input", (e) => { customApiKey = e.target.value; });
      bodyEl.querySelector("#sr-custom-model")?.addEventListener("input", (e) => { customModel = e.target.value; });
      bodyEl.querySelector("#sr-auto-sec")?.addEventListener("change", (e) => { autoCountdownSec = Number(e.target.value); });
      bodyEl.querySelector("#sr-disambig-sec")?.addEventListener("change", (e) => { disambiguateCountdownSec = Number(e.target.value); });
      bodyEl.querySelector("#sr-show-history")?.addEventListener("change", (e) => { showHistoryFolder = Boolean(e.target.checked); });
      bodyEl.querySelector("#btn-sr-prefs-save")?.addEventListener("click", async () => {
        const btn = bodyEl.querySelector("#btn-sr-prefs-save");
        if (btn) btn.disabled = true;
        try {
          const payload = {
            engineMode,
            builtinModel,
            autoCountdownSec,
            disambiguateCountdownSec,
            showHistoryFolder,
          };
          if (engineMode === "openai" || engineMode === "gemini" || engineMode === "anthropic") {
            payload.customBaseUrl = customBaseUrl.trim();
            payload.customModel = customModel.trim();
            if (customApiKey.trim()) payload.customApiKey = customApiKey.trim();
          }
          const res = await fetch("/gateway/smart-route/prefs", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(payload),
          });
          const resp = await res.json().catch(() => ({}));
          if (!res.ok) throw new Error(resp.error || `HTTP ${res.status}`);
          lastSmartRoutePrefs = resp;
          customApiKey = "";
          const lbl = document.getElementById("settings-smart-route-engine-name");
          if (lbl) lbl.textContent = summarizeSmartRouteEngine(resp);
          feedbackOk = true;
          feedback = _t("配置已保存并立即生效");
          render();
        } catch (err) {
          feedbackOk = false;
          feedback = err?.message || _t("保存失败");
          render();
        }
      });
    };

    overlay.classList.remove("hidden");
    render();
  }

  function _copyTextWithFeedback(text, btn) {
    if (!text) return;
    const mark = () => {
      if (!btn) return;
      const orig = btn.dataset.orig || btn.textContent;
      btn.dataset.orig = orig;
      btn.textContent = _t("已复制");
      setTimeout(() => { if (btn.isConnected) btn.textContent = orig; }, 1400);
    };
    if (navigator.clipboard?.writeText) {
      navigator.clipboard.writeText(text).then(mark).catch(() => {});
    }
  }

  async function openSmartRouteHistoryModal() {
    let overlay = document.getElementById("sheet-smart-route-history");
    if (!overlay) {
      overlay = document.createElement("div");
      overlay.id = "sheet-smart-route-history";
      overlay.className = "ios-sheet-overlay hidden";
      overlay.setAttribute("role", "dialog");
      overlay.setAttribute("aria-modal", "true");
      overlay.innerHTML = `
        <div class="ios-sheet-card" style="max-width:680px;">
          <div class="sheet-grabber"></div>
          <div class="sheet-header">
            <h3 class="sheet-title" id="mgy-sr-hist-title">${_esc(_t("路由历史与调试"))}</h3>
            <button type="button" class="sheet-header-btn" id="btn-sr-hist-close" aria-label="${_esc(_t("关闭"))}">✕</button>
          </div>
          <div id="mgy-sr-hist-body" style="padding:12px 16px calc(18px + env(safe-area-inset-bottom, 0px));display:flex;flex-direction:column;gap:10px;max-height:80dvh;overflow-y:auto;"></div>
        </div>`;
      document.body.appendChild(overlay);
      overlay.addEventListener("click", (e) => { if (e.target === overlay) overlay.classList.add("hidden"); });
      overlay.querySelector("#btn-sr-hist-close")?.addEventListener("click", () => overlay.classList.add("hidden"));
    }

    const bodyEl = overlay.querySelector("#mgy-sr-hist-body");
    const titleEl = overlay.querySelector("#mgy-sr-hist-title");
    overlay.classList.remove("hidden");
    bodyEl.innerHTML = `<div style="padding:18px;text-align:center;color:var(--ios-secondary-label,#8e8e93);font-size:13px;">${_esc(_t("加载中…"))}</div>`;

    let items = [];
    try {
      const res = await fetch("/gateway/smart-route/history?limit=40", { credentials: "same-origin" });
      if (res.ok) {
        const data = await res.json();
        items = Array.isArray(data?.items) ? data.items : [];
      }
    } catch (_) {}

    const renderList = () => {
      if (titleEl) titleEl.textContent = _t("路由历史与调试");
      if (!items.length) {
        bodyEl.innerHTML = `<div style="padding:24px;text-align:center;color:var(--ios-secondary-label,#8e8e93);font-size:13px;">${_esc(_t("暂无路由历史记录"))}</div>`;
        return;
      }
      bodyEl.innerHTML = items.map((it, idx) => {
        const top = Array.isArray(it.candidates) && it.candidates[0] ? it.candidates[0] : null;
        const dest = it.chosenWorkspaceName || (top ? (top.targetTitle || top.workspaceName) : "");
        const ms = it.elapsedMs ? `${(Number(it.elapsedMs) / 1000).toFixed(1)}s` : "";
        return `
          <button type="button" data-sr-hist-idx="${idx}" style="text-align:left;width:100%;padding:10px 12px;border-radius:11px;border:1px solid var(--ios-separator,rgba(128,128,128,0.22));background:var(--ios-secondary-bg,rgba(128,128,128,0.08));color:var(--ios-label);cursor:pointer;display:flex;flex-direction:column;gap:4px;">
            <div style="font-size:13.5px;font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;">${_esc(String(it.prompt || "").replace(/\s+/g, " ").trim() || "Smart Chat")}</div>
            <div style="font-size:11.5px;color:var(--ios-secondary-label,#8e8e93);display:flex;gap:8px;flex-wrap:wrap;">
              <span>${_esc(dest || it.status || "")}</span>
              ${it.engine ? `<span>· ${_esc(it.engine)}</span>` : ""}
              ${ms ? `<span>· ${_esc(ms)}</span>` : ""}
            </div>
          </button>`;
      }).join("");
      bodyEl.querySelectorAll("[data-sr-hist-idx]").forEach((btn) => {
        btn.addEventListener("click", () => {
          const idx = Number(btn.getAttribute("data-sr-hist-idx") || -1);
          if (idx >= 0 && items[idx]) renderDetail(items[idx]);
        });
      });
    };

    const renderDetail = async (summaryItem) => {
      if (titleEl) titleEl.textContent = _t("路由历史与调试");
      let entry = summaryItem;
      if (summaryItem.id && !summaryItem.sentPrompt && (summaryItem.hasSentPrompt || !summaryItem.debugTrace)) {
        try {
          const res = await fetch(`/gateway/smart-route/history?id=${encodeURIComponent(summaryItem.id)}`, { credentials: "same-origin" });
          if (res.ok) {
            const data = await res.json();
            if (data?.item) entry = data.item;
          }
        } catch (_) {}
      }
      const trace = entry.debugTrace || null;
      const stepsHtml = (trace?.steps || []).map((st) => {
        const col = st.status === "error" ? "#ff453a" : st.status === "warn" ? "#ff9f0a" : st.status === "fallback" ? "#0a84ff" : "#30d158";
        return `<div style="display:flex;gap:8px;align-items:flex-start;font-size:12px;line-height:1.45;">
          <span style="width:7px;height:7px;border-radius:999px;background:${col};margin-top:5px;flex-shrink:0;"></span>
          <div style="min-width:0;flex:1;">
            <div style="font-weight:600;">${_esc(st.title || st.stage || "")}</div>
            ${st.detail ? `<div style="font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:11px;color:var(--ios-secondary-label,#8e8e93);word-break:break-word;">${_esc(st.detail)}</div>` : ""}
          </div>
        </div>`;
      }).join("");
      const candsHtml = (entry.candidates || []).map((c, i) => `
        <div style="padding:8px 10px;border-radius:9px;border:1px solid var(--ios-separator,rgba(128,128,128,0.22));font-size:12px;display:flex;flex-direction:column;gap:3px;">
          <div style="display:flex;justify-content:space-between;font-weight:600;">
            <span>#${i + 1} · ${_esc(c.action)} · ${_esc(c.targetTitle || c.workspaceName || "")}</span>
            <span>${Math.round((Number(c.confidence) || 0) * 100)}%</span>
          </div>
          ${c.reason ? `<div style="color:var(--ios-secondary-label,#8e8e93);">${_esc(c.reason)}</div>` : ""}
        </div>`).join("");
      const slHtml = (trace?.shortlist || []).map((s) =>
        `<div style="font-size:11px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;padding:3px 0;border-bottom:1px dashed var(--ios-separator,rgba(128,128,128,0.18));">[${_esc(s.source || "recent")}] ${_esc(s.title || "")} · ${_esc(s.workspaceName || "")} (${_esc(s.age || "")})</div>`
      ).join("");
      const detHtml = (trace?.deterministicRef || []).map((c, i) =>
        `<div style="font-size:11.5px;">#${i + 1} ${_esc(c.action)} · ${_esc(c.targetTitle || c.workspaceName || "")} (${Math.round((Number(c.confidence) || 0) * 100)}%)</div>`
      ).join("");

      bodyEl.innerHTML = `
        <div style="display:flex;justify-content:space-between;gap:8px;flex-wrap:wrap;">
          <button type="button" id="btn-sr-hist-back" class="v233-btn" style="padding:5px 10px;font-size:12px;">← ${_esc(_t("返回"))}</button>
          <button type="button" id="btn-sr-copy-json" class="v233-btn" style="padding:5px 10px;font-size:12px;">${_esc(_t("复制调试 JSON"))}</button>
        </div>
        <div style="padding:10px 12px;border-radius:10px;background:var(--ios-secondary-bg,rgba(128,128,128,0.1));font-size:13px;white-space:pre-wrap;word-break:break-word;">${_esc(entry.prompt || "")}</div>
        ${stepsHtml ? `<div style="display:flex;flex-direction:column;gap:6px;padding:10px;border-radius:10px;border:1px solid var(--ios-separator,rgba(128,128,128,0.22));"><div style="font-size:12px;font-weight:600;">${_esc(_t("分析与决策流水线"))}</div>${stepsHtml}</div>` : ""}
        ${trace?.llmError ? `<div style="padding:8px 10px;border-radius:9px;background:rgba(255,69,58,0.12);color:var(--ios-red,#ff453a);font-size:11.5px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;word-break:break-word;">${_esc(trace.llmError)}</div>` : ""}
        ${candsHtml}
        ${detHtml ? `<details style="border:1px solid var(--ios-separator,rgba(128,128,128,0.22));border-radius:9px;padding:8px 10px;"><summary style="font-size:12px;font-weight:500;cursor:pointer;">${_esc(_t("确定性参考打分"))}</summary><div style="margin-top:6px;display:flex;flex-direction:column;gap:4px;">${detHtml}</div></details>` : ""}
        ${slHtml ? `<details style="border:1px solid var(--ios-separator,rgba(128,128,128,0.22));border-radius:9px;padding:8px 10px;"><summary style="font-size:12px;font-weight:500;cursor:pointer;">${_esc(_t("阶段一召回精筛对话"))} (${trace.shortlist.length}/${trace.indexedConvPool || entry.conversationCount || trace.shortlist.length})</summary><div style="margin-top:6px;max-height:220px;overflow-y:auto;">${slHtml}</div></details>` : ""}
        <details style="border:1px solid var(--ios-separator,rgba(128,128,128,0.22));border-radius:9px;padding:8px 10px;">
          <summary style="font-size:12px;font-weight:500;cursor:pointer;display:flex;justify-content:space-between;align-items:center;">
            <span>${_esc(_t("发送给模型的完整原始 Prompt"))}${trace?.sentPromptChars ? ` (${trace.sentPromptChars})` : ""}</span>
            ${entry.sentPrompt ? `<button type="button" id="btn-sr-copy-prompt" class="v233-btn" style="padding:2px 8px;font-size:11px;">${_esc(_t("复制"))}</button>` : ""}
          </summary>
          <pre style="margin:8px 0 0;font-size:11px;line-height:1.45;white-space:pre-wrap;word-break:break-word;max-height:320px;overflow-y:auto;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;">${_esc(entry.sentPrompt || "—")}</pre>
        </details>
        ${entry.rawReply ? `<details style="border:1px solid var(--ios-separator,rgba(128,128,128,0.22));border-radius:9px;padding:8px 10px;">
          <summary style="font-size:12px;font-weight:500;cursor:pointer;display:flex;justify-content:space-between;align-items:center;">
            <span>${_esc(_t("路由模型原始输出"))}</span>
            <button type="button" id="btn-sr-copy-reply" class="v233-btn" style="padding:2px 8px;font-size:11px;">${_esc(_t("复制"))}</button>
          </summary>
          <pre style="margin:8px 0 0;font-size:11px;line-height:1.45;white-space:pre-wrap;word-break:break-word;max-height:240px;overflow-y:auto;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;">${_esc(entry.rawReply)}</pre>
        </details>` : ""}
      `;

      bodyEl.querySelector("#btn-sr-hist-back")?.addEventListener("click", renderList);
      bodyEl.querySelector("#btn-sr-copy-json")?.addEventListener("click", (e) => _copyTextWithFeedback(JSON.stringify(entry, null, 2), e.currentTarget));
      bodyEl.querySelector("#btn-sr-copy-prompt")?.addEventListener("click", (e) => { e.stopPropagation(); _copyTextWithFeedback(entry.sentPrompt || "", e.currentTarget); });
      bodyEl.querySelector("#btn-sr-copy-reply")?.addEventListener("click", (e) => { e.stopPropagation(); _copyTextWithFeedback(entry.rawReply || "", e.currentTarget); });
    };

    renderList();
  }

  function init() {
    document.getElementById("btn-open-smart-route-settings")?.addEventListener("click", openSmartRouteSettingsModal);
    document.getElementById("btn-open-ai-translation-logs")?.addEventListener("click", openTranslationLogsModal);
    refreshSmartRouteSummary();
  }

  window.MgyAIAssistExtras = { init, refreshSmartRouteSummary, openSmartRouteSettingsModal, openSmartRouteHistoryModal, openTranslationLogsModal };
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
