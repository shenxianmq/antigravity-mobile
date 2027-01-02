// AGY Plus 素笺（双向同步桌面端 notes.json）
(function () {
  const NOTES_CACHE_KEY = "mgy_agy_plus_notes_v1";

  const notesState = {
    available: true,
    settings: { autoArchiveOnUse: true },
    activeCount: 0,
    archivedCount: 0,
    items: [],
    tab: "active",
    query: "",
    draft: "",
    editingId: "",
    editingText: "",
    loading: false,
    error: "",
  };

  function escapeNotesHtml(str) {
    return String(str || "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function formatRelativeTime(ts) {
    const diffSec = Math.max(0, Math.floor((Date.now() - Number(ts || 0)) / 1000));
    if (diffSec < 60) return "刚刚";
    if (diffSec < 3600) return `${Math.floor(diffSec / 60)}分钟前`;
    if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}小时前`;
    return `${Math.floor(diffSec / 86400)}天前`;
  }

  function getActiveComposerInput() {
    const mainInput = document.getElementById("chat-input");
    return window.Phase3?.isComposerExpanded
      ? document.getElementById("composer-expand-textarea") || mainInput
      : mainInput;
  }

  function readMainDraft() {
    const el = getActiveComposerInput();
    return el ? String(el.value || "").trim() : "";
  }

  function clearMainDraft() {
    const mainInput = document.getElementById("chat-input");
    const activeInput = getActiveComposerInput();
    if (activeInput) {
      activeInput.value = "";
      activeInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    if (mainInput && mainInput !== activeInput) {
      mainInput.value = "";
      mainInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
  }

  function appendToMainInput(text, shouldSend) {
    const mainInput = document.getElementById("chat-input");
    const activeInput = getActiveComposerInput();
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
      try { activeInput.setSelectionRange(next.length, next.length); } catch (_) {}
    }
    if (shouldSend) {
      setTimeout(() => {
        const sendBtn = document.getElementById("btn-send");
        if (sendBtn && !sendBtn.disabled) sendBtn.click();
      }, 40);
    }
  }

  function applySnapshot(data) {
    if (!data || typeof data !== "object") return;
    notesState.available = data.available !== false;
    notesState.settings = {
      autoArchiveOnUse: data.settings?.autoArchiveOnUse !== false,
    };
    notesState.items = Array.isArray(data.items) ? data.items : [];
    notesState.activeCount =
      typeof data.activeCount === "number"
        ? data.activeCount
        : notesState.items.filter((i) => !i.usedAt).length;
    notesState.archivedCount =
      typeof data.archivedCount === "number"
        ? data.archivedCount
        : notesState.items.filter((i) => Boolean(i.usedAt)).length;
    notesState.error = data.error ? String(data.error) : "";
    try {
      localStorage.setItem(NOTES_CACHE_KEY, JSON.stringify({
        available: notesState.available,
        settings: notesState.settings,
        activeCount: notesState.activeCount,
        archivedCount: notesState.archivedCount,
        items: notesState.items,
      }));
    } catch (_) {}
    syncNotesChipBadge();
  }

  function loadNotesCache() {
    try {
      const raw = localStorage.getItem(NOTES_CACHE_KEY);
      if (!raw) return;
      applySnapshot(JSON.parse(raw));
    } catch (_) {}
  }

  function syncNotesChipBadge() {
    const btn = document.getElementById("btn-notes");
    const badge = document.getElementById("notes-chip-badge");
    if (!btn || !badge) return;
    const count = notesState.activeCount;
    btn.classList.toggle("has-items", count > 0);
    if (count > 0) {
      badge.textContent = count > 99 ? "99+" : String(count);
      badge.classList.remove("hidden");
    } else {
      badge.textContent = "";
      badge.classList.add("hidden");
    }
  }

  async function fetchNotesFromGateway() {
    notesState.loading = true;
    try {
      const resp = await fetch("/gateway/notes", { cache: "no-store" });
      if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
      applySnapshot(await resp.json());
    } catch (err) {
      notesState.error = `同步素笺失败：${err?.message || err}`;
    } finally {
      notesState.loading = false;
      const sheet = document.getElementById("sheet-notes");
      if (sheet && !sheet.classList.contains("hidden")) renderNotesSheet();
    }
  }

  async function createNoteOnGateway(content) {
    const text = String(content || "").trim();
    if (!text) return false;
    try {
      const resp = await fetch("/gateway/notes", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ content: text }),
        cache: "no-store",
      });
      if (!resp.ok) throw new Error(await resp.text());
      applySnapshot(await resp.json());
      if (notesState.tab === "archived") notesState.tab = "active";
      renderNotesSheet();
      return true;
    } catch (err) {
      notesState.error = `保存失败：${err?.message || err}`;
      renderNotesSheet();
      return false;
    }
  }

  async function performNoteAction(payload) {
    try {
      const resp = await fetch("/gateway/notes/action", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
        cache: "no-store",
      });
      if (!resp.ok) throw new Error(await resp.text());
      applySnapshot(await resp.json());
      renderNotesSheet();
      return true;
    } catch (err) {
      notesState.error = `操作失败：${err?.message || err}`;
      renderNotesSheet();
      return false;
    }
  }

  function filteredItems() {
    const base = notesState.items.filter((it) =>
      notesState.tab === "archived" ? Boolean(it.usedAt) : !it.usedAt
    );
    const q = notesState.query.trim().toLowerCase();
    if (!q) return base;
    return base.filter(
      (it) =>
        String(it.content || "").toLowerCase().includes(q) ||
        String(it.workspace || "").toLowerCase().includes(q)
    );
  }

  function renderNotesSheet() {
    const body = document.getElementById("notes-body");
    if (!body) return;
    const activeEl = document.activeElement;
    const keepFocusId = activeEl && (activeEl.id === "notes-composer-input" || activeEl.id === "notes-search-input") ? activeEl.id : "";
    const selStart = keepFocusId ? activeEl.selectionStart : null;

    const mainDraft = readMainDraft();
    const autoArchive = notesState.settings.autoArchiveOnUse !== false;
    const list = filteredItems();

    let listHtml = "";
    if (notesState.loading && notesState.items.length === 0) {
      listHtml = `<div class="notes-empty">正在同步桌面端素笺…</div>`;
    } else if (list.length === 0) {
      listHtml = `<div class="notes-empty">${
        notesState.query.trim()
          ? "没有匹配的素笺"
          : notesState.tab === "archived"
            ? "已用区还是空的"
            : "随手记下新点子，活干完点一下就填进输入框"
      }</div>`;
    } else {
      listHtml = list
        .map((item) => {
          const isArchived = Boolean(item.usedAt);
          if (notesState.editingId === item.id) {
            return `
              <div class="notes-card" data-note-id="${escapeNotesHtml(item.id)}">
                <textarea class="notes-edit-area" id="notes-edit-area">${escapeNotesHtml(notesState.editingText)}</textarea>
                <div class="notes-card-foot">
                  <span></span>
                  <div class="notes-card-ops">
                    <button type="button" class="notes-op-btn" data-op="edit-cancel">取消</button>
                    <button type="button" class="notes-submit-btn" data-op="edit-save" data-id="${escapeNotesHtml(item.id)}">保存</button>
                  </div>
                </div>
              </div>
            `;
          }
          const pinBadge = item.pinned && !isArchived ? `<span class="notes-pin-badge">置顶</span>` : "";
          const wsBadge = item.workspace ? `<span class="notes-ws-badge">${escapeNotesHtml(item.workspace)}</span>` : "";
          const timeText = formatRelativeTime(isArchived ? item.usedAt : item.createdAt);
          const opsHtml = isArchived
            ? `
                <button type="button" class="notes-op-btn" data-op="restore" data-id="${escapeNotesHtml(item.id)}">放回</button>
                <button type="button" class="notes-op-btn danger" data-op="delete" data-id="${escapeNotesHtml(item.id)}">删除</button>
              `
            : `
                <button type="button" class="notes-op-btn" data-op="send" data-id="${escapeNotesHtml(item.id)}">直发</button>
                <button type="button" class="notes-op-btn" data-op="pin" data-id="${escapeNotesHtml(item.id)}">${item.pinned ? "取消置顶" : "置顶"}</button>
                <button type="button" class="notes-op-btn" data-op="edit" data-id="${escapeNotesHtml(item.id)}">编辑</button>
                <button type="button" class="notes-op-btn" data-op="archive" data-id="${escapeNotesHtml(item.id)}">已用</button>
              `;
          return `
            <div class="notes-card${isArchived ? " archived" : ""}" data-note-id="${escapeNotesHtml(item.id)}">
              <div class="notes-card-text">${escapeNotesHtml(item.content)}</div>
              <div class="notes-card-foot">
                <div class="notes-card-meta">${pinBadge}${wsBadge}<span>${timeText}</span></div>
                <div class="notes-card-ops">${opsHtml}</div>
              </div>
            </div>
          `;
        })
        .join("");
    }

    const errHtml = notesState.error
      ? `<div class="notes-empty" style="padding:8px 10px;color:#e5484d;opacity:1;">${escapeNotesHtml(notesState.error)}</div>`
      : "";

    body.innerHTML = `
      ${errHtml}
      <div class="notes-composer">
        <textarea id="notes-composer-input" class="notes-composer-input" placeholder="记下新想法…（Enter 存入，Shift+Enter 换行）">${escapeNotesHtml(notesState.draft)}</textarea>
        <div class="notes-composer-foot">
          <div class="notes-composer-actions">
            <button id="btn-notes-capture" type="button" class="notes-pill-btn"${mainDraft ? "" : " disabled"}>收草稿</button>
            <button id="btn-notes-auto-archive" type="button" class="notes-pill-btn${autoArchive ? " active" : ""}">用后即清：${autoArchive ? "开" : "关"}</button>
          </div>
          <button id="btn-notes-submit" type="button" class="notes-submit-btn"${notesState.draft.trim() ? "" : " disabled"}>存入</button>
        </div>
      </div>
      <div class="notes-toolbar">
        <div class="notes-tabs">
          <button type="button" class="notes-tab${notesState.tab === "active" ? " active" : ""}" data-tab="active">待用 (${notesState.activeCount})</button>
          <button type="button" class="notes-tab${notesState.tab === "archived" ? " active" : ""}" data-tab="archived">已用 (${notesState.archivedCount})</button>
        </div>
        <div class="notes-composer-actions">
          <input id="notes-search-input" class="notes-search-input" type="search" placeholder="筛选…" value="${escapeNotesHtml(notesState.query)}" />
          ${
            notesState.tab === "archived" && notesState.archivedCount > 0
              ? `<button id="btn-notes-clear-archived" type="button" class="notes-pill-btn">清空</button>`
              : ""
          }
        </div>
      </div>
      <div class="notes-list">${listHtml}</div>
    `;

    const inputEl = body.querySelector("#notes-composer-input");
    const submitBtn = body.querySelector("#btn-notes-submit");
    if (inputEl) {
      inputEl.addEventListener("input", () => {
        notesState.draft = inputEl.value;
        if (submitBtn) submitBtn.disabled = !notesState.draft.trim();
      });
      inputEl.addEventListener("keydown", (ev) => {
        if (ev.isComposing || ev.keyCode === 229) return;
        if (ev.key === "Enter" && !ev.shiftKey) {
          ev.preventDefault();
          const val = inputEl.value.trim();
          if (!val) return;
          notesState.draft = "";
          void createNoteOnGateway(val);
        }
      });
    }
    if (submitBtn) {
      submitBtn.addEventListener("click", () => {
        const val = notesState.draft.trim();
        if (!val) return;
        notesState.draft = "";
        void createNoteOnGateway(val);
      });
    }

    const captureBtn = body.querySelector("#btn-notes-capture");
    if (captureBtn) {
      captureBtn.addEventListener("click", async () => {
        const draft = readMainDraft();
        if (!draft) return;
        const ok = await createNoteOnGateway(draft);
        if (ok) {
          clearMainDraft();
          renderNotesSheet();
        }
      });
    }

    const autoBtn = body.querySelector("#btn-notes-auto-archive");
    if (autoBtn) {
      autoBtn.addEventListener("click", () => {
        const nextVal = !(notesState.settings.autoArchiveOnUse !== false);
        void performNoteAction({ action: "set_settings", autoArchiveOnUse: nextVal });
      });
    }

    body.querySelectorAll(".notes-tab").forEach((btn) => {
      btn.addEventListener("click", () => {
        notesState.tab = btn.getAttribute("data-tab") || "active";
        notesState.editingId = "";
        renderNotesSheet();
      });
    });

    const searchInput = body.querySelector("#notes-search-input");
    if (searchInput) {
      searchInput.addEventListener("input", () => {
        notesState.query = searchInput.value || "";
        renderNotesSheet();
      });
    }

    const clearBtn = body.querySelector("#btn-notes-clear-archived");
    if (clearBtn) {
      clearBtn.addEventListener("click", () => {
        void performNoteAction({ action: "clear_archived" });
      });
    }

    const editArea = body.querySelector("#notes-edit-area");
    if (editArea) {
      editArea.focus();
      editArea.addEventListener("input", () => {
        notesState.editingText = editArea.value;
      });
    }

    body.querySelectorAll(".notes-card").forEach((card) => {
      const id = card.getAttribute("data-note-id");
      const item = notesState.items.find((x) => x.id === id);
      if (!item || notesState.editingId === id) return;
      card.addEventListener("click", (ev) => {
        if (ev.target && ev.target.closest && ev.target.closest(".notes-op-btn, .notes-submit-btn")) return;
        const isArchived = Boolean(item.usedAt);
        if (!isArchived && notesState.settings.autoArchiveOnUse !== false) {
          void performNoteAction({ action: "use", id: item.id, archive: true });
        }
        closeNotesSheet();
        appendToMainInput(item.content, false);
        if (typeof triggerHaptic === "function") triggerHaptic("light");
      });
    });

    body.querySelectorAll("[data-op]").forEach((btn) => {
      btn.addEventListener("click", (ev) => {
        ev.stopPropagation();
        const op = btn.getAttribute("data-op");
        const id = btn.getAttribute("data-id");
        const item = notesState.items.find((x) => x.id === id);
        if (op === "edit-cancel") {
          notesState.editingId = "";
          notesState.editingText = "";
          renderNotesSheet();
          return;
        }
        if (op === "edit-save" && id) {
          const text = notesState.editingText.trim();
          if (!text) return;
          notesState.editingId = "";
          notesState.editingText = "";
          void performNoteAction({ action: "update", id, content: text });
          return;
        }
        if (!item) return;
        if (op === "send") {
          if (!item.usedAt && notesState.settings.autoArchiveOnUse !== false) {
            void performNoteAction({ action: "use", id: item.id, archive: true });
          }
          closeNotesSheet();
          appendToMainInput(item.content, true);
        } else if (op === "pin") {
          void performNoteAction({ action: "update", id: item.id, pinned: !item.pinned });
        } else if (op === "edit") {
          notesState.editingId = item.id;
          notesState.editingText = item.content;
          renderNotesSheet();
        } else if (op === "archive") {
          void performNoteAction({ action: "archive", id: item.id });
        } else if (op === "restore") {
          void performNoteAction({ action: "restore", id: item.id });
        } else if (op === "delete") {
          void performNoteAction({ action: "delete", id: item.id });
        }
      });
    });

    if (keepFocusId) {
      const target = body.querySelector(`#${keepFocusId}`);
      if (target) {
        target.focus();
        if (typeof selStart === "number" && typeof target.setSelectionRange === "function") {
          try { target.setSelectionRange(selStart, selStart); } catch (_) {}
        }
      }
    }
  }

  function openNotesSheet() {
    const sheet = document.getElementById("sheet-notes");
    if (!sheet) return;
    if (notesState.items.length === 0) loadNotesCache();
    notesState.editingId = "";
    notesState.error = "";
    sheet.classList.remove("hidden");
    renderNotesSheet();
    if (typeof triggerHaptic === "function") triggerHaptic("light");
    void fetchNotesFromGateway();
  }

  function closeNotesSheet() {
    const sheet = document.getElementById("sheet-notes");
    if (sheet) sheet.classList.add("hidden");
  }

  function initNotesSheet() {
    loadNotesCache();
    syncNotesChipBadge();
    const btn = document.getElementById("btn-notes");
    const sheet = document.getElementById("sheet-notes");
    const closeBtn = document.getElementById("btn-notes-close");
    const refreshBtn = document.getElementById("btn-notes-refresh");

    if (btn && !btn.dataset.notesBound) {
      btn.dataset.notesBound = "1";
      btn.addEventListener("click", () => openNotesSheet());
    }
    if (closeBtn && !closeBtn.dataset.notesBound) {
      closeBtn.dataset.notesBound = "1";
      closeBtn.addEventListener("click", () => closeNotesSheet());
    }
    if (refreshBtn && !refreshBtn.dataset.notesBound) {
      refreshBtn.dataset.notesBound = "1";
      refreshBtn.addEventListener("click", () => {
        if (typeof triggerHaptic === "function") triggerHaptic("light");
        void fetchNotesFromGateway();
      });
    }
    if (sheet && !sheet.dataset.notesBound) {
      sheet.dataset.notesBound = "1";
      sheet.addEventListener("click", (ev) => {
        if (ev.target === sheet) closeNotesSheet();
      });
    }
    void fetchNotesFromGateway();
  }

  window.openNotesSheet = openNotesSheet;
  window.closeNotesSheet = closeNotesSheet;

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", initNotesSheet);
  } else {
    initNotesSheet();
  }
})();
