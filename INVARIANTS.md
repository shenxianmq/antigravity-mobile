# antigravity-mobile 不变量 · 历史血坑 · 诊断入口

## 不可破不变量
1. 严禁主动触碰 `android/`（不改业务、不跑 Gradle、不编 APK）；日常只维护 Go 网关（`cmd/`, `internal/`）、`web/` 与 `ios/`。
2. 安装本机 `~/.local/bin/mgy` 必须走 `make install-local` 原子替换 + 固定证书 `Shenxian Local Code Signing`（防 Apple Silicon SIGKILL 与 TCC 失效）。
3. 严禁对 `ios/DerivedData/` 做无过滤全盘搜索；Web 端必须昼夜双主题（`data-theme`）+ 桌面/移动双视口实拍保真。

## 历史高频血坑（近 15 天返工教训）
- **改完未验活**：改完 Go 网关必须 `make install-local` 并重启 `com.multigravity.gateway` 实测生效，禁留旧进程。
- **Web 昼夜与窄屏溢出**：`web/index.html` 与 `style.css` 严禁浅色发灰/低对比、弹窗暗遮罩或移动端横向溢出。
- **单测绿误判页面正常**：改 `web/` 后必须跑 `make ui-verify` 实拍验真，绝不只看语法或单测交卷。

## 一眼诊断与验真入口
- 完整验收：`make verify` ｜ 10 秒 Web 昼夜/双视口快验：`make ui-verify` ｜ 连真网关：`make ui-verify-live LIVE_URL=http://127.0.0.1:58900`
- 一眼诊断：`make diag`（查签名、launchd 活态与 `.cache/ui-verify/report.json` 摘要）
