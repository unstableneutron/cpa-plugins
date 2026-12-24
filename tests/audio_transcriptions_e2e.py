#!/usr/bin/env python3
"""Run an extracted Linux plugin with a real CPA host and a loopback model."""

import argparse
import base64
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import wave


FRONTEND = "fixture-audio-frontend-key"
BACKEND = "fixture-audio-backend-key"
TRANSCRIPT = "Kiểm tra CLIProxyAPI."
ROUTE = "/v1/audio/transcriptions"


class Upstream(BaseHTTPRequestHandler):
    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.seen.append((self.path, self.headers.get("Authorization"), request))
        data = json.dumps({"id": "chatcmpl-fixture", "model": request["model"], "object": "chat.completion",
                           "choices": [{"index": 0, "message": {"role": "assistant", "content": TRANSCRIPT},
                                        "finish_reason": "stop"}]}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *_):
        pass


def post(port, audio, authorized=True):
    headers = {"Content-Type": "multipart/form-data; boundary=audio-fixture"}
    if authorized:
        headers["Authorization"] = f"Bearer {FRONTEND}"
    body = (b'--audio-fixture\r\nContent-Disposition: form-data; name="model"\r\n\r\nwhisper-1\r\n'
            b'--audio-fixture\r\nContent-Disposition: form-data; name="file"; filename="test.wav"\r\n'
            b'Content-Type: audio/wav\r\n\r\n' + audio + b'\r\n--audio-fixture--\r\n')
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=15)
    try:
        conn.request("POST", ROUTE, body, headers)
        response = conn.getresponse()
        return response.status, response.read()
    finally:
        conn.close()


def qualify(host, library, arch, endpoint):
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wav:
        wav.setparams((1, 2, 16000, 0, "NONE", "NONE"))
        wav.writeframes(bytes(3200))
    audio = buf.getvalue()
    with tempfile.TemporaryDirectory() as temporary, socket.socket() as blocked, \
            ThreadingHTTPServer(("127.0.0.1", 0), Upstream) as upstream:
        root = Path(temporary)
        plugins = root / "plugins" / "linux" / arch
        plugins.mkdir(parents=True)
        shutil.copyfile(library, plugins / "audio-transcriptions.so")
        (root / "auths").mkdir()
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            port = probe.getsockname()[1]
        (root / "config.yaml").write_text(f'''config-version: 8
server: {{host: 127.0.0.1, port: {port}}}
oauth: {{auth-dir: auths}}
management: {{disable-control-panel: true, disable-auto-update-panel: true}}
access:
  api-keys: [{FRONTEND}]
api-keys:
  openai-compatibility:
    - name: local-audio
      base-url: http://127.0.0.1:{upstream.server_port}/v1
      keys: [{{api-key: {BACKEND}}}]
      models: [{{name: fixture-audio}}]
plugins:
  enabled: true
  dir: plugins
  configs:
    audio-transcriptions:
      enabled: true
      endpoint: {endpoint}
      default_model: fixture-audio
''')
        blocked.bind(("127.0.0.1", 0))
        proxy = f"http://127.0.0.1:{blocked.getsockname()[1]}"
        env = {"PATH": os.defpath, "HOME": temporary, "TMPDIR": temporary,
               "HTTP_PROXY": proxy, "HTTPS_PROXY": proxy, "NO_PROXY": "127.0.0.1"}
        upstream.seen = []
        threading.Thread(target=upstream.serve_forever, daemon=True).start()
        log_path = root / "host.log"
        with log_path.open("wb") as log:
            proc = subprocess.Popen([host, "--config", "config.yaml", "--local-model"], cwd=root, env=env,
                                    stdout=log, stderr=subprocess.STDOUT)
            try:
                deadline = time.monotonic() + 30
                while proc.poll() is None and time.monotonic() < deadline:
                    try:
                        status, _ = post(port, audio, authorized=False)
                        if status == 401:
                            break
                    except OSError:
                        pass
                    time.sleep(0.1)
                else:
                    raise AssertionError("authenticated plugin route did not become ready")
                status, _ = post(port, b"not a wav")
                assert status == 415 and not upstream.seen, status
                status, data = post(port, audio)
                assert status == 200 and json.loads(data) == {"text": TRANSCRIPT}, (status, data[:200])
                [(path, key, request)] = upstream.seen
                # CPA translates both entry protocols to its OpenAI-compatible provider's chat API.
                assert path == "/v1/chat/completions" and key == f"Bearer {BACKEND}"
                assert request["model"] == "fixture-audio" and FRONTEND not in json.dumps(request)
                [part] = [item["input_audio"] for msg in request["messages"] if isinstance(msg["content"], list)
                          for item in msg["content"] if item["type"] == "input_audio"]
                assert part["format"] == "wav" and base64.b64decode(part["data"], validate=True) == audio
            except Exception:
                text = log_path.read_text(errors="replace").replace(FRONTEND, "[redacted]").replace(BACKEND, "[redacted]")
                print("\n".join(text.splitlines()[-25:]))
                raise
            finally:
                proc.terminate()
                try:
                    proc.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
                upstream.shutdown()
        assert proc.returncode == 0, f"host shutdown: {proc.returncode}"
        logs = log_path.read_bytes()
        assert all(secret not in logs for secret in (FRONTEND.encode(), BACKEND.encode(), base64.b64encode(audio)))
        print(f"PASS: {host.name} {endpoint}: auth, rejection, WAV round trip, log privacy, shutdown")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--host", type=Path, required=True)
    parser.add_argument("--library", type=Path, required=True)
    parser.add_argument("--arch", choices=("amd64", "arm64"), default="amd64")
    args = parser.parse_args()
    for mode in ("/v1/responses", "/v1/chat/completions"):
        qualify(args.host.resolve(), args.library.resolve(), args.arch, mode)
