"""Support 后台扫码会话，只通过同 Pod 的 Unix Socket 提供固定只读接口。"""

import json
import os
import re
import socketserver
import time
import uuid
from http.server import BaseHTTPRequestHandler
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright


SUPPORT = "https://support.sangfor.com.cn"
DETAIL = "/spt/openapi/case/es/getDetailById/59363"
SOCKET = Path(os.environ.get("SUPPORT_AUTH_SOCKET", "/run/support-auth/service.sock"))
STATE_DIR = Path(os.environ.get("SUPPORT_AUTH_STATE_DIR", "/data/support-auth"))
SERVICE_TOKEN = os.environ.get("SUPPORT_AUTH_SERVICE_TOKEN", "").strip()
SESSION_ID = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
CASE_ID = re.compile(r"^[1-9][0-9]{0,11}$")


class Session:
    def __init__(self, browser, session_id, kb_id):
        self.id = session_id
        self.kb_id = kb_id
        self.state_path = STATE_DIR / f"{session_id}.json"
        self.meta_path = STATE_DIR / f"{session_id}.meta.json"
        options = {"viewport": {"width": 1200, "height": 800}}
        if self.state_path.is_file():
            options["storage_state"] = str(self.state_path)
        self.context = browser.new_context(**options)
        self.page = self.context.new_page()
        if not self.state_path.is_file():
            self.page.goto(SUPPORT + "/user/login", wait_until="domcontentloaded", timeout=30000)
        self.qr_at = 0.0
        self.checked_at = 0.0
        self.authenticated = False

    def status(self):
        try:
            response = self.context.request.get(SUPPORT + DETAIL, timeout=10000)
            data = response.json()
            rows = data.get("rows") or {}
            if data.get("code") == 0 and rows.get("status") == 1 and rows.get("content"):
                temp = self.state_path.with_suffix(".tmp")
                self.context.storage_state(path=str(temp))
                os.chmod(temp, 0o600)
                os.replace(temp, self.state_path)
                self.authenticated = True
                self.checked_at = time.monotonic()
                return "authenticated"
            if data.get("code") == 666:
                self.authenticated = False
                return "auth_required"
            self.authenticated = False
            return "source_error"
        except Exception:
            self.authenticated = False
            return "source_error"

    def qr(self):
        if self.page.url == "about:blank":
            self.page.goto(SUPPORT + "/user/login", wait_until="domcontentloaded", timeout=30000)
        if time.monotonic() - self.qr_at > 45:
            self.page.reload(wait_until="domcontentloaded", timeout=30000)
            self.qr_at = time.monotonic()
        return self.page.screenshot(type="png")

    def request(self, method, path, body):
        if not self.authenticated or time.monotonic() - self.checked_at > 60:
            if self.status() != "authenticated":
                return 401, {"status": "auth_required"}
        if not self.authenticated:
            return 401, {"status": "auth_required"}
        if method == "POST" and path == "/spt/openapi/case/es/search":
            response = self.context.request.post(SUPPORT + path, data=body, timeout=30000)
        elif method == "GET" and path.startswith("/spt/openapi/case/es/getDetailById/") and CASE_ID.fullmatch(path.rsplit("/", 1)[-1]):
            response = self.context.request.get(SUPPORT + path, timeout=30000)
        else:
            return 403, {"status": "forbidden"}
        try:
            data = response.json()
        except Exception:
            return 502, {"status": "invalid_source_response"}
        if data.get("code") == 666:
            self.authenticated = False
            return 401, {"status": "auth_required"}
        return response.status, data

    def reauth(self):
        self.context.close()
        self.context = self.browser.new_context(viewport={"width": 1200, "height": 800})
        self.page = self.context.new_page()
        self.page.goto(SUPPORT + "/user/login", wait_until="domcontentloaded", timeout=30000)
        self.qr_at = time.monotonic()
        self.authenticated = False
        return {"session_id": self.id, "kb_id": self.kb_id, "status": "auth_required"}


class Handler(BaseHTTPRequestHandler):
    def send(self, code, value, content_type="application/json"):
        payload = value if isinstance(value, bytes) else json.dumps(value, ensure_ascii=False).encode()
        self.send_response(code)
        self.send_header("Content-Type", content_type)
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def read_body(self):
        length = int(self.headers.get("Content-Length", "0"))
        if length > 65536:
            raise ValueError("request too large")
        return json.loads(self.rfile.read(length)) if length else {}

    def session(self, parts):
        if len(parts) < 3 or not SESSION_ID.fullmatch(parts[2]):
            return None
        existing = self.server.sessions.get(parts[2])
        if existing is not None:
            return existing
        meta = STATE_DIR / f"{parts[2]}.meta.json"
        if meta.is_file():
            kb_id = json.loads(meta.read_text())["kb_id"]
            restored = Session(self.server.browser, parts[2], kb_id)
            self.server.sessions[parts[2]] = restored
            return restored
        return None

    def do_GET(self):
        path = urlsplit(self.path).path
        if path != "/health" and self.headers.get("Authorization") != f"Bearer {SERVICE_TOKEN}":
            self.send(401, {"status": "unauthorized"})
            return
        parts = urlsplit(self.path).path.strip("/").split("/")
        session = self.session(parts)
        if session is None:
            self.send(404, {"status": "not_found"})
        elif parts[3:] == ["qr"]:
            self.send(200, session.qr(), "image/png")
        elif len(parts) == 3:
            self.send(200, {"session_id": session.id, "kb_id": session.kb_id, "status": session.status()})
        else:
            self.send(404, {"status": "not_found"})

    def do_POST(self):
        if self.headers.get("Authorization") != f"Bearer {SERVICE_TOKEN}":
            self.send(401, {"status": "unauthorized"})
            return
        parts = urlsplit(self.path).path.strip("/").split("/")
        try:
            body = self.read_body()
            if parts == ["v1", "sessions"]:
                kb_id = body.get("kb_id")
                if not isinstance(kb_id, str) or not re.fullmatch(r"[0-9a-f-]{36}", kb_id):
                    raise ValueError("kb_id is required")
                session_id = str(uuid.uuid4())
                session = Session(self.server.browser, session_id, kb_id)
                meta = session.meta_path
                meta.write_text(json.dumps({"kb_id": kb_id}))
                os.chmod(meta, 0o600)
                self.server.sessions[session_id] = session
                self.send(201, {"session_id": session_id, "kb_id": kb_id, "status": "auth_required"})
                return
            session = self.session(parts)
            if session is None:
                self.send(404, {"status": "not_found"})
            elif parts[3:] == ["request"]:
                status, result = session.request(body.get("method"), body.get("path"), body.get("body"))
                self.send(status, {"status": status, "body": result})
            elif parts[3:] == ["reauth"]:
                self.send(200, session.reauth())
            else:
                self.send(404, {"status": "not_found"})
        except (ValueError, KeyError, TypeError):
            self.send(400, {"status": "invalid_request"})

    def log_message(self, _format, *_args):
        return


def main():
    if not SERVICE_TOKEN:
        raise RuntimeError("SUPPORT_AUTH_SERVICE_TOKEN is required")
    SOCKET.parent.mkdir(parents=True, exist_ok=True)
    STATE_DIR.mkdir(parents=True, exist_ok=True)
    os.chmod(STATE_DIR, 0o700)
    if SOCKET.exists():
        SOCKET.unlink()
    with sync_playwright() as playwright:
        browser = playwright.webkit.launch(headless=True)
        with socketserver.UnixStreamServer(str(SOCKET), Handler) as server:
            os.chmod(SOCKET, 0o660)
            server.browser = browser
            server.sessions = {}
            server.serve_forever()


if __name__ == "__main__":
    main()
