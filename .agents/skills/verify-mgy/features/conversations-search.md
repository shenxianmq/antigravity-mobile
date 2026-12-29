# Conversations search and filter

Conversations search lets a user filter the conversation list by keyword, see an explicit empty state when nothing matches, and clear the query to restore all conversations.

## Sub-features

- `conv-list-initial` renders the seeded conversations on the home list view.
- `conv-search-match` narrows the visible cards to matching titles and reveals the clear button.
- `conv-search-empty` shows zero cards with a non-empty empty-state message for unmatched queries.
- `conv-search-clear` resets the search input and restores the full conversation list.

## How to get to it (user POV)

- Open MGY at `/` (lands directly on the conversation list `#view-conversations`).
- Tap or focus the search bar (`搜索会话或工作区...`, `#conv-search`).
- Tap the circular clear button (`清空搜索`, `#btn-search-clear`) after typing a query.

## Driving it with verify_mgy.py

Preconditions:

- Isolated instance is launched and `verify_mgy.py doctor` returns `"ok": true`.
- Offline mock seeds `沈府验真底座联调验证` and `移动端昼夜双主题回归检查`.

- **Run full search journey.** Run `/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive conversations-search --out .cache/verify-mgy/manual/drive`. Command exits `0` with `"passed": true`.
- **Initial list check.** Step `initial-list` observes at least 2 `.conv-card` items inside `#conversations-list` and captures `conversations-search-01-initial.png`.
- **Keyword match.** Step `filter-match` fills `#conv-search` with `沈府`; exactly 1 card remains containing `沈府验真底座联调验证`, `#btn-search-clear` becomes visible, and `conversations-search-02-match.png` is captured.
- **Empty state.** Step `filter-empty` fills `#conv-search` with `不存在的火山关键字xyz`; 0 `.conv-card` elements remain while `#conversations-list` still displays visible empty-state text, captured in `conversations-search-03-empty.png`.
- **Clear and restore.** Step `clear-restore` clicks `#btn-search-clear`; `#conv-search` value returns to `""`, card count restores to the initial count, and `conversations-search-04-cleared.png` is captured.

## Gotchas

- The search input ID is `#conv-search` (not `#search-input`).
- Filtering debounces briefly (120ms local filter + 350ms `scheduleContentSearch()` RPC debounce); while content search is loading, `syncNoMatchState(true)` temporarily hides `#conversations-list .no-match-state`, so always wait for `.no-match-state:not(.hidden)` to become visible rather than using a fixed 350ms sleep.
- Full-text content search hits from live `SearchConversations` RPC are not populated in offline mock mode; only title/workspace list filtering is covered offline.
