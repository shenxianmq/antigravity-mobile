"""Offline mock backend + modular asset bundler for antigravity-mobile web UI verification."""
from __future__ import annotations

from pathlib import Path
from typing import Any

WEB_DIR = Path(__file__).resolve().parent.parent / "web"

BUNDLED_ASSETS: dict[str, tuple[Path, str, str]] = {
    "/style.css": (WEB_DIR / "css", ".css", "text/css; charset=utf-8"),
    "/js/chat.js": (WEB_DIR / "js" / "chat", ".js", "application/javascript; charset=utf-8"),
    "/js/nav.js": (WEB_DIR / "js" / "nav", ".js", "application/javascript; charset=utf-8"),
    "/js/media.js": (WEB_DIR / "js" / "media", ".js", "application/javascript; charset=utf-8"),
    "/js/init.js": (WEB_DIR / "js" / "init", ".js", "application/javascript; charset=utf-8"),
    "/js/phase3.js": (WEB_DIR / "js" / "phase3", ".js", "application/javascript; charset=utf-8"),
    "/js/cockpit.js": (WEB_DIR / "js" / "cockpit", ".js", "application/javascript; charset=utf-8"),
    "/js/e2ee.js": (WEB_DIR / "js" / "e2ee", ".js", "application/javascript; charset=utf-8"),
    "/js/actions.js": (WEB_DIR / "js" / "actions", ".js", "application/javascript; charset=utf-8"),
}

_BUNDLE_CACHE: dict[str, tuple[int, str, bytes]] = {}


def _serve_bundle(path: str) -> tuple[int, str, bytes] | None:
    spec = BUNDLED_ASSETS.get(path)
    if not spec:
        return None
    if path in _BUNDLE_CACHE:
        return _BUNDLE_CACHE[path]
    d, ext, ctype = spec
    if not d.is_dir():
        return None
    parts = [p.read_bytes() for p in sorted(d.iterdir(), key=lambda x: x.name) if p.is_file() and p.name.endswith(ext)]
    if not parts:
        return None
    res = (200, ctype, b"".join(parts))
    _BUNDLE_CACHE[path] = res
    return res


def handle_request(method: str, raw_path: str, body: bytes, theme: str) -> tuple[int, str, Any] | None:
    path = raw_path.split("?", 1)[0]
    bundled = _serve_bundle(path)
    if bundled is not None:
        return bundled
    if path == "/api/v1/version":
        return (200, "application/json", {
            "version": "2.9.0-verify",
            "features": ["e2ee", "ws", "cockpit", "attachments", "voice"],
            "compat": {"ok": True},
        })
    if path in ("/api/v1/auth/status", "/api/v1/auth/session"):
        return (200, "application/json", {"authenticated": True, "deviceId": "verify-mock"})
    if path == "/api/v1/auth/ws-ticket":
        return (200, "application/json", {"ticket": "mock-ticket"})
    if path.startswith("/api/v1/cockpit/"):
        return (200, "application/json", {"ok": True, "quotas": [], "accounts": []})
    if path.startswith("/api/v1/ui-prefs") or path.startswith("/api/v1/drafts"):
        return (200, "application/json", {"ok": True, "prefs": {}, "drafts": {}})
    if path.startswith("/api/exa.language_server_pb.LanguageServerService/") or path.startswith("/exa.language_server_pb."):
        if "GetAllCascadeTrajectories" in path:
            return (200, "application/json", {
                "trajectorySummaries": {
                    "mock-conv-1": {
                        "summary": "沈府验真底座联调验证",
                        "stepCount": 6,
                        "lastModifiedTime": "2026-12-25T10:00:00Z",
                        "workspaces": [{"workspaceFolderAbsoluteUri": "file:///Users/shenxian/PycharmProjects/antigravity-mobile"}],
                    },
                    "mock-conv-2": {
                        "summary": "移动端昼夜双主题回归检查",
                        "stepCount": 3,
                        "lastModifiedTime": "2026-12-25T09:30:00Z",
                        "workspaces": [{"workspaceFolderAbsoluteUri": "file:///Users/shenxian/PycharmProjects/Symedia-FrontEnd"}],
                    },
                }
            })
        return (200, "application/json", {})
    if path.startswith("/api/"):
        return (200, "application/json", {"ok": True})
    return None
