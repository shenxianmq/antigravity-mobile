# New conversation sheet

New conversation sheet lets a user open the creation modal from the top bar, see both the pure Chat option and discovered local workspaces, and dismiss the sheet cleanly without creating a stray session.

## Sub-features

- `new-sheet-open` opens the New Conversation modal (`role="dialog"`, `aria-label="新建对话"`).
- `new-sheet-options` renders the pure `Chat` card alongside discovered workspace cards from `/gateway/projects`.
- `new-sheet-dismiss` closes the sheet via `完成` and returns focus to the conversation list.

## How to get to it (user POV)

- From the conversation list top-right bar, tap the `+` button (`新建会话`, `#btn-new`).
- Review the `Chat` card and workspace cards in `#new-projects-list`.
- Tap `完成` (`#btn-sheet-new-close`) to dismiss the sheet.

## Driving it with verify_mgy.py

Preconditions:

- Isolated instance is launched and `verify_mgy.py doctor` returns `"ok": true`.
- Offline mock serves `/gateway/projects` with `antigravity-mobile` and `Symedia-FrontEnd`.

- **Run new-sheet journey.** Run `/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive new-conversation-sheet --out .cache/verify-mgy/manual/drive`. Command exits `0` with `"passed": true`.
- **Open and inspect options.** Step `open-new-sheet` clicks `#btn-new`; `#sheet-new` becomes visible, `#new-projects-list` contains the `data-mode="chat"` card plus at least 2 workspace cards including `antigravity-mobile`, and `new-conv-01-open.png` is captured.
- **Dismiss sheet.** Step `close-new-sheet` clicks `#btn-sheet-new-close`; `#sheet-new` hides and `new-conv-02-closed.png` confirms the list view is back without side effects.

## Gotchas

- If `/gateway/projects` fails or hangs, `#new-projects-list` stays on the spinner (`正在拉取工作区列表...`); verify `doctor` and mock routing if workspace cards do not appear.
- Actually submitting a new workspace session requires a live Antigravity upstream language server and is intentionally not triggered in offline mock mode.
