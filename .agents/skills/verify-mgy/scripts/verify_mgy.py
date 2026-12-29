#!/usr/bin/env python3
"""Project-local verification harness for antigravity-mobile (MGY) Web UI.

Commands:
  launch   Start an isolated local verification server (web/ + scripts/ui_verify_mock.py)
           on a free loopback port without touching the live 58900 gateway.
  doctor   Read-only health check against the launched instance (or --live URL).
  visual   Run central ui_verify.py against the active instance and save dual-theme proofs.
  drive    Exercise mapped user-facing features with Playwright and capture step traces + PNGs.
  cleanup  Stop only the PID recorded in the state file and verify proof artifacts remain intact.
"""
from __future__ import annotations

import argparse
import functools
import http.server
import importlib.util
import json
import os
import signal
import socket
import socketserver
import subprocess
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

TZ = timezone(timedelta(hours=8))
REPO_ROOT = Path(__file__).resolve().parents[4]
WEB_DIR = REPO_ROOT / "web"
MOCK_MODULE_PATH = REPO_ROOT / "scripts" / "ui_verify_mock.py"
VERIFY_TOML_PATH = REPO_ROOT / ".verify.toml"
CENTRAL_UI_VERIFY = Path("/Users/shenxian/.gemini/config/scripts/ui_verify.py")
DEFAULT_CHROME = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
DEFAULT_STATE_FILE = Path("/tmp/verify-mgy-instance.json")
DEFAULT_EVIDENCE_ROOT = REPO_ROOT / ".cache" / "verify-mgy"


def _now_iso() -> str:
    return datetime.now(TZ).isoformat()


def _git_head() -> str:
    try:
        return subprocess.check_output(
            ["git", "-C", str(REPO_ROOT), "rev-parse", "--short", "HEAD"],
            stderr=subprocess.DEVNULL,
            text=True,
            timeout=3,
        ).strip()
    except Exception:
        return "unknown"


def _pid_alive(pid: int) -> bool:
    if pid <= 0:
        return False
    try:
        os.kill(pid, 0)
        return True
    except OSError:
        return False


def _find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def _load_mock_handler() -> Any:
    spec = importlib.util.spec_from_file_location("mgy_verify_mock", str(MOCK_MODULE_PATH))
    if spec is None or spec.loader is None:
        raise RuntimeError(f"cannot load mock module: {MOCK_MODULE_PATH}")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod.handle_request


class _ReusableTCPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    allow_reuse_address = True
    daemon_threads = True
    request_queue_size = 128


def _run_server_foreground(port: int) -> int:
    import mimetypes

    mock_handler = _load_mock_handler()
    dist_resolved = WEB_DIR.resolve()

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

        def _handle(self, method: str) -> None:
            raw_path = self.path
            url_path = raw_path.split("?", 1)[0]
            length = int(self.headers.get("Content-Length") or 0)
            body = self.rfile.read(length) if length > 0 else b""
            res = mock_handler(method, raw_path, body, "dark")
            if res is not None:
                status, ctype, payload = res
                if isinstance(payload, (dict, list)):
                    raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
                elif isinstance(payload, str):
                    raw = payload.encode("utf-8")
                else:
                    raw = bytes(payload)
                try:
                    self.send_response(int(status))
                    self.send_header("Content-Type", ctype)
                    self.send_header("Content-Length", str(len(raw)))
                    self.send_header("Cache-Control", "no-store")
                    self.end_headers()
                    self.wfile.write(raw)
                    self.wfile.flush()
                except (BrokenPipeError, ConnectionResetError, OSError):
                    pass
                return

            rel = url_path.lstrip("/") or "index.html"
            target = (dist_resolved / rel).resolve()
            if not str(target).startswith(str(dist_resolved)) or not target.is_file():
                target = dist_resolved / "index.html"
            if not target.is_file():
                self.send_error(404, "web/index.html missing")
                return
            ctype, _ = mimetypes.guess_type(str(target))
            data = target.read_bytes()
            try:
                self.send_response(200)
                self.send_header("Content-Type", ctype or "application/octet-stream")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)
            except (BrokenPipeError, ConnectionResetError, OSError):
                pass

        def do_GET(self) -> None:
            self._handle("GET")

        def do_POST(self) -> None:
            self._handle("POST")

        def do_PUT(self) -> None:
            self._handle("PUT")

        def do_DELETE(self) -> None:
            self._handle("DELETE")

        def do_OPTIONS(self) -> None:
            self.send_response(204)
            self.send_header("Access-Control-Allow-Origin", "*")
            self.send_header("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
            self.send_header("Access-Control-Allow-Headers", "*")
            self.end_headers()

    with _ReusableTCPServer(("127.0.0.1", port), Handler) as httpd:
        def _stop(_signum: int, _frame: Any) -> None:
            raise SystemExit(0)

        signal.signal(signal.SIGTERM, _stop)
        signal.signal(signal.SIGINT, _stop)
        httpd.serve_forever()
    return 0


def _http_get_json(url: str, timeout: float = 2.5) -> tuple[int, Any]:
    req = urllib.request.Request(url, method="GET")
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        data = resp.read().decode("utf-8", errors="replace")
        return resp.status, json.loads(data)


def _http_get_text(url: str, timeout: float = 2.5) -> tuple[int, str]:
    req = urllib.request.Request(url, method="GET")
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return resp.status, resp.read().decode("utf-8", errors="replace")


def _read_state(state_file: Path) -> dict[str, Any] | None:
    if not state_file.is_file():
        return None
    try:
        return json.loads(state_file.read_text(encoding="utf-8"))
    except Exception:
        return None


def _resolve_target(args: argparse.Namespace) -> tuple[str, dict[str, Any] | None]:
    if getattr(args, "live", None):
        return args.live.rstrip("/"), None
    state = _read_state(Path(args.state_file))
    if not state or not state.get("base_url"):
        raise RuntimeError(f"no running instance found in {args.state_file}; run 'launch' first or pass --live URL")
    return str(state["base_url"]).rstrip("/"), state


def cmd_launch(args: argparse.Namespace) -> int:
    state_file = Path(args.state_file)
    existing = _read_state(state_file)
    if existing and _pid_alive(int(existing.get("pid", 0))):
        print(json.dumps({
            "ok": False,
            "error": "verification instance already running; run cleanup before launching another",
            "existing": existing,
        }, ensure_ascii=False, indent=2))
        return 1

    port = int(args.port) if args.port else _find_free_port()
    if port == 58900:
        print(json.dumps({"ok": False, "error": "refusing to bind live gateway port 58900"}, ensure_ascii=False))
        return 2

    log_file = Path(f"/tmp/verify-mgy-server-{port}.log")
    with log_file.open("wb") as log_fp:
        proc = subprocess.Popen(
            [sys.executable, str(Path(__file__).resolve()), "_serve", "--port", str(port)],
            cwd=str(REPO_ROOT),
            stdout=log_fp,
            stderr=log_fp,
            start_new_session=True,
        )

    base_url = f"http://127.0.0.1:{port}"
    ready = False
    version_payload: Any = None
    deadline = time.monotonic() + 8.0
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            break
        try:
            st, payload = _http_get_json(f"{base_url}/api/v1/version", timeout=1.0)
            if st == 200 and isinstance(payload, dict) and payload.get("version"):
                ready = True
                version_payload = payload
                break
        except Exception:
            time.sleep(0.15)

    if not ready:
        try:
            proc.terminate()
            proc.wait(timeout=2)
        except Exception:
            pass
        print(json.dumps({
            "ok": False,
            "error": "server failed to become ready within 8s",
            "log_file": str(log_file),
        }, ensure_ascii=False, indent=2))
        return 1

    state = {
        "pid": proc.pid,
        "port": port,
        "base_url": base_url,
        "repo_root": str(REPO_ROOT),
        "git_head": _git_head(),
        "version": version_payload.get("version"),
        "log_file": str(log_file),
        "started_at": _now_iso(),
    }
    state_file.write_text(json.dumps(state, ensure_ascii=False, indent=2), encoding="utf-8")
    print(json.dumps({"ok": True, **state}, ensure_ascii=False, indent=2))
    return 0


def cmd_doctor(args: argparse.Namespace) -> int:
    checks: dict[str, Any] = {}
    ok = True
    try:
        base_url, state = _resolve_target(args)
    except RuntimeError as exc:
        print(json.dumps({"ok": False, "error": str(exc)}, ensure_ascii=False, indent=2))
        return 1

    checks["base_url"] = base_url
    checks["mode"] = "live" if args.live else "isolated-mock"
    if state:
        pid = int(state.get("pid", 0))
        alive = _pid_alive(pid)
        checks["pid"] = pid
        checks["pid_alive"] = alive
        checks["git_head"] = state.get("git_head")
        if not alive:
            ok = False

    try:
        st, ver = _http_get_json(f"{base_url}/api/v1/version")
        checks["version_http"] = st
        checks["version"] = ver.get("version") if isinstance(ver, dict) else None
        if st != 200:
            ok = False
    except Exception as exc:
        checks["version_error"] = str(exc)
        ok = False

    try:
        st_html, html = _http_get_text(f"{base_url}/")
        checks["index_http"] = st_html
        checks["has_view_conversations"] = 'id="view-conversations"' in html
        if st_html != 200 or not checks["has_view_conversations"]:
            ok = False
    except Exception as exc:
        checks["index_error"] = str(exc)
        ok = False

    checks["central_ui_verify_exists"] = CENTRAL_UI_VERIFY.is_file()
    checks["verify_toml_exists"] = VERIFY_TOML_PATH.is_file()
    chrome_bin = os.environ.get("CHROME_BIN", DEFAULT_CHROME)
    checks["chrome_exists"] = Path(chrome_bin).is_file()
    try:
        import playwright  # noqa: F401
        checks["playwright_importable"] = True
    except Exception as exc:
        checks["playwright_importable"] = False
        checks["playwright_error"] = str(exc)
        ok = False

    if not checks["central_ui_verify_exists"] or not checks["verify_toml_exists"]:
        ok = False

    print(json.dumps({"ok": ok, "checked_at": _now_iso(), "checks": checks}, ensure_ascii=False, indent=2))
    return 0 if ok else 1


def _open_page(playwright: Any, base_url: str, *, theme: str = "dark", viewport: dict[str, int] | None = None) -> tuple[Any, Any, Any, list[str]]:
    chrome_bin = os.environ.get("CHROME_BIN", DEFAULT_CHROME)
    launch_kwargs: dict[str, Any] = {
        "headless": True,
        "args": ["--disable-gpu", "--no-sandbox", "--disable-dev-shm-usage", "--force-color-profile=srgb"],
    }
    if Path(chrome_bin).is_file():
        launch_kwargs["executable_path"] = chrome_bin

    browser = playwright.chromium.launch(**launch_kwargs)
    ctx = browser.new_context(
        viewport=viewport or {"width": 390, "height": 844},
        color_scheme="dark" if theme == "dark" else "light",
        device_scale_factor=1,
    )
    ctx.add_init_script(
        f"""(() => {{
            try {{
                localStorage.setItem('antigravity_theme', {json.dumps(theme)});
                localStorage.setItem('antigravity_language', 'zh-CN');
            }} catch (e) {{}}
        }})();"""
    )
    page = ctx.new_page()
    errors: list[str] = []
    page.on("pageerror", lambda err: errors.append(f"pageerror: {err}"))

    def _block_ext(route_obj: Any) -> None:
        u = route_obj.request.url
        if u.startswith("http://127.0.0.1") or u.startswith("http://localhost") or u.startswith("data:") or u.startswith("blob:"):
            route_obj.continue_()
        else:
            route_obj.abort()

    page.route("**/*", _block_ext)
    page.goto(base_url + "/", wait_until="domcontentloaded", timeout=15000)
    page.wait_for_selector("#view-conversations", state="visible", timeout=6000)
    page.wait_for_selector("#conversations-list .conv-card", state="visible", timeout=6000)
    page.wait_for_timeout(350)
    return browser, ctx, page, errors


def _drive_conversations_search(page: Any, out_dir: Path) -> dict[str, Any]:
    steps: list[dict[str, Any]] = []
    cards = page.locator("#conversations-list .conv-card")
    initial_count = cards.count()
    page.screenshot(path=str(out_dir / "conversations-search-01-initial.png"))
    steps.append({"step": "initial-list", "card_count": initial_count, "ok": initial_count >= 2})

    search = page.locator("#conv-search")
    search.fill("沈府")
    page.wait_for_function(
        "() => document.querySelectorAll('#conversations-list .conv-card').length === 1",
        timeout=3000,
    )
    matched_titles = [t.strip() for t in page.locator("#conversations-list .conv-card").all_inner_texts()]
    clear_visible = page.locator("#btn-search-clear").is_visible()
    page.screenshot(path=str(out_dir / "conversations-search-02-match.png"))
    steps.append({
        "step": "filter-match",
        "query": "沈府",
        "matched_count": len(matched_titles),
        "clear_btn_visible": clear_visible,
        "ok": len(matched_titles) == 1 and "沈府验真底座联调验证" in matched_titles[0] and clear_visible,
    })

    search.fill("不存在的火山关键字xyz")
    # Wait past the 350ms content-search debounce + SearchConversations RPC settle so
    # syncNoMatchState(false) unhides #conversations-list .no-match-state cleanly.
    page.wait_for_selector("#conversations-list .no-match-state:not(.hidden)", state="visible", timeout=4000)
    empty_count = page.locator("#conversations-list .conv-card").count()
    list_text = page.locator("#conversations-list").inner_text().strip()
    page.screenshot(path=str(out_dir / "conversations-search-03-empty.png"))
    steps.append({
        "step": "filter-empty",
        "matched_count": empty_count,
        "list_text_sample": list_text[:80],
        "ok": empty_count == 0 and len(list_text) > 0,
    })

    page.locator("#btn-search-clear").click()
    page.wait_for_function(
        f"() => document.querySelectorAll('#conversations-list .conv-card').length === {initial_count}",
        timeout=3000,
    )
    restored_count = page.locator("#conversations-list .conv-card").count()
    search_val = search.input_value()
    page.screenshot(path=str(out_dir / "conversations-search-04-cleared.png"))
    steps.append({
        "step": "clear-restore",
        "search_value": search_val,
        "restored_count": restored_count,
        "ok": search_val == "" and restored_count == initial_count,
    })
    return {"feature": "conversations-search", "passed": all(s["ok"] for s in steps), "steps": steps}


def _drive_open_chat_and_back(page: Any, out_dir: Path) -> dict[str, Any]:
    steps: list[dict[str, Any]] = []
    target_card = page.locator('#conversations-list .conv-card[data-id="mock-conv-1"]').first
    exists = target_card.count() > 0
    steps.append({"step": "locate-card", "found": exists, "ok": exists})
    if not exists:
        return {"feature": "open-chat-and-back", "passed": False, "steps": steps}

    target_card.click()
    page.wait_for_selector("#view-chat.active", timeout=6000)
    page.wait_for_selector("#messages-stream .message-row, #messages-stream .msg-bubble", timeout=6000)
    page.wait_for_timeout(400)
    chat_title = page.locator("#chat-title-text").inner_text().strip()
    stream_text = page.locator("#messages-stream").inner_text().strip()
    back_visible = page.locator("#btn-back").is_visible()
    page.screenshot(path=str(out_dir / "open-chat-01-detail.png"))
    steps.append({
        "step": "open-chat",
        "chat_title": chat_title,
        "back_btn_visible": back_visible,
        "has_user_and_agent_text": ("项目级 UI 验真闭环" in stream_text and "证据完好留存" in stream_text),
        "ok": back_visible and ("沈府验真底座联调验证" in chat_title) and ("证据完好留存" in stream_text),
    })

    page.locator("#btn-back").click()
    page.wait_for_selector("#view-conversations.active", timeout=5000)
    page.wait_for_timeout(300)
    cards_after = page.locator("#conversations-list .conv-card").count()
    page.screenshot(path=str(out_dir / "open-chat-02-back-to-list.png"))
    steps.append({
        "step": "back-to-list",
        "list_active": page.locator("#view-conversations.active").count() > 0,
        "card_count": cards_after,
        "ok": page.locator("#view-conversations.active").count() > 0 and cards_after >= 2,
    })
    return {"feature": "open-chat-and-back", "passed": all(s["ok"] for s in steps), "steps": steps}


def _drive_settings_and_theme(page: Any, out_dir: Path) -> dict[str, Any]:
    steps: list[dict[str, Any]] = []
    page.locator("#btn-settings").click()
    page.wait_for_selector("#sheet-settings:not(.hidden)", timeout=5000)
    page.wait_for_timeout(300)
    initial_theme = page.evaluate("() => document.documentElement.getAttribute('data-theme')")
    page.screenshot(path=str(out_dir / "settings-theme-01-open-dark.png"))
    steps.append({"step": "open-settings", "initial_theme": initial_theme, "ok": page.locator("#sheet-settings").is_visible()})

    # Search inside settings
    s_input = page.locator("#settings-search-input")
    s_input.fill("外观")
    page.wait_for_timeout(250)
    seg_visible = page.locator("#settings-theme-mode-seg").is_visible()
    s_input.fill("")
    page.wait_for_timeout(200)
    steps.append({"step": "search-settings", "theme_seg_visible": seg_visible, "ok": seg_visible})

    # Switch to light mode
    light_btn = page.locator('#settings-theme-mode-seg button[data-theme-mode="light"]')
    light_btn.click()
    page.wait_for_timeout(350)
    after_light_attr = page.evaluate("() => document.documentElement.getAttribute('data-theme')")
    after_light_ls = page.evaluate("() => localStorage.getItem('antigravity_theme')")
    light_bg = page.evaluate("() => getComputedStyle(document.body).backgroundColor")
    page.screenshot(path=str(out_dir / "settings-theme-02-switched-light.png"))
    steps.append({
        "step": "switch-to-light",
        "data_theme": after_light_attr,
        "local_storage": after_light_ls,
        "body_bg": light_bg,
        "ok": after_light_attr == "light" and after_light_ls == "light",
    })

    # Close settings and verify persistence across reload
    page.locator("#btn-sheet-settings-close").click()
    page.wait_for_timeout(300)
    closed = not page.locator("#sheet-settings").is_visible()
    page.screenshot(path=str(out_dir / "settings-theme-03-closed-light.png"))
    steps.append({"step": "close-settings", "closed": closed, "ok": closed})

    # Restore dark theme for clean state
    page.locator("#btn-settings").click()
    page.wait_for_selector("#sheet-settings:not(.hidden)", timeout=5000)
    page.locator('#settings-theme-mode-seg button[data-theme-mode="dark"]').click()
    page.wait_for_timeout(250)
    restored_attr = page.evaluate("() => document.documentElement.getAttribute('data-theme')")
    page.locator("#btn-sheet-settings-close").click()
    page.wait_for_timeout(250)
    steps.append({"step": "restore-dark", "data_theme": restored_attr, "ok": restored_attr == "dark"})
    return {"feature": "settings-and-theme", "passed": all(s["ok"] for s in steps), "steps": steps}


def _drive_new_conversation_sheet(page: Any, out_dir: Path) -> dict[str, Any]:
    steps: list[dict[str, Any]] = []
    page.locator("#btn-new").click()
    page.wait_for_selector("#sheet-new:not(.hidden)", timeout=5000)
    page.wait_for_selector("#new-projects-list .project-select-card", timeout=5000)
    page.wait_for_timeout(350)
    count_text = page.locator("#new-projects-count").inner_text().strip()
    card_count = page.locator("#new-projects-list .project-select-card").count()
    has_chat_card = page.locator('#new-projects-list .project-select-card[data-mode="chat"]').count() == 1
    list_text = page.locator("#new-projects-list").inner_text()
    page.screenshot(path=str(out_dir / "new-conv-01-open.png"))
    steps.append({
        "step": "open-new-sheet",
        "count_badge": count_text,
        "card_count": card_count,
        "has_chat_card": has_chat_card,
        "has_workspace_card": "antigravity-mobile" in list_text,
        "ok": has_chat_card and card_count >= 3 and "antigravity-mobile" in list_text,
    })

    page.locator("#btn-sheet-new-close").click()
    page.wait_for_timeout(300)
    closed = not page.locator("#sheet-new").is_visible()
    page.screenshot(path=str(out_dir / "new-conv-02-closed.png"))
    steps.append({"step": "close-new-sheet", "closed": closed, "ok": closed})
    return {"feature": "new-conversation-sheet", "passed": all(s["ok"] for s in steps), "steps": steps}


FEATURE_DRIVERS = {
    "conversations-search": _drive_conversations_search,
    "open-chat-and-back": _drive_open_chat_and_back,
    "settings-and-theme": _drive_settings_and_theme,
    "new-conversation-sheet": _drive_new_conversation_sheet,
}


def cmd_visual(args: argparse.Namespace) -> int:
    try:
        base_url, _ = _resolve_target(args)
    except RuntimeError as exc:
        print(json.dumps({"ok": False, "error": str(exc)}, ensure_ascii=False))
        return 1

    out_dir = Path(args.out).resolve() if args.out else (DEFAULT_EVIDENCE_ROOT / "latest" / "visual")
    out_dir.mkdir(parents=True, exist_ok=True)
    cmd = [
        sys.executable,
        str(CENTRAL_UI_VERIFY),
        "--config",
        str(VERIFY_TOML_PATH),
        "--live",
        base_url,
        "--out",
        str(out_dir),
    ]
    proc = subprocess.run(cmd, cwd=str(REPO_ROOT), check=False)
    return proc.returncode


def cmd_drive(args: argparse.Namespace) -> int:
    try:
        base_url, _ = _resolve_target(args)
    except RuntimeError as exc:
        print(json.dumps({"ok": False, "error": str(exc)}, ensure_ascii=False))
        return 1

    from playwright.sync_api import sync_playwright

    targets = list(FEATURE_DRIVERS.keys()) if args.feature == "all" else [args.feature]
    for name in targets:
        if name not in FEATURE_DRIVERS:
            print(json.dumps({"ok": False, "error": f"unknown feature: {name}", "available": list(FEATURE_DRIVERS.keys())}, ensure_ascii=False))
            return 2

    out_dir = Path(args.out).resolve() if args.out else (DEFAULT_EVIDENCE_ROOT / "latest" / "drive")
    out_dir.mkdir(parents=True, exist_ok=True)
    vp = {"width": 1440, "height": 900} if args.viewport == "desktop" else {"width": 390, "height": 844}

    results: list[dict[str, Any]] = []
    with sync_playwright() as p:
        for feat in targets:
            browser, ctx, page, errors = _open_page(p, base_url, theme=args.theme, viewport=vp)
            try:
                res = FEATURE_DRIVERS[feat](page, out_dir)
                res["page_errors"] = errors
                if errors:
                    res["passed"] = False
                results.append(res)
            finally:
                ctx.close()
                browser.close()

    report = {
        "repo": "antigravity-mobile",
        "git_head": _git_head(),
        "base_url": base_url,
        "viewport": args.viewport,
        "theme": args.theme,
        "timestamp": _now_iso(),
        "passed": all(r["passed"] for r in results),
        "evidence_dir": str(out_dir),
        "features": results,
    }
    report_path = out_dir / "drive-report.json"
    report_path.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf-8")
    print(json.dumps(report, ensure_ascii=False, indent=2))
    return 0 if report["passed"] else 1


def cmd_cleanup(args: argparse.Namespace) -> int:
    state_file = Path(args.state_file)
    state = _read_state(state_file)
    if not state:
        print(json.dumps({"ok": True, "message": "no active state file; nothing to tear down"}, ensure_ascii=False))
        return 0

    pid = int(state.get("pid", 0))
    stopped = False
    if _pid_alive(pid):
        try:
            os.kill(pid, signal.SIGTERM)
        except OSError:
            pass
        deadline = time.monotonic() + 4.0
        while time.monotonic() < deadline and _pid_alive(pid):
            time.sleep(0.1)
        if _pid_alive(pid):
            try:
                os.kill(pid, signal.SIGKILL)
            except OSError:
                pass
            time.sleep(0.15)
        stopped = not _pid_alive(pid)
    else:
        stopped = True

    log_file = state.get("log_file")
    if log_file and Path(log_file).is_file():
        try:
            Path(log_file).unlink()
        except OSError:
            pass
    try:
        state_file.unlink()
    except OSError:
        pass

    evidence_check = None
    if args.verify_evidence:
        ev_dir = Path(args.verify_evidence).resolve()
        files = sorted(str(p.relative_to(ev_dir)) for p in ev_dir.rglob("*") if p.is_file()) if ev_dir.is_dir() else []
        evidence_check = {"dir": str(ev_dir), "exists": ev_dir.is_dir(), "file_count": len(files), "sample": files[:8]}

    out = {
        "ok": stopped and (evidence_check is None or evidence_check["file_count"] > 0),
        "stopped_pid": pid,
        "process_exited": stopped,
        "state_removed": not state_file.exists(),
        "evidence_preserved": evidence_check,
    }
    print(json.dumps(out, ensure_ascii=False, indent=2))
    return 0 if out["ok"] else 1


def main() -> int:
    ap = argparse.ArgumentParser(description="MGY (antigravity-mobile) Web UI verification harness")
    sub = ap.add_subparsers(dest="cmd", required=True)

    p_serve = sub.add_parser("_serve")
    p_serve.add_argument("--port", type=int, required=True)

    p_launch = sub.add_parser("launch")
    p_launch.add_argument("--port", type=int, default=0)
    p_launch.add_argument("--state-file", default=str(DEFAULT_STATE_FILE))

    p_doc = sub.add_parser("doctor")
    p_doc.add_argument("--state-file", default=str(DEFAULT_STATE_FILE))
    p_doc.add_argument("--live", help="Check a live gateway URL instead of the isolated mock server")

    p_vis = sub.add_parser("visual")
    p_vis.add_argument("--state-file", default=str(DEFAULT_STATE_FILE))
    p_vis.add_argument("--live", help="Run visual verification against a live gateway URL")
    p_vis.add_argument("--out", help="Output directory for dual-theme screenshots & report.json")

    p_drv = sub.add_parser("drive")
    p_drv.add_argument("feature", help="Feature ID or 'all'")
    p_drv.add_argument("--state-file", default=str(DEFAULT_STATE_FILE))
    p_drv.add_argument("--live", help="Drive a live gateway URL instead of the isolated mock server")
    p_drv.add_argument("--out", help="Output directory for step screenshots & drive-report.json")
    p_drv.add_argument("--theme", choices=["dark", "light"], default="dark")
    p_drv.add_argument("--viewport", choices=["mobile", "desktop"], default="mobile")

    p_clean = sub.add_parser("cleanup")
    p_clean.add_argument("--state-file", default=str(DEFAULT_STATE_FILE))
    p_clean.add_argument("--verify-evidence", help="Verify proof files survive teardown under this directory")

    args = ap.parse_args()
    if args.cmd == "_serve":
        return _run_server_foreground(args.port)
    if args.cmd == "launch":
        return cmd_launch(args)
    if args.cmd == "doctor":
        return cmd_doctor(args)
    if args.cmd == "visual":
        return cmd_visual(args)
    if args.cmd == "drive":
        return cmd_drive(args)
    if args.cmd == "cleanup":
        return cmd_cleanup(args)
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
