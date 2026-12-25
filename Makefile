.PHONY: verify ui-verify ui-verify-live diag build run test clean tmux-start tmux-stop pair list clear clear-all install-local

PYTHON := /Users/shenxian/Python/envs/shencode/bin/python
UI_VERIFY := /Users/shenxian/.gemini/config/scripts/ui_verify.py
UI_REDLINES := /Users/shenxian/.gemini/config/scripts/check_ui_redlines.py
LIVE_URL ?=

BIN_NAME := mgy
# Optional untracked local overrides (e.g. CODESIGN_IDENTITY, VERSION). Never commit personal certificate names.
-include Makefile.local

# Version derives from the latest v* git tag (leading 'v' stripped); falls back to the default baked into main.go.
VERSION ?= $(shell git describe --tags --match 'v[0-9]*' --abbrev=0 2>/dev/null | sed 's/^v//')
LDFLAGS := -s -w $(if $(VERSION),-X 'main.Version=$(VERSION)')
ifeq ($(OS),Windows_NT)
  BIN_NAME := mgy.exe
endif

# With a stable identity the designated requirement is identifier + certificate (not the per-build CDHash),
# so macOS TCC grants (e.g. Downloads) survive rebuilds. Empty = ad-hoc signing.
CODESIGN_IDENTITY ?= $(MGY_CODESIGN_IDENTITY)
CODESIGN_IDENTIFIER ?= com.multigravity.gateway

# $(call codesign_bin,<path>)
define codesign_bin
$(if $(strip $(CODESIGN_IDENTITY)),codesign --force --sign "$(CODESIGN_IDENTITY)" --identifier "$(CODESIGN_IDENTIFIER)" $(1),codesign -s - -f $(1) 2>/dev/null || true)
endef

# Build the unified single binary with embedded web assets
build:
	@mkdir -p bin
	go build -ldflags="$(LDFLAGS)" -o bin/$(BIN_NAME) ./cmd/gateway
ifeq ($(OS),Windows_NT)
	@echo Build complete: bin/$(BIN_NAME)
else
	@ln -sf mgy bin/gateway
	@$(call codesign_bin,bin/mgy)
	@echo "Build complete: bin/mgy (symlinked as bin/gateway)"
endif

# Build for Linux x86_64
build-linux:
	@mkdir -p bin
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o bin/mgy-linux-amd64 ./cmd/gateway
	@echo "Build complete: bin/mgy-linux-amd64"


# Install mgy to user PATH for quick local testing
install-local: build
ifeq ($(OS),Windows_NT)
	@powershell -ExecutionPolicy Bypass -File scripts/install.ps1
else
	@mkdir -p $(HOME)/.local/bin
	@# Atomic replace: never cp/codesign a Mach-O in place (a running mgy would be SIGKILLed on Apple Silicon).
	@tmp="$(HOME)/.local/bin/.mgy.tmp.$$$$"; \
	cp bin/mgy "$$tmp" && { $(call codesign_bin,"$$tmp"); } && mv -f "$$tmp" $(HOME)/.local/bin/mgy \
	  || { rc=$$?; rm -f "$$tmp"; echo "install-local failed" >&2; exit $$rc; }
	@echo "Installed mgy to $(HOME)/.local/bin/mgy"
endif

# ==============================================================================
# 本地前台运行网关 (make run)
#
# 启动项参数配置说明 (可在执行 make run 时通过环境变量或参数传入覆盖):
#
# 1. 命令行参数 (CLI Flags):
#    -port <端口号>        : 网关服务 HTTP/WebSocket 监听端口，默认 58900 (支持环境变量: MULTIGRAVITY_PORT / GATEWAY_PORT)
#    -host <主机/IP>       : 监听地址，默认 "" 监听本机所有 IPv4 接口 (0.0.0.0)；
#                            若设为 127.0.0.1 则仅限本机访问 (支持环境变量: MULTIGRAVITY_HOST / GATEWAY_HOST)
#    -qr=<true|false>     : 启动时是否在控制台默认打印一次客户端配对二维码，默认 true (可通过 -qr=false 关闭)
#    -poll <秒数>          : 探测本地 Antigravity 实例与健康检查的轮询间隔秒数，默认 5 秒
#    -ddns <域名/IP>       : 公网 DDNS 域名或固定 IP 地址 (支持环境变量: DDNS_HOST)
#
# 2. 常用环境变量 (推荐在 ~/.multigravity/.env 或项目根目录 .env 中按需配置):
#    APNS_ENABLED         : 是否启用 iOS 原生 APNs 推送与灵动岛远程更新 (默认 1 开启, 0 关闭)
#    CF_TUNNEL_ENABLED    : 是否启用 Cloudflare Tunnel 穿透通道 (默认 1 开启, 0 关闭)
#    CF_WORKER_URL        : Cloudflare Worker 调度服务器地址 (默认 https://dispatcher.multigravity.app)
#    CF_TUNNEL_TOKEN      : 自定义 Cloudflare Tunnel Token (若不使用动态调度)
#    MULTIGRAVITY_ADMIN_TOKEN: 管理员特权密钥 (外网访问时用于鉴权与管理设备，留空则自动生成)
#    AUTH_STORE_PATH      : 设备凭据持久化存储路径 (默认 ~/.multigravity/auth_store.json)
#
# 常见运行方式示例:
#    make run                           # 默认启动，监听 58900 端口，并默认打印一次配对二维码
#    make run PORT=58901                # 自定义监听端口为 58901
#    make run ARGS="-qr=false"          # 启动网关但不打印配对二维码
#    make run ARGS="-host 127.0.0.1"    # 仅限本机 loopback 访问
# ==============================================================================
PORT ?= 58900
ARGS ?=

# Preserve repo-root .env for local Make dev targets when MULTIGRAVITY_ENV is unset
# (LoadDotEnv no longer auto-loads arbitrary CWD ./.env by default).
ifeq ($(strip $(MULTIGRAVITY_ENV)),)
  ifneq ($(wildcard $(CURDIR)/.env),)
    run pair list clear-all clear: export MULTIGRAVITY_ENV := $(CURDIR)/.env
  endif
endif

run: build
	./bin/mgy -port $(PORT) $(ARGS)

# Run all unit and integration tests
test:
	go test -v ./cmd/... ./internal/...

# 一键完整验真闸门（Go 网关 + Web 静态红线 + 10 秒昼夜/双视口实拍；严守不碰 android/）
verify:
	go vet ./cmd/... ./internal/...
	go test -short ./cmd/... ./internal/...
	@CHANGED=$$(git status --porcelain web/ | awk '{print $$NF}' | grep -E '\.(html|css|js|mjs)$$' || true); \
	if [ -n "$$CHANGED" ]; then \
		echo "[redlines] 检查本轮变更 web/ 文件..."; \
		$(PYTHON) $(UI_REDLINES) $$CHANGED; \
	else \
		echo "[redlines] 无 web/ 变更，跳过增量静态红线"; \
	fi
	$(PYTHON) $(UI_VERIFY) --config .verify.toml

# 10 秒昼夜双主题 + 桌面/移动双视口无头实拍验真
ui-verify:
	$(PYTHON) $(UI_VERIFY) --config .verify.toml

# 直连运行中真网关实弹验真: make ui-verify-live LIVE_URL=http://127.0.0.1:58900
ui-verify-live:
	@test -n "$(LIVE_URL)" || (echo "请传入 LIVE_URL，例如: make ui-verify-live LIVE_URL=http://127.0.0.1:58900" && exit 2)
	$(PYTHON) $(UI_VERIFY) --config .verify.toml --live "$(LIVE_URL)"

# 一眼诊断：查本地安装二进制签名、launchd 活态与最近 UI 验真报告
diag:
	@echo "=== 1. Git 与本地 mgy 二进制 ==="
	@git status -sb
	@test -f $(HOME)/.local/bin/mgy && (ls -lh $(HOME)/.local/bin/mgy && codesign -dv $(HOME)/.local/bin/mgy 2>&1 | grep -E 'Identifier=|Authority=' | head -n 4) || echo "(未安装 ~/.local/bin/mgy)"
	@echo "=== 2. launchd 服务状态 ==="
	@launchctl list 2>/dev/null | grep -i multigravity || echo "(未加载 com.multigravity.gateway)"
	@echo "=== 3. 最近一次 UI 验真摘要 ==="
	@$(PYTHON) -c 'import json, pathlib; p = pathlib.Path(".cache/ui-verify/report.json"); d = json.loads(p.read_text()) if p.is_file() else None; print("尚无报告，请先跑 make ui-verify" if not d else "status=%s head=%s elapsed=%ss cases=%s/%s fails=%s" % ("PASS" if d["passed"] else "FAIL", d["git_head"], d["elapsed_s"], d["passed_cases"], d["total_cases"], len(d["failures"])))'

# Clean artifacts
clean:
	rm -rf bin dist build ios/build ios/DerivedData android/build android/app/build logs/*.log

# Launch gateway in a detached tmux session with log tee
tmux-start: build
	@mkdir -p logs
	@./scripts/tmux-start.sh

# Stop the tmux session
tmux-stop:
	@./scripts/tmux-stop.sh

# Display a fresh pairing QR code and URI in the terminal
pair: build
	@./bin/mgy pair

# List all paired mobile devices (works online & offline)
list: build
	@./bin/mgy list

# Clear paired devices (supports: make clear all, make clear-all, make clear)
clear-all: build
	@./bin/mgy clear all

clear: build
	@./bin/mgy clear $(if $(DEVICE),$(DEVICE),$(filter-out clear,$(MAKECMDGOALS)))

# Prevent make error when user executes `make clear all`
ifeq (clear,$(firstword $(MAKECMDGOALS)))
  all:
	@:
endif

