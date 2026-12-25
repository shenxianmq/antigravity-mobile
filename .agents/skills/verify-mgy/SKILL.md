---
name: verify-mgy
description: "Drive and prove antigravity-mobile (MGY) Web UI behavior on an isolated local instance (search, chat detail, settings/theme, new conversation sheet) plus dual-theme visual checks. Use before finishing MGY web UI changes or during Jishuang UI/UX review."
---

# Verify MGY (`antigravity-mobile` Web UI)

Project-local verification skill for the `antigravity-mobile` (MGY) Web/PWA surface (`web/`). Always skip `android/` unless explicitly requested. Read [`features/README.md`](features/README.md) before driving individual journeys.

> **Environment:** Python `/Users/shenxian/Python/envs/shencode/bin/python` · Harness `.agents/skills/verify-mgy/scripts/verify_mgy.py` · Central dual-theme engine `/Users/shenxian/.gemini/config/scripts/ui_verify.py` + `.verify.toml`.

## Launch

Start an isolated verification server serving `web/` with offline mock RPCs (`scripts/ui_verify_mock.py`) on a free loopback port. It never touches the live gateway on port `58900` or `~/.multigravity/`:

```bash
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py launch
```

- **Ready signal:** exits `0` and prints JSON with `"ok": true`, `"pid"`, `"base_url"`, and `"version": "2.9.0-verify"` (verified live against `GET /api/v1/version`). State is recorded in `/tmp/verify-mgy-instance.json` (override with `--state-file` for parallel runs).
- **Live gateway mode (optional):** if you need to test against a real running gateway instead of the offline mock, skip `launch` and pass `--live http://127.0.0.1:58900` to `doctor`, `visual`, or `drive`. Never run destructive mutations against a live gateway.
- **Teardown:** always run the Cleanup command below after finishing or after any failed attempt.

## Doctor

Run this read-only check before driving or whenever a run behaves unexpectedly:

```bash
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py doctor
```

Passes only when: recorded PID is alive, `GET /api/v1/version` returns `200`, `GET /` serves `#view-conversations`, `.verify.toml` + central `ui_verify.py` exist, and Playwright/Chrome are importable. For a live gateway, pass `--live http://127.0.0.1:58900`.

## Drive

1. **Dual-theme × dual-viewport visual & DOM assertions** (8 hard assertions via central `ui_verify.py`: zero JS/HTTP errors, no blank screen, dark/light luminance & delta, text contrast, zero dirty backdrop/white-fog, zero horizontal overflow, focus/blur border & hover probes):

```bash
RUN_DIR=".cache/verify-mgy/$(date +%Y%m%d-%H%M%S)"
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py visual --out "$RUN_DIR/visual"
```

2. **User-facing interactive journeys** (drives real DOM controls via Playwright on the launched instance):

```bash
# Drive all mapped features
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive all --out "$RUN_DIR/drive"

# Or drive one specific feature from features/
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive conversations-search --out "$RUN_DIR/drive"
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive open-chat-and-back --out "$RUN_DIR/drive"
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive settings-and-theme --out "$RUN_DIR/drive"
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive new-conversation-sheet --out "$RUN_DIR/drive"
```

Add `--viewport desktop` or `--theme light` to vary viewport/initial theme. See [`features/README.md`](features/README.md) for the complete user-POV journey contracts.

## Evidence

Proof artifacts live under `.cache/verify-mgy/<run-id>/` (gitignored via `.cache/`):

- `visual/report.json` + `visual/conversations-{dark,light}-{desktop,mobile}.png`: dual-theme pixel luminance, contrast, overflow, and probe metrics.
- `drive/drive-report.json` + step screenshots (`*-01-*.png`, `*-02-*.png`, ...): action-by-action trace and observable DOM/state before and after each user action.

Proof standards:
- Exercise real user controls (`#conv-search`, `.conv-card`, `#btn-back`, `#btn-settings`, `#settings-theme-mode-seg`, `#btn-new`), never internal JS setters.
- Capture both the action and its observable resulting state (e.g. search filter + empty state + restored list; theme attribute + `localStorage` + visible light UI).
- Offline mock (`scripts/ui_verify_mock.py`) only replaces the upstream gateway/language-server HTTP boundary; real frontend HTML/CSS/JS bundles (`web/css/*`, `web/js/*`) are served as-is. Any live-only behavior (WebSocket streaming, real Antigravity upstream pairing) remains unverified in offline mock mode and must be reported explicitly if needed.

## Cleanup

Stop only the PID recorded in `/tmp/verify-mgy-instance.json` (never `pkill` by process name), remove the temporary state/log files, and verify proof artifacts survived:

```bash
/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py cleanup --verify-evidence "$RUN_DIR"
```

Cleanup must exit `0` with `"process_exited": true`, `"state_removed": true`, and `"evidence_preserved.file_count" > 0`.

## Helpers

- [`.agents/skills/verify-mgy/scripts/verify_mgy.py`](scripts/verify_mgy.py): executable Python CLI (`launch`, `doctor`, `visual`, `drive`, `cleanup`). Invocation shown verbatim in the sections above.
- [`scripts/ui_verify_mock.py`](../../../scripts/ui_verify_mock.py): offline asset bundler + mock HTTP boundary for `web/`.
- [`/Users/shenxian/.gemini/config/scripts/ui_verify.py`](/Users/shenxian/.gemini/config/scripts/ui_verify.py): central dual-theme Playwright + PIL visual assertion engine configured by [`.verify.toml`](../../../.verify.toml).
