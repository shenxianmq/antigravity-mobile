# MGY Web UI verification map

This directory is the maintained source for verifying user-facing behavior of the `antigravity-mobile` (MGY) Web UI (`web/`). Read this index before driving the app, then follow the matching feature file.

## Baseline preconditions

- Launch an isolated local MGY instance via `.agents/skills/verify-mgy/scripts/verify_mgy.py launch` (binds a free `127.0.0.1` port; never touches live port `58900`).
- Offline mock seeds two conversations: `沈府验真底座联调验证` (`mock-conv-1`, workspace `antigravity-mobile`) and `移动端昼夜双主题回归检查` (`mock-conv-2`, workspace `Symedia-FrontEnd`), plus two discovered workspaces for the new-conversation sheet.
- Run `verify_mgy.py doctor` and require `"ok": true` before driving.
- Never drive an instance that was not started by this verification run unless explicitly asked to run read-only checks against `--live`.

## Driving conventions

- Start every feature from the baseline home view (`#view-conversations`) with `antigravity_language=zh-CN`.
- Prefer stable semantic selectors (`aria-label`, `role="dialog"`, explicit IDs like `#conv-search`, `#btn-settings`, `#btn-new`, `data-id`, `data-theme-mode`) over coordinates or fragile DOM depth.
- Pair interactive feature drives with `verify_mgy.py visual` so dark/light luminance, contrast, and overflow assertions cover desktop (`1440x900`) and mobile (`390x844`).
- Restore mutated client preferences (such as switching theme back to dark) before closing the session, and never delete proof artifacts during cleanup.

## Proof and skip reporting

- Capture both the user action and the resulting observable state, not just a single landing screenshot.
- Every run stores `drive/drive-report.json`, step PNGs, and `visual/report.json` + dual-theme PNGs under `.cache/verify-mgy/<run-id>/`.
- Report any live-only precondition (e.g., real Antigravity upstream WebSocket stream, real device pairing, push delivery) as unverified under offline mock rather than claiming coverage.
- Do not report a skipped feature or entry point as verified through a different path.

## Feature entry contract

Each feature file starts with an H1 title and one paragraph describing user-visible behavior, followed by exactly four H2 sections in order:

1. `Sub-features` — short IDs with one line per observable behavior.
2. `How to get to it (user POV)` — user entry points.
3. `Driving it with verify_mgy.py` — starts with `Preconditions:` and pairs each action with its exact command and observable end state.
4. `Gotchas` — traps that can waste or invalidate a run.

Keep internal implementation details out of the map.

## Features

- [Conversations search and filter](./conversations-search.md) covers initial conversation list rendering, keyword filtering, empty state, and one-tap clear/restore.
- [Open chat detail and return](./open-chat-and-back.md) covers opening a conversation card, verifying rendered title and message turns, and returning to the list.
- [Settings sheet and theme switching](./settings-and-theme.md) covers opening Settings, filtering settings items, switching Light/Dark appearance with visible + persisted state, and closing cleanly.
- [New conversation sheet](./new-conversation-sheet.md) covers opening the New Conversation sheet, verifying pure Chat and discovered workspace cards, and dismissing back to the list.
