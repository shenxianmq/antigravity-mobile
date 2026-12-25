# Open chat detail and return

Opening a conversation transitions from the list view into the chat detail view with the conversation title and message history visible, and tapping Back returns cleanly to the list.

## Sub-features

- `chat-open-from-card` opens the selected conversation when a user taps its card.
- `chat-render-messages` displays the dynamic conversation title and both user and assistant messages.
- `chat-back-to-list` navigates back to `#view-conversations` with the list intact.

## How to get to it (user POV)

- From the conversation list, tap any conversation card (for example `沈府验真底座联调验证`).
- From the chat top bar, tap the left chevron Back button (`返回`, `#btn-back`).

## Driving it with verify_mgy.py

Preconditions:

- Isolated instance is launched and `verify_mgy.py doctor` returns `"ok": true`.
- Offline mock provides `GetCascadeTrajectory` steps for `mock-conv-1`.

- **Run open-chat journey.** Run `/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive open-chat-and-back --out .cache/verify-mgy/manual/drive`. Command exits `0` with `"passed": true`.
- **Open conversation card.** Step `open-chat` clicks `.conv-card[data-id="mock-conv-1"]`; `#view-chat` becomes active, `#btn-back` is visible, `#chat-title-text` shows `沈府验真底座联调验证`, `#messages-stream` renders both the user prompt and assistant response, and `open-chat-01-detail.png` is captured.
- **Return to list.** Step `back-to-list` clicks `#btn-back`; `#view-conversations` becomes active again with all seeded conversation cards preserved, and `open-chat-02-back-to-list.png` is captured.

## Gotchas

- On wide desktop split-view layouts, `#view-conversations` and `#view-chat` may appear side by side; test navigation back-button transitions in mobile viewport (`--viewport mobile`, default).
- Offline mock serves static trajectory steps over HTTP RPC without a live WebSocket stream; live streaming updates and sending new messages require a live gateway run.
