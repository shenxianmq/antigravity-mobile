// AGY Plus 锦囊（只读同步桌面端 prompts.json）
(function () {
  const PROMPTS_CACHE_KEY = "mgy_agy_plus_prompts_v1";
  const ALL_CATEGORY = "__all__";

  const promptsState = {
    available: false,
    categories: [],
    items: [],
    selectedCategory: ALL_CATEGORY,
    query: "",
    loading: false,
    error: "",
  };

  function loadPromptsCache() {
    try {
      const raw = localStorage.getItem(PROMPTS_CACHE_KEY);
      if (!raw) return;
      const parsed = JSON.parse(raw);
      if (parsed && Array.isArray(parsed.items)) {
        promptsState.available = Boolean(parsed.available);
        promptsState.categories = Array.isArray(parsed.categories) ? parsed.categories : [];
        promptsState.items = parsed.items;
      }
    } catch (_) {}
  }

  function savePromptsCache(data) {
    try {
      localStorage.setItem(PROMPTS_CACHE_KEY, JSON.stringify({
        available: Boolean(data.available),
        categories: Array.isArray(data.categories) ? data.categories : [],
        items: Array.isArray(data.items) ? data.items : [],
        updatedAt: data.updatedAt || 0,
      }));
    } catch (_) {}
  }

  function escapePromptsHtml(str) {
    return String(str || "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function filteredPrompts() {
    const q = promptsState.query.trim().toLowerCase();
    return promptsState.items.filter((item) => {
      if (promptsState.selectedCategory !== ALL_CATEGORY && item.category !== promptsState.selectedCategory) {
        return false;
      }
      if (!q) return true;
      return (
        String(item.name || "").toLowerCase().includes(q) ||
        String(item.note || "").toLowerCase().includes(q) ||
        String(item.content || "").toLowerCase().includes(q) ||
        String(item.category || "").toLowerCase().includes(q)
      );
    });
  }

  function applyPromptContent(content) {
    const text = String(content || "").trim();
    if (!text) return;
    closePromptsSheet();
    const mainInput = document.getElementById("chat-input");
    const activeInput =
      window.Phase3?.isComposerExpanded
        ? document.getElementById("composer-expand-textarea") || mainInput
        : mainInput;
    if (!activeInput) return;
    const prev = String(activeInput.value || "");
    const next = prev.trim() ? `${prev.replace(/\s+$/, "")}\n\n${text}` : text;
    activeInput.value = next;
    if (mainInput && mainInput !== activeInput) {
      mainInput.value = next;
      mainInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    activeInput.dispatchEvent(new Event("input", { bubbles: true }));
    activeInput.focus();
    if (typeof activeInput.setSelectionRange === "function") {
      try {
        activeInput.setSelectionRange(next.length, next.length);
      } catch (_) {}
    }
    if (typeof triggerHaptic === "function") triggerHaptic("light");
  }

  function renderPromptsSheet() {
    const body = document.getElementById("prompts-body");
    if (!body) return;

    const tabsHtml = [
      `<button type="button" class="prompts-tab${promptsState.selectedCategory === ALL_CATEGORY ? " active" : ""}" data-cat="${ALL_CATEGORY}">全部 (${promptsState.items.length})</button>`,
      ...promptsState.categories.map((cat) => {
        const count = promptsState.items.filter((it) => it.category === cat).length;
        const active = promptsState.selectedCategory === cat ? " active" : "";
        return `<button type="button" class="prompts-tab${active}" data-cat="${escapePromptsHtml(cat)}">${escapePromptsHtml(cat)} (${count})</button>`;
      }),
    ].join("");

    const list = filteredPrompts();
    let listHtml = "";
    if (promptsState.loading && promptsState.items.length === 0) {
      listHtml = `<div class="prompts-empty">正在同步桌面端锦囊…</div>`;
    } else if (promptsState.error && promptsState.items.length === 0) {
      listHtml = `<div class="prompts-empty">${escapePromptsHtml(promptsState.error)}</div>`;
    } else if (!promptsState.available && promptsState.items.length === 0) {
      listHtml = `<div class="prompts-empty">未在宿主 Mac 找到 AGY Plus 锦囊文件（prompts.json）。</div>`;
    } else if (list.length === 0) {
      listHtml = `<div class="prompts-empty">当前分类或搜索词下没有匹配的锦囊。</div>`;
    } else {
      listHtml = list
        .map((item) => {
          const noteHtml = item.note
            ? `<div class="prompts-card-note">${escapePromptsHtml(item.note)}</div>`
            : "";
          return `
            <button type="button" class="prompts-card" data-prompt-id="${escapePromptsHtml(item.id)}">
              <div class="prompts-card-head">
                <span class="prompts-card-name">${escapePromptsHtml(item.name)}</span>
                <span class="prompts-card-cat">${escapePromptsHtml(item.category)}</span>
              </div>
              ${noteHtml}
              <div class="prompts-card-preview">${escapePromptsHtml(item.content)}</div>
            </button>
          `;
        })
        .join("");
    }

    const activeEl = document.activeElement;
    const keepSearchFocus = activeEl && activeEl.id === "prompts-search-input";
    const selStart = keepSearchFocus ? activeEl.selectionStart : null;

    body.innerHTML = `
      <div class="prompts-search-row">
        <input id="prompts-search-input" class="prompts-search-input" type="search" placeholder="搜索锦囊名称、场景或正文…" value="${escapePromptsHtml(promptsState.query)}" />
      </div>
      <div class="prompts-tabs">${tabsHtml}</div>
      <div class="prompts-list">${listHtml}</div>
    `;

    const searchInput = body.querySelector("#prompts-search-input");
    if (searchInput) {
      if (keepSearchFocus) {
        searchInput.focus();
        if (typeof selStart === "number") {
          try { searchInput.setSelectionRange(selStart, selStart); } catch (_) {}
        }
      }
      searchInput.addEventListener("input", (ev) => {
        promptsState.query = ev.target.value || "";
        renderPromptsSheet();
      });
    }

    body.querySelectorAll(".prompts-tab").forEach((btn) => {
      btn.addEventListener("click", () => {
        promptsState.selectedCategory = btn.getAttribute("data-cat") || ALL_CATEGORY;
        renderPromptsSheet();
      });
    });

    body.querySelectorAll(".prompts-card").forEach((card) => {
      card.addEventListener("click", () => {
        const id = card.getAttribute("data-prompt-id");
        const found = promptsState.items.find((it) => it.id === id);
        if (found) applyPromptContent(found.content);
      });
    });
  }

  async function fetchPromptsFromGateway() {
    promptsState.loading = true;
    promptsState.error = "";
    try {
      const resp = await fetch("/gateway/prompts", { cache: "no-store" });
      if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
      const data = await resp.json();
      promptsState.available = Boolean(data.available);
      promptsState.categories = Array.isArray(data.categories) ? data.categories : [];
      promptsState.items = Array.isArray(data.items) ? data.items : [];
      if (data.error) promptsState.error = String(data.error);
      if (
        promptsState.selectedCategory !== ALL_CATEGORY &&
        !promptsState.categories.includes(promptsState.selectedCategory)
      ) {
        promptsState.selectedCategory = ALL_CATEGORY;
      }
      savePromptsCache(data);
    } catch (err) {
      promptsState.error = `同步锦囊失败：${err?.message || err}`;
    } finally {
      promptsState.loading = false;
      const sheet = document.getElementById("sheet-prompts");
      if (sheet && !sheet.classList.contains("hidden")) {
        renderPromptsSheet();
      }
    }
  }

  function openPromptsSheet() {
    const sheet = document.getElementById("sheet-prompts");
    if (!sheet) return;
    if (promptsState.items.length === 0) {
      loadPromptsCache();
    }
    sheet.classList.remove("hidden");
    renderPromptsSheet();
    if (typeof triggerHaptic === "function") triggerHaptic("light");
    fetchPromptsFromGateway();
  }

  function closePromptsSheet() {
    const sheet = document.getElementById("sheet-prompts");
    if (sheet) sheet.classList.add("hidden");
  }

  function initPromptsSheet() {
    const btn = document.getElementById("btn-prompts");
    const sheet = document.getElementById("sheet-prompts");
    const closeBtn = document.getElementById("btn-prompts-close");
    const refreshBtn = document.getElementById("btn-prompts-refresh");

    if (btn && !btn.dataset.promptsBound) {
      btn.dataset.promptsBound = "1";
      btn.addEventListener("click", () => openPromptsSheet());
    }
    if (closeBtn && !closeBtn.dataset.promptsBound) {
      closeBtn.dataset.promptsBound = "1";
      closeBtn.addEventListener("click", () => closePromptsSheet());
    }
    if (refreshBtn && !refreshBtn.dataset.promptsBound) {
      refreshBtn.dataset.promptsBound = "1";
      refreshBtn.addEventListener("click", () => {
        if (typeof triggerHaptic === "function") triggerHaptic("light");
        fetchPromptsFromGateway();
      });
    }
    if (sheet && !sheet.dataset.promptsBound) {
      sheet.dataset.promptsBound = "1";
      sheet.addEventListener("click", (ev) => {
        if (ev.target === sheet) closePromptsSheet();
      });
    }
  }

  window.openPromptsSheet = openPromptsSheet;
  window.closePromptsSheet = closePromptsSheet;

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", initPromptsSheet);
  } else {
    initPromptsSheet();
  }
})();
