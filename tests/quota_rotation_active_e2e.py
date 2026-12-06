#!/usr/bin/env python3
"""Exercise active native quota rotation on pinned CPA using loopback fixtures."""

import argparse
from base64 import b64encode
from contextlib import contextmanager
from datetime import datetime, timezone
from hashlib import sha1, sha256
from http.client import parse_headers
import json
import os
import platform
import shutil
import socket
import struct
import subprocess
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from forward_e2e import request


FRONTEND = {"Authorization": "Bearer fixture-client", "Content-Type": "application/json"}
MANAGEMENT_KEY = "fixture-local-management"
MAIN = "fixture-codex-main"
ALT = "fixture-codex-alt"
SOL = "gpt-6.2-sol"
MIXED = "fixture-mixed"
FABLE = "claude-fable-5"
CLAUDE_ALT = "fixture-claude-alt"
OTHER = "fixture-other"
PLUGIN_PATH = "/v8/management/credentials"


def fixture_auth_id(base, provider, account):
    # Pinned watcher/synthesizer StableIDGenerator.Next for these config
    # credentials; a changed ID cannot produce active picks.
    kind = provider + ":apikey"
    fields = (kind, f"fixture-{account}", f"{base}/{provider}/{account}", "", "", "")
    digest = sha256("\0".join(fields).encode()).hexdigest()[:12]
    return f"{kind}:{digest}"


def websocket_accept(key):
    return b64encode(sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()


class FixtureWebSocket:
    """Only unfragmented JSON text on the loopback test connections."""

    def __init__(self, conn, reader, client):
        self.conn = conn
        self.reader = reader
        self.client = client

    def send(self, event):
        body = json.dumps(event).encode()
        mask_bit = 0x80 if self.client else 0
        length = bytes([len(body) | mask_bit]) if len(body) < 126 else struct.pack("!BH", 126 | mask_bit, len(body))
        mask = os.urandom(4) if self.client else b""
        if mask:
            body = self.masked(body, mask)
        self.conn.sendall(b"\x81" + length + mask + body)

    def receive(self):
        header = self.reader.read(2)
        if not header or header[0] == 0x88:  # EOF or close frame
            return None
        frame, length = header
        assert frame == 0x81 and bool(length & 0x80) != self.client, f"unexpected WebSocket frame: {header.hex()}"
        length &= 0x7f
        if length == 126:
            length, = struct.unpack("!H", self.reader.read(2))
        assert length != 127, "fixture does not expect 64-bit frame lengths"
        mask = b"" if self.client else self.reader.read(4)
        body = self.reader.read(length)
        assert len(body) == length, "truncated WebSocket frame"
        return json.loads(self.masked(body, mask) if mask else body)

    @staticmethod
    def masked(body, mask):
        return bytes(value ^ mask[index % 4] for index, value in enumerate(body))


@contextmanager
def responses_websocket(port):
    key = b64encode(os.urandom(16)).decode()
    with socket.create_connection(("127.0.0.1", port), timeout=10) as conn, conn.makefile("rb") as reader:
        conn.sendall((f"GET /v1/responses HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\n"
                      f"Authorization: {FRONTEND['Authorization']}\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"
                      f"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: {key}\r\n\r\n").encode())
        status = reader.readline().split(maxsplit=2)
        headers = parse_headers(reader)
        assert status[:2] == [b"HTTP/1.1", b"101"] and headers.get("Sec-WebSocket-Accept") == websocket_accept(key), status
        yield FixtureWebSocket(conn, reader, client=True)


def codex_completion(account, model):
    return {"type": "response.completed", "response": {
        "id": "resp_fixture", "status": "completed", "model": model,
        "output": [{"id": "msg_fixture", "type": "message", "role": "assistant",
                    "content": [{"type": "output_text", "text": account}]}],
        "usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
    }}


class Upstream(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def do_GET(self):
        if self.headers.get("Upgrade", "").lower() == "websocket":
            self.codex_websocket()
            return
        # Stock CPA omits path-less config API keys from credential inventory.
        # Mirror what CPA exposes for file-backed auth; only this fixture's
        # actual synthetic upstream responses populate the observations.
        if self.path != PLUGIN_PATH or self.headers.get("Authorization") != f"Bearer {MANAGEMENT_KEY}":
            self.send_error(403)
            return
        with self.server.lock:
            payload = []
            for account, priority in (("ca", 10), ("cb", 1), ("aa", 10), ("ab", 1)):
                provider = "codex" if account.startswith("c") else "claude"
                base = f"http://127.0.0.1:{self.server.server_port}"
                payload.append({"id": fixture_auth_id(base, provider, account), "provider": provider, "priority": priority,
                                "quota": self.server.quota.get(account, {}),
                                "model_quotas": self.server.model_quotas.get(account, {})})
            raw = json.dumps({"files": payload}).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(raw)))
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(raw)

    def codex_websocket(self):
        paths = {f"/codex/{account}/responses": account for account in ("ca", "cb")}
        account = paths.get(self.path)
        with self.server.lock:
            self.server.websocket_upgrades.append(account)
        if account is None or self.headers.get("Authorization") != f"Bearer fixture-{account}":
            self.send_error(403)
            return
        self.protocol_version = "HTTP/1.1"
        self.send_response(101)
        self.send_header("Upgrade", "websocket")
        self.send_header("Connection", "Upgrade")
        self.send_header("Sec-WebSocket-Accept", websocket_accept(self.headers["Sec-WebSocket-Key"]))
        self.end_headers()
        self.close_connection = True
        self.connection.settimeout(10)
        ws = FixtureWebSocket(self.connection, self.rfile, client=False)
        while (event := ws.receive()) is not None:
            model = event["model"]
            with self.server.lock:
                self.server.seen.append(("codex", account, model, "websocket"))
            assert event["type"] == "response.create", event
            ws.send(codex_completion(account, model))

    def do_POST(self):
        data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        model = data["model"]
        provider, account, *_ = self.path.split("/")[1:]
        with self.server.lock:
            self.server.seen.append((provider, account, model, "http"))
            used = self.server.used[account]
            fail_main = self.server.fail_main
        headers = {}
        status, content_type = 200, "application/json"
        if provider == "codex":
            headers = {
                "X-Codex-Primary-Used-Percent": str(used),
                "X-Codex-Primary-Window-Minutes": "10080",
                "X-Codex-Primary-Reset-At": str(int(time.time()) + 172800),
            }
            if fail_main and account == "ca" and model == MAIN:
                status, body = 429, '{"error":{"message":"fixture model-only rate limit"}}'
            else:
                content_type = "text/event-stream"
                body = "data: " + json.dumps(codex_completion(account, model)) + "\n\n"
        elif provider == "claude":
            headers = {
                "Anthropic-Ratelimit-Unified-5h-Utilization": str(used / 100),
                "Anthropic-Ratelimit-Unified-5h-Reset": str(int(time.time()) + 7200),
            }
            # Simulate a separately reported Fable allocation even on a
            # successful request; CPA has no error cooldown to help the plugin.
            if model == FABLE and account == "aa":
                headers["Anthropic-Ratelimit-Unified-7d_oi-Status"] = "rejected"
                headers["Anthropic-Ratelimit-Unified-7d_oi-Reset"] = str(int(time.time()) + 172800)
            body = json.dumps({"id": "msg_fixture", "type": "message", "role": "assistant",
                               "model": model, "stop_reason": "end_turn",
                               "content": [{"type": "text", "text": account}],
                               "usage": {"input_tokens": 1, "output_tokens": 1}})
        else:
            body = json.dumps({"id": "chatcmpl-fixture", "object": "chat.completion", "model": model,
                               "choices": [{"index": 0, "finish_reason": "stop", "message": {
                                   "role": "assistant", "content": account}}]})
        if headers:
            observation = {"observed_at": datetime.now(timezone.utc).isoformat(), "signals": headers}
            with self.server.lock:
                self.server.quota[account] = observation
                self.server.model_quotas.setdefault(account, {})[model] = observation
        raw = body.encode()
        self.send_response(status)
        for key, value in headers.items():
            self.send_header(key, value)
        self.send_header("Content-Length", str(len(raw)))
        self.send_header("Content-Type", content_type)
        self.end_headers()
        self.wfile.write(raw)


def config_text(root, port, base):
    def group(provider, account, priority, models):
        websockets = ", websockets: true" if provider == "codex" else ""
        return f'''    - name: {account}
      base-url: "{base}/{provider}/{account}"
      priority: {priority}
      models: [{", ".join("{name: " + model + "}" for model in models)}]
      keys: [{{api-key: fixture-{account}{websockets}}}]
'''

    return f'''host: "127.0.0.1"
port: {port}
auth-dir: "{root / 'auths'}"
api-keys:
  client: [fixture-client]
  codex:
{group("codex", "ca", 10, (MAIN, ALT, MIXED, SOL, "warm-ca"))}{group("codex", "cb", 1, (MAIN, ALT, MIXED, SOL, "warm-cb"))}  claude:
{group("claude", "aa", 10, (FABLE, CLAUDE_ALT))}{group("claude", "ab", 1, (FABLE, CLAUDE_ALT, "warm-ab"))}  openai-compatibility:
{group("compat", "compat", 0, (OTHER, MIXED))}request-retry: 0
oauth:
  providers:
    codex:
      response-steering: false
remote-management:
  disable-control-panel: true
plugins:
  enabled: true
  dir: "{root / 'plugins'}"
  configs:
    codex-quota-rotation:
      enabled: true
      observe: true
      active: true
      scheduler_exclusive: true
      sol_ultrafast_ids: ["{fixture_auth_id(base, 'codex', 'cb')}"]
      management_url: {base}
      poll_interval: 10s
      default_reserve_pct: 1
      window_reserve_pct:
        "{fixture_auth_id(base, 'codex', 'ca')}": {{weekly: 5}}
'''


def qualify(host, library):
    system = {"Linux": "linux", "Darwin": "darwin"}[platform.system()]
    arch = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine()]
    extension = {"linux": ".so", "darwin": ".dylib"}[system]
    with tempfile.TemporaryDirectory(prefix="cpa-quota-e2e-") as temporary:
        root = Path(temporary)
        library_dir = root / "plugins" / system / arch
        library_dir.mkdir(parents=True)
        (root / "auths").mkdir()
        shutil.copy2(library, library_dir / ("codex-quota-rotation" + extension))
        upstream = ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
        upstream.seen = []
        upstream.websocket_upgrades = []
        upstream.quota = {}
        upstream.model_quotas = {}
        upstream.lock = threading.Lock()
        upstream.used = {"ca": 97, "cb": 35, "aa": 35, "ab": 35, "compat": 0}
        upstream.fail_main = False
        thread = threading.Thread(target=upstream.serve_forever, daemon=True)
        thread.start()
        with ThreadingHTTPServer(("127.0.0.1", 0), Upstream) as probe:
            port = probe.server_address[1]
        config = root / "config.yaml"
        config.write_text(config_text(root, port, f"http://127.0.0.1:{upstream.server_port}"))
        log_path = root / "host.log"
        env = {"HOME": str(root), "PATH": os.environ["PATH"], "CPA_QUOTA_ROTATION_MANAGEMENT_KEY": MANAGEMENT_KEY}
        # --local-model alone does not stop the pinned binary's version updater.
        runner = []
        if system == "darwin":
            runner = ["/usr/bin/sandbox-exec", "-p", '(version 1)(allow default)(deny network-outbound)'
                      '(allow network-outbound (remote ip "localhost:*"))']
        with log_path.open("w") as log:
            process = subprocess.Popen([*runner, str(host), "--config", str(config), "--local-model"], env=env,
                                       cwd=root, stdout=log, stderr=subprocess.STDOUT)

        def ready(probe_fn, description, timeout=25):
            deadline = time.monotonic() + timeout
            while time.monotonic() < deadline:
                assert process.poll() is None, "host exited"
                try:
                    if probe_fn():
                        return
                except OSError:
                    pass
                time.sleep(0.1)
            raise AssertionError(description)

        def refresh_count():
            return log_path.read_text().count("active inventory refreshed")

        def refreshed(after):
            ready(lambda: refresh_count() > after, "active snapshot not published")

        def picks(model, expected, session="session-one", endpoint="/v1/responses", status=200, tier=None):
            with upstream.lock:
                before = len(upstream.seen)
            body = {"model": model}
            if tier:
                body["service_tier"] = tier
            if endpoint == "/v1/responses":
                body["input"] = "loopback fixture"
            else:
                body["messages"] = [{"role": "user", "content": "loopback fixture"}]
                body["max_tokens"] = 32
            actual, text = request(port, endpoint, json.dumps(body), {**FRONTEND, "X-Session-Id": session})
            with upstream.lock:
                accounts = [account for _, account, _, _ in upstream.seen[before:]]
            assert (actual, accounts) == (status, expected), (model, actual, accounts, text)
            return text

        def models_ready():
            status, body = request(port, "/v1/models", headers=FRONTEND, method="GET")
            return status == 200 and all(model.encode() in body for model in (MAIN, ALT, FABLE, MIXED, OTHER))

        def sol_pinned_turn_rejected():
            def turn(tier, text, **extra):
                return {"type": "response.create", "model": SOL, "service_tier": tier, **extra,
                        "input": [{"type": "message", "role": "user", "content": [{"type": "input_text", "text": text}]}]}

            with upstream.lock:
                before = len(upstream.seen)
            with responses_websocket(port) as ws:
                ws.send(turn("default", "fixture standard turn"))
                completed = ws.receive()
                assert completed and completed.get("type") == "response.completed", completed
                response = completed["response"]
                assert response["output"][0]["content"][0]["text"] == "ca", completed
                with upstream.lock:
                    assert upstream.seen[before:] == [("codex", "ca", SOL, "websocket")], upstream.seen[before:]
                    assert upstream.websocket_upgrades == ["ca"], upstream.websocket_upgrades
                    before = len(upstream.seen)
                ws.send(turn("ultrafast", "fixture follow-up", previous_response_id=response["id"]))
                error = ws.receive()
                assert error and (error.get("type"), error.get("status")) == ("error", 409), error
                assert error["error"]["message"] == "Sol Ultrafast requires another credential; reconnect with full context", error
            with upstream.lock:
                assert upstream.seen[before:] == [], upstream.seen[before:]
                assert upstream.websocket_upgrades == ["ca"], upstream.websocket_upgrades

        try:
            ready(models_ready, "fixture models not registered")
            refreshed(0)
            picks(SOL, ["cb"], session="ultrafast", tier="ultrafast")
            poll = refresh_count()
            picks("warm-ca", ["ca"])
            picks("warm-cb", ["cb"])
            picks(FABLE, ["aa"], endpoint="/v1/messages")
            picks("warm-ab", ["ab"], endpoint="/v1/messages")
            refreshed(poll)
            assert b"cb" in picks(MAIN, ["cb"])  # Window reserve override beats higher priority.
            picks(FABLE, ["ab"], endpoint="/v1/messages")  # Exact model bucket only.
            picks(CLAUDE_ALT, ["aa"], endpoint="/v1/messages")
            picks(OTHER, ["compat"], endpoint="/v1/chat/completions")
            poll = refresh_count()
            with upstream.lock:
                upstream.used["ca"] = 40
            picks("warm-ca", ["ca"])
            refreshed(poll)
            # Both accounts have usable quota; Standard can pin higher-priority ca,
            # but the allowlist permits only cb for Ultrafast.
            sol_pinned_turn_rejected()
            for model in (f"{SOL}(high)", SOL.upper()):
                picks(model, ["cb"], session=f"ultrafast-{model}", tier="ultrafast")
            picks(MAIN, ["cb"])  # Recovered high priority does not disrupt the existing session.
            picks(MAIN, ["ca"], session="session-two")
            with upstream.lock:
                upstream.fail_main = True
            picks(MAIN, ["ca", "cb"], session="session-two")  # Host model 429 triggers alternate.
            picks(MAIN, ["cb"], session="session-two")
            picks(ALT, ["ca"], session="session-two")  # Host cooldown is not credential-wide.
            poll = refresh_count()
            with upstream.lock:
                upstream.used.update(ca=100, cb=100)
            picks("warm-ca", ["ca"])
            picks("warm-cb", ["cb"])
            refreshed(poll)
            assert b"no available credential has usable quota" in picks(ALT, [], status=429)
            # Mixed must defer to host. Its priority favors Codex ca over the
            # configured compat account; a homogeneous interpretation would reject.
            picks(MIXED, ["ca"])
        except Exception:
            print("\n".join(log_path.read_text().replace(MANAGEMENT_KEY, "[REDACTED]").splitlines()[-45:]))
            raise
        finally:
            process.terminate()
            try:
                process.wait(timeout=20)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
            upstream.shutdown()
            upstream.server_close()
            thread.join()
        assert process.returncode == 0, f"host shutdown status {process.returncode}"
    print("PASS: native Codex/Claude picks, Sol Ultrafast routing and WebSocket pin rejection, sticky sessions, "
          "model-only failover, scoped quota 429, unhandled and mixed routes")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--host", type=Path, required=True)
    parser.add_argument("--library", type=Path, required=True)
    parser.add_argument("--isolated-network", action="store_true", help="assert loopback-only external network isolation (Linux)")
    args = parser.parse_args()
    if platform.system() != "Darwin" and not args.isolated_network:
        parser.error("run in a network namespace with only loopback, and pass --isolated-network")
    qualify(args.host.resolve(), args.library.resolve())
