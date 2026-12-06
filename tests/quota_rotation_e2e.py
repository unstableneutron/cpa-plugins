#!/usr/bin/env python3
"""Load the extracted Codex quota observer in a disposable CPA server."""

import argparse
import http.client
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import time

PLUGIN = "codex-quota-rotation"
MANAGEMENT_KEY = "quota-rotation-smoke-management-key"
REPORT_PREFIX = f"{PLUGIN}: pool-wide report-only forecast "


def registered_version(port):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
    try:
        connection.request("GET", "/v8/management/plugins", headers={"Authorization": f"Bearer {MANAGEMENT_KEY}"})
        response = connection.getresponse()
        if response.status == 200:
            for entry in json.load(response)["plugins"]:
                if entry["id"] == PLUGIN and entry["effective_enabled"]:
                    return entry["metadata"]["version"]
    except (OSError, http.client.HTTPException):
        pass  # The disposable host may still be starting.
    finally:
        connection.close()
    return None


def has_empty_pool_report(log):
    for line in log.splitlines():
        _, marker, payload = line.partition(REPORT_PREFIX)
        if not marker:
            continue
        try:
            report = json.JSONDecoder().raw_decode(payload)[0]["report"]
        except json.JSONDecodeError:
            continue  # The host may still be writing this line.
        if report["reason"] == "no_eligible_account" and report["codex_accounts"] == 0:
            return True
    return False


def qualify(host, library, arch, version, runner):
    with tempfile.TemporaryDirectory(prefix="cpa-quota-rotation-e2e-") as temporary, socket.socket() as blocked_proxy:
        root = Path(temporary)
        library_dir = root / "plugins" / "linux" / arch
        library_dir.mkdir(parents=True)
        shutil.copyfile(library, library_dir / f"{PLUGIN}.so")
        (root / "auths").mkdir()
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            port = probe.getsockname()[1]
        (root / "config.yaml").write_text(f'''host: "127.0.0.1"
port: {port}
auth-dir: auths
remote-management:
  disable-control-panel: true
  disable-auto-update-panel: true
plugins:
  enabled: true
  dir: plugins
  configs:
    {PLUGIN}:
      enabled: true
      observe: true
      management_url: http://127.0.0.1:{port}
      poll_interval: 10s
''')
        # The pinned host's Antigravity updater uses Go's default HTTPS transport
        # even with --local-model. Reserve a local port without listening on it.
        blocked_proxy.bind(("127.0.0.1", 0))
        proxy = f"http://127.0.0.1:{blocked_proxy.getsockname()[1]}"
        # No inherited credentials, proxies, database/store or home settings.
        env = {"PATH": os.environ.get("PATH", os.defpath), "HOME": temporary, "TMPDIR": temporary,
               "HTTP_PROXY": proxy, "HTTPS_PROXY": proxy, "NO_PROXY": "127.0.0.1",
               "MANAGEMENT_PASSWORD": MANAGEMENT_KEY, "CPA_QUOTA_ROTATION_MANAGEMENT_KEY": MANAGEMENT_KEY}
        log_path = root / "host.log"
        try:
            with log_path.open("wb") as log:
                process = subprocess.Popen([*runner, str(host), "--config", "config.yaml", "--local-model"],
                                           cwd=root, env=env, stdout=log, stderr=subprocess.STDOUT)
                try:
                    deadline = time.monotonic() + 40
                    installed = None
                    while time.monotonic() < deadline and process.poll() is None:
                        installed = installed or registered_version(port)
                        if installed is not None and installed != version:
                            raise RuntimeError("registered plugin version differs from package version")
                        if installed and has_empty_pool_report(log_path.read_text(errors="replace")):
                            break
                        time.sleep(0.2)
                    else:
                        raise RuntimeError("CPA did not register the observer and report from its local credential list")
                finally:
                    if process.poll() is None:
                        process.terminate()
                        try:
                            process.wait(timeout=20)
                        except subprocess.TimeoutExpired:
                            process.kill()
                            process.wait()
                if process.returncode != 0:
                    raise RuntimeError(f"CPA did not exit cleanly: {process.returncode}")
                if MANAGEMENT_KEY in log_path.read_text(errors="replace"):
                    raise RuntimeError("CPA logs contain the synthetic management key")
        except Exception:
            text = log_path.read_text(errors="replace").replace(MANAGEMENT_KEY, "[REDACTED]")
            print("\n".join(text.splitlines()[-60:]))
            raise
    print("PASS quota observer version/activation, passive loopback credential report, log secrecy and clean shutdown")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--host", type=Path, required=True)
    parser.add_argument("--library", type=Path, required=True)
    parser.add_argument("--arch", choices=("amd64", "arm64"), required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--runner", nargs=argparse.REMAINDER, default=[])
    args = parser.parse_args()
    qualify(args.host.resolve(), args.library.resolve(), args.arch, args.version, args.runner)
