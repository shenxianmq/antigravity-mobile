# Settings sheet and theme switching

Settings lets a user open the configuration sheet from the top bar, search for settings items, switch between Dark and Light appearance modes with immediate visual and persisted effect, and close back to the main screen.

## Sub-features

- `settings-open` opens the modal settings sheet (`role="dialog"`, `aria-label="设置"`).
- `settings-search` filters settings rows via `#settings-search-input` while keeping matching sections visible.
- `settings-theme-switch` switches between Dark and Light appearance via `#settings-theme-mode-seg` and persists `antigravity_theme`.
- `settings-close` dismisses the sheet via the Done (`完成`) button.

## How to get to it (user POV)

- Tap the gear icon (`设置`, `#btn-settings`) at the top-left of the navigation bar.
- Type a keyword in `搜索设置项…` (`#settings-search-input`) to filter rows.
- Tap `浅色` or `深色` in the `外观模式` segmented control (`#settings-theme-mode-seg`).
- Tap `完成` (`#btn-sheet-settings-close`) to close Settings.

## Driving it with verify_mgy.py

Preconditions:

- Isolated instance is launched and `verify_mgy.py doctor` returns `"ok": true`.
- Browser starts in `dark` theme with `antigravity_language=zh-CN`.

- **Run settings & theme journey.** Run `/Users/shenxian/Python/envs/shencode/bin/python .agents/skills/verify-mgy/scripts/verify_mgy.py drive settings-and-theme --out .cache/verify-mgy/manual/drive`. Command exits `0` with `"passed": true`.
- **Open and filter.** Steps `open-settings` and `search-settings` tap `#btn-settings`, verify `#sheet-settings` is visible (`settings-theme-01-open-dark.png`), type `外观` in `#settings-search-input`, confirm `#settings-theme-mode-seg` remains visible, then clear the search filter.
- **Switch to Light theme.** Step `switch-to-light` taps `button[data-theme-mode="light"]`; `document.documentElement.getAttribute("data-theme")` and `localStorage.getItem("antigravity_theme")` both become `"light"`, and `settings-theme-02-switched-light.png` captures the light sheet.
- **Close and restore.** Step `close-settings` taps `#btn-sheet-settings-close` and captures the light main screen (`settings-theme-03-closed-light.png`); step `restore-dark` reopens Settings, switches back to `dark`, and closes cleanly.

## Gotchas

- Long-pressing `#btn-settings` triggers a different shortcut; always use a normal click/tap.
- Pairing actions and upstream launch/stop buttons inside Settings interact with a real macOS host gateway and are not exercised in offline mock mode.
