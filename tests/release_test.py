"""Exercise publication failure paths without invoking git, compilers or GitHub."""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import call, patch
import zipfile

spec = importlib.util.spec_from_file_location("release", Path(__file__).parents[1] / "tools/release.py")
release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release)
COMMIT = "a" * 40
VERSION = "0.2.3"


class ReleaseTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        for arch in release.ARCHES:
            directory = self.root / f"linux_{arch}"
            directory.mkdir()
            for plugin, name in zip(release.PLUGINS, release.archives(VERSION, arch)):
                with zipfile.ZipFile(directory / name, "w") as archive:
                    archive.writestr(f"{plugin}.so", f"{plugin}-{arch}")
            release.write_info(directory, {"commit": COMMIT, "version": VERSION, "target": f"linux/{arch}"}, release.archives(VERSION, arch))

    def test_source_pin_and_cleanliness(self):
        for expected, dirty in (("b" * 40, ""), (COMMIT, " M file")):
            with self.subTest(expected=expected, dirty=dirty), patch.object(release, "run", side_effect=[COMMIT, dirty]):
                with self.assertRaises(ValueError):
                    release.source(expected)
        with patch.object(release, "run", side_effect=[COMMIT, ""]):
            self.assertEqual(release.source(), COMMIT)

    def test_host_modes_targets_and_sanitized_provenance(self):
        host = self.root / "host"
        host.write_bytes(b"binary")
        metadata = "\n".join(f"\tbuild\t{k}={v}" for k, v in {
            "GOOS": "linux", "GOARCH": "arm64", "CGO_ENABLED": "0", "-tags": "plugin_purego",
            "vcs.revision": COMMIT, "vcs.modified": "false", "-ldflags": "secret-not-for-publication",
        }.items())
        with patch.object(release, "run", return_value=metadata):
            info = release.host_info(host, "arm64", True)
            self.assertNotIn("secret", json.dumps(info))
            self.assertNotIn(str(host), json.dumps(info))
            with self.assertRaisesRegex(ValueError, "CGO"):
                release.host_info(host, "arm64", False)
            with self.assertRaisesRegex(ValueError, "target"):
                release.host_info(host, "amd64", True)
        for old, new in (("modified=false", "modified=true"), ("plugin_purego", "other")):
            with patch.object(release, "run", return_value=metadata.replace(old, new)):
                with self.assertRaises(ValueError):
                    release.host_info(host, "arm64", True)

    def test_corrupt_package_fails_before_execution(self):
        directory = self.root / "linux_amd64"
        (directory / release.archives(VERSION, "amd64")[0]).write_bytes(b"corrupt")
        with patch.object(release.subprocess, "run") as execute:
            with self.assertRaisesRegex(ValueError, "checksum"):
                release.smoke(VERSION, "amd64", directory, COMMIT, "cgo", "purego")
            execute.assert_not_called()

    def test_smoke_consumes_archives_all_modes_and_invalidates_failure(self):
        directory = self.root / "linux_amd64"
        before = release.manifest(directory, release.archives(VERSION, "amd64"))
        with patch.object(release, "source"), patch.object(release, "host_info", return_value={"commit": COMMIT}), \
             patch.object(release, "elf_info", return_value={}), patch.object(release, "run", return_value="glibc 2.36"), \
             patch.object(release.platform, "machine", return_value="x86_64"), \
             patch.object(release.platform, "system", return_value="Linux"), \
             patch.object(release.subprocess, "run") as execute:
            release.smoke(VERSION, "amd64", directory, COMMIT, "cgo", "purego")
            commands = [call.args[0] for call in execute.call_args_list]
            self.assertEqual(len(commands), 10)
            self.assertEqual(sum("--environment-auth" in cmd for cmd in commands), 4)
            self.assertEqual(sum("tests/native_e2e.py" in cmd for cmd in commands), 8)
            self.assertEqual(sum("tests/forward_e2e.py" in cmd for cmd in commands), 2)
            # The host, not this machine, selects the plugin directory (qemu arm64 runs).
            self.assertTrue(all("--arch" in cmd for cmd in commands if "tests/forward_e2e.py" in cmd))
            self.assertEqual(release.manifest(directory, release.archives(VERSION, "amd64")), before)
            execute.side_effect = subprocess.CalledProcessError(1, "fixture")
            with self.assertRaises(subprocess.CalledProcessError):
                release.smoke(VERSION, "amd64", directory, COMMIT, "cgo", "purego")
            self.assertNotIn("smoke", json.loads((directory / "BUILDINFO.json").read_text()))

    def test_quota_rotation_package_is_isolated_from_publication(self):
        arch = "amd64"
        directory = self.root / "quota-rotation" / VERSION / f"linux_{arch}"
        name = f"codex-quota-rotation_{VERSION}_linux_{arch}.zip"
        public = self.root / VERSION / f"linux_{arch}"
        public.mkdir(parents=True)
        public_checksums = (self.root / f"linux_{arch}" / "checksums.txt").read_bytes()
        (public / "checksums.txt").write_bytes(public_checksums)

        def command(*args):
            if args[:3] == ("go", "run", "./cmd/package"):
                self.assertEqual(args[3:], ("-version", VERSION, "-goos", "linux", "-goarch", arch,
                                            "-out", str(directory), "codex-quota-rotation"))
                (directory / name).write_bytes(b"fixture archive")
            return "fixture version"

        with patch.dict(os.environ, {"VERSION": VERSION, "ARCH": arch, "PLUGIN_COMMIT": COMMIT}), \
             patch.object(release.sys, "argv", ["release.py", "package-quota-rotation"]), \
             patch.object(release, "Path", side_effect=lambda path: self.root / Path(path).relative_to("dist")), \
             patch.object(release, "source", return_value=COMMIT), patch.object(release, "run", side_effect=command):
            release.main()

        release.verify(directory, [name, "BUILDINFO.json"])
        info = json.loads((directory / "BUILDINFO.json").read_text())
        self.assertEqual(info["schemas"], {"codex-quota-rotation": 7})
        self.assertEqual(info["commit"], COMMIT)
        self.assertNotIn(name, release.archives(VERSION, arch))
        self.assertEqual((public / "checksums.txt").read_bytes(), public_checksums)

    def test_audio_transcriptions_package_is_local_with_compiler_provenance(self):
        target = "linux_amd64"
        directory = self.root / "audio-transcriptions" / VERSION / target
        name = f"audio-transcriptions_{VERSION}_{target}.zip"
        protected = [self.root / VERSION / target, self.root / "quota-rotation" / VERSION / target]
        for other in protected:
            other.mkdir(parents=True)
            (other / "checksums.txt").write_text("existing manifest\n")
        build = ("go", "run", "./cmd/package", "-version", VERSION, "-goos", "linux", "-goarch",
                 "amd64", "-out", str(directory), "audio-transcriptions")
        go_version = ("go", "env", "GOVERSION")

        def command(*args):
            if args == build:
                (directory / name).write_bytes(b"fixture archive")
                return "packaged"
            if args == go_version:
                return "go1.27.4"
            if args == probe:
                return compiler_version
            self.fail(f"unexpected command: {args}")

        for cc, probe, compiler, compiler_version in (
            ("zig cc -target x86_64-linux-gnu.2.36", ("zig", "version"), "zig", "0.15.2"),
            ("gcc", ("gcc", "-dumpfullversion"), "gcc", "12.2.0"),
        ):
            with self.subTest(compiler=compiler):
                with patch.dict(os.environ, {"VERSION": VERSION, "CC": cc, "PLUGIN_COMMIT": COMMIT}, clear=True), \
                     patch.object(release.sys, "argv", ["release.py", "package-audio-transcriptions"]), \
                     patch.object(release, "Path", side_effect=lambda path: self.root / Path(path).relative_to("dist")), \
                     patch.object(release, "source", return_value=COMMIT) as source, \
                     patch.object(release, "run", side_effect=command) as run:
                    release.main()
                self.assertEqual(source.call_args_list, [call(COMMIT), call(COMMIT)])
                self.assertEqual(run.call_args_list, [call(*build), call(*go_version), call(*probe)])
                self.assertEqual({path.name for path in directory.iterdir()}, {name, "BUILDINFO.json", "checksums.txt"})
                release.verify(directory, [name, "BUILDINFO.json"])
                self.assertEqual(json.loads((directory / "BUILDINFO.json").read_text()), {
                    "repository": release.REPO, "commit": COMMIT, "version": VERSION, "target": "linux/amd64",
                    "abi": 1, "schemas": {"audio-transcriptions-minimum-host": 9},
                    "go": "go1.27.4", compiler: compiler_version,
                })

        for arch in release.ARCHES:
            self.assertNotIn(f"audio-transcriptions_{VERSION}_linux_{arch}.zip", release.archives(VERSION, arch))
        for other in protected:
            self.assertEqual({path.name for path in other.iterdir()}, {"checksums.txt"})
            self.assertEqual((other / "checksums.txt").read_text(), "existing manifest\n")

    def test_refusal_rewrite_package_is_local_with_compiler_provenance(self):
        target = "linux_amd64"
        directory = self.root / "refusal-rewrite" / VERSION / target
        name = f"refusal-rewrite_{VERSION}_{target}.zip"
        protected = [self.root / VERSION / target, self.root / "quota-rotation" / VERSION / target,
                     self.root / "audio-transcriptions" / VERSION / target]
        for other in protected:
            other.mkdir(parents=True)
            (other / "checksums.txt").write_text("existing manifest\n")
        build = ("go", "run", "./cmd/package", "-version", VERSION, "-goos", "linux", "-goarch",
                 "amd64", "-out", str(directory), "refusal-rewrite")
        go_version = ("go", "env", "GOVERSION")

        def command(*args):
            if args == build:
                (directory / name).write_bytes(b"fixture archive")
                return "packaged"
            if args == go_version:
                return "go1.27.5"
            if args == probe:
                return compiler_version
            self.fail(f"unexpected command: {args}")

        for cc, probe, compiler, compiler_version in (
            ("zig cc -target x86_64-linux-gnu.2.36", ("zig", "version"), "zig", "0.15.2"),
            ("gcc", ("gcc", "-dumpfullversion"), "gcc", "12.2.0"),
        ):
            with self.subTest(compiler=compiler):
                with patch.dict(os.environ, {"VERSION": VERSION, "ARCH": "amd64", "CC": cc, "PLUGIN_COMMIT": COMMIT}, clear=True), \
                     patch.object(release.sys, "argv", ["release.py", "package-refusal-rewrite"]), \
                     patch.object(release, "Path", side_effect=lambda path: self.root / Path(path).relative_to("dist")), \
                     patch.object(release, "source", return_value=COMMIT) as source, \
                     patch.object(release, "run", side_effect=command) as run:
                    release.main()
                self.assertEqual(source.call_args_list, [call(COMMIT), call(COMMIT)])
                self.assertEqual(run.call_args_list, [call(*build), call(*go_version), call(*probe)])
                self.assertEqual({path.name for path in directory.iterdir()}, {name, "BUILDINFO.json", "checksums.txt"})
                release.verify(directory, [name, "BUILDINFO.json"])
                self.assertEqual(json.loads((directory / "BUILDINFO.json").read_text()), {
                    "repository": release.REPO, "commit": COMMIT, "version": VERSION, "target": "linux/amd64",
                    "abi": 1, "schemas": {"refusal-rewrite-minimum-host": 11},
                    "go": "go1.27.5", compiler: compiler_version,
                })

        self.assertEqual(release.PLUGINS, ("commandcode", "chatgpt-backend", "embeddings-forward"))
        self.assertEqual(release.SCHEMAS, {"commandcode": 7, "chatgpt-backend-minimum-host": 8,
                                           "embeddings-forward-minimum-host": 9})
        for arch in release.ARCHES:
            self.assertNotIn(f"refusal-rewrite_{VERSION}_linux_{arch}.zip", release.archives(VERSION, arch))
        for other in protected:
            self.assertEqual({path.name for path in other.iterdir()}, {"checksums.txt"})
            self.assertEqual((other / "checksums.txt").read_text(), "existing manifest\n")

    def test_quota_rotation_smoke_extracts_one_library_for_both_loaders(self):
        directory = self.root / "quota-rotation"
        directory.mkdir()
        plugin = "codex-quota-rotation"
        name = f"{plugin}_{VERSION}_linux_amd64.zip"
        with zipfile.ZipFile(directory / name, "w") as archive:
            archive.writestr(f"{plugin}.so", b"fixture library")
        release.write_info(directory, {"commit": COMMIT, "version": VERSION, "target": "linux/amd64"}, [name])

        def execute(args, check):
            self.assertTrue(check)
            if "tests/quota_rotation_e2e.py" in args:
                self.assertEqual(args[args.index("--version") + 1], VERSION)
            else:
                self.assertIn("tests/quota_rotation_active_e2e.py", args)
                self.assertIn("--isolated-network", args)
            library = Path(args[args.index("--library") + 1])
            self.assertEqual(library.name, f"{plugin}.so")
            self.assertEqual(library.read_bytes(), b"fixture library")
            self.assertEqual(list(library.parent.iterdir()), [library])

        with patch.object(release, "source"), patch.object(release, "host_info", return_value={"commit": COMMIT}), \
             patch.object(release, "elf_info", return_value={}), patch.object(release, "run", return_value="glibc 2.36"), \
             patch.object(release.platform, "machine", return_value="x86_64"), \
             patch.object(release.platform, "system", return_value="Linux"), \
             patch.object(release.subprocess, "run", side_effect=execute) as run_smoke:
            release.smoke(VERSION, "amd64", directory, COMMIT, "cgo", "purego", quota_rotation=True)
            commands = [call.args[0] for call in run_smoke.call_args_list]
            self.assertEqual([Path(cmd[cmd.index("--host") + 1]).name for cmd in commands],
                             ["cgo", "cgo", "purego", "purego"])
            self.assertEqual(["--isolated-network" in cmd for cmd in commands], [False, True, False, True])
            info = json.loads((directory / "BUILDINFO.json").read_text())
            self.assertEqual(info["smoke"]["libraries"], {plugin: {}})
            self.assertNotIn("accounts", info["smoke"])
            release.verify(directory, [name, "BUILDINFO.json"])

            run_smoke.side_effect = [None, subprocess.CalledProcessError(1, "fixture purego")]
            with self.assertRaises(subprocess.CalledProcessError):
                release.smoke(VERSION, "amd64", directory, COMMIT, "cgo", "purego", quota_rotation=True)
            self.assertNotIn("smoke", json.loads((directory / "BUILDINFO.json").read_text()))

            (directory / name).write_bytes(b"corrupt")
            run_smoke.reset_mock()
            with self.assertRaisesRegex(ValueError, "checksum"):
                release.smoke(VERSION, "amd64", directory, COMMIT, "cgo", "purego", quota_rotation=True)
            run_smoke.assert_not_called()

    def test_publication_failures_and_exact_download(self):
        for scenario in ("success", "tag", "origin", "source", "gate", "arm64", "create", "download", "corrupt", "extra"):
            with self.subTest(scenario=scenario):
                calls, uploaded = [], {}

                def command(*args):
                    calls.append(args)
                    if "matching-refs" in " ".join(args):
                        return json.dumps([{"ref": f"refs/tags/v{VERSION}"}]) if scenario == "tag" else "[]"
                    if args[:3] == ("gh", "release", "create"):
                        if scenario == "create":
                            raise subprocess.CalledProcessError(1, "gh create")
                        self.assertIn("--verify-tag", args)
                        self.assertIn("--prerelease", args)
                        self.assertIn("--latest=false", args)
                        for name in args:
                            if name.startswith("/"):
                                path = Path(name)
                                uploaded[path.name] = path.read_bytes()
                        self.assertEqual(len(uploaded), 9)
                    if args[:3] == ("gh", "release", "download"):
                        if scenario == "download":
                            raise subprocess.CalledProcessError(1, "gh download")
                        destination = Path(args[-1])
                        for name, data in uploaded.items():
                            (destination / name).write_bytes(data)
                        if scenario == "corrupt":
                            (destination / release.archives(VERSION, "arm64")[0]).write_bytes(b"wrong")
                        if scenario == "extra":
                            (destination / "unqualified.zip").write_bytes(b"extra")
                    return ""

                def smoke(*args):
                    if scenario == "arm64" and args[1] == "arm64":
                        raise ValueError("arm64 failed")

                with patch.dict(os.environ, {"HOST_DIR": str(self.root)}), \
                     patch.object(release, "run", side_effect=command), \
                     patch.object(release, "remote_source", side_effect=ValueError("origin moved") if scenario == "origin" else None), \
                     patch.object(release, "source", side_effect=ValueError("source moved") if scenario == "source" else None), \
                     patch.object(release.subprocess, "run", side_effect=ValueError("gate failed") if scenario == "gate" else None), \
                     patch.object(release, "smoke", side_effect=smoke):
                    if scenario == "success":
                        release.publish(VERSION, self.root, COMMIT)
                    else:
                        with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                            release.publish(VERSION, self.root, COMMIT)
                    writes = [cmd for cmd in calls if "POST" in cmd]
                    self.assertEqual(len(writes), 0 if scenario in ("tag", "origin", "source", "gate", "arm64") else 1)
                    self.assertFalse(any("delete" in cmd or "--clobber" in cmd for cmd in calls))


if __name__ == "__main__":
    unittest.main()
