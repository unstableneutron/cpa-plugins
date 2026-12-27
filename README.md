# CPA Plugins

Independent native plugins for [CLIProxyAPI](https://github.com/unstableneutron/CLIProxyAPI).
Provider implementation belongs here; generic plugin ABI and host changes belong
in CLIProxyAPI. Plugins are built separately and installed independently, even
when they share a repository release version.

## Migration order

1. Command Code: preserve the Plus provider's streaming, continuation, errors,
   model catalog and accounting before replacing it.
2. ChatGPT backend HTTP passthrough: authenticated ingress, credential selection,
   streaming and transport policy through bounded host capabilities.
3. Evaluate the published usage-statistics plugin instead of duplicating its
   persistence; retain host-owned accounting correctness. The pinned
   qualification and current privacy blocker are documented in
   [`usage/`](usage/README.md).
4. Test Responses/Codex/xAI overlays against upstream and remove redundant fixes.
5. Independently extract remaining used HTTP providers after the contracts settle.

Amp and Gemini CLI are excluded. Cursor transport is deferred. There are no
production-qualified releases; initial artifacts are explicitly prereleases.

## Source and validation policy

The initial parity reference is `unstableneutron/CLIProxyAPIPlus`, commit
`1fec8453e63a5bc133555a79164480700e351bfc`. Preserve source license notices and
record extracted files in each plugin's documentation. Do not import private
CPA packages or depend on a local Plus checkout in published modules.

Each plugin must pass unit, race, native ABI and host integration checks before
release. Use deterministic local upstream fixtures; live checks require explicitly
configured credentials and must never expose those credentials in logs or assets.
Do not replace existing Plus providers until error, stream and usage parity pass.

## Distribution

Each plugin has a separate directory, ID, configuration and shared library. A
shared versioned release contains one ZIP per plugin/platform and SHA-256
checksums. The library must be at its ZIP root. A registry entry per plugin points
to this repository; installing one plugin must not install the others.

The host's `plugin_purego` backend is opt-in and restart-only. Default CPA
packaging is unchanged. Building Go native plugins themselves requires CGO;
the host loader choice does not make a Go `c-shared` library safely unloadable.

## Reproducible tasks and release boundary

Ship defaults to source only: normal pushes, never published-history rewrites.
Run check/test/race/vuln, commit, rerun against clean source, then fetch origin
immediately before pushing and stop if it changed. Plugin publication requires
separate authorization for this repository, exact source, new version and artifact
set. CPA-only changes never authorize plugin publication. Never tag/release CPA,
deploy services, expose credentials, or package auth files through these tasks.

Install mise, then `mise install`. Builds require a C compiler; qualification uses
Python 3, readelf, and separately built clean CPA hosts. No live credentials are
needed. In CPA, `HOST_DIR=/tmp/cpa-hosts ARCH=amd64 mise run build:smoke` produces
`linux_amd64/cpa-cgo` and `cpa-purego`. Repeat with `ARCH=arm64 CC=aarch64-linux-gnu-gcc`.
The plugin smoke validates both targets, distinct loader settings, clean matching
host revisions and hashes; BUILDINFO includes only allowlisted provenance.

```bash
mise run check
mise run test
mise run race
mise run vuln
VERSION=0.1.1 ARCH=amd64 mise run package
VERSION=0.1.1 ARCH=arm64 CC=aarch64-linux-gnu-gcc mise run package
VERSION=0.1.1 ARCH=amd64 HOST_CGO=/tmp/cpa-hosts/linux_amd64/cpa-cgo \
  HOST_PUREGO=/tmp/cpa-hosts/linux_amd64/cpa-purego mise run smoke
VERSION=0.1.1 ARCH=arm64 HOST_CGO=/tmp/cpa-hosts/linux_arm64/cpa-cgo \
  HOST_PUREGO=/tmp/cpa-hosts/linux_arm64/cpa-purego mise run smoke
```

Versions above are examples, not publication authorization. `package` (`build`
alias) captures/rechecks clean HEAD; optionally set `PLUGIN_COMMIT` to an approved
SHA. Outputs are isolated under `dist/<version>/linux_<arch>/`, with deterministic
`<plugin>_<version>_linux_<arch>.zip` names, root-level libraries, `BUILDINFO.json`
and SHA-256 `checksums.txt`. `smoke` never rebuilds: it verifies/extracts those ZIPs
and tests both loader/account modes and denial classifications. It records ELF
architecture, dependencies, GLIBC symbols and native/emulated execution. All
libraries use ABI 1; Command Code schema 7, backend minimum host schema 8,
[embeddings-forward](embeddings-forward/README.md) minimum host schema 9. Smoke also
runs `tests/forward_e2e.py` once per host for embeddings-forward.

For same-orb arm64 qualification on Debian 12 amd64, the tested provisioning is:

```bash
sudo apt-get install gcc-aarch64-linux-gnu=4:12.2.0-3 \
  gcc-12-aarch64-linux-gnu=12.2.0-14cross1 binutils-aarch64-linux-gnu=2.40-2 \
  libc6-dev-arm64-cross=2.36-8cross1 libc6-arm64-cross=2.36-8cross1 \
  qemu-user=1:7.2+dfsg-7+deb12u18+b3
```

Cross smoke uses `qemu-aarch64 -L /usr/aarch64-linux-gnu` (override sysroot with
`ARM64_SYSROOT`). Pin and requalify toolchain/sysroot/emulator updates; package
availability may require a Debian snapshot. Compilation alone is not qualification.
The libc runtime tested here is 2.36; ELF symbol requirements are recorded, not a
claim that an older runtime was tested. These are glibc, not musl/Alpine artifacts.
macOS requires a macOS runner for load/callback/shutdown qualification and is
excluded from this Linux-only publisher. CI currently runs check/compile/test/race,
not cross-platform smoke or publication. Live smoke remains separate and opt-in.

After an authorized source push, publish the exact six ZIPs only when BOTH Linux
targets qualify. The publisher reruns check/test/race/vuln and all smoke against
the supplied host pairs without rebuilding packages:

```bash
VERSION=<new-authorized-version> HOST_DIR=/tmp/cpa-hosts \
  PLUGIN_COMMIT=<optional-approved-sha> mise run release:publish
```

Publication requires authenticated `gh`, confirmation, clean source matching the
explicit repository's main, and a new tag. It creates only a prerelease with
`latest=false`, six ZIPs, two target BUILDINFO files and combined checksums.
It downloads the published set and compares its manifest and hashes. This detects
post-publication problems; it is not an atomic preventive gate. Existing tags and
partial failures stop: inspect tag target/assets/checksums; never overwrite or
claim idempotent resume. Stable promotion needs separate authorization and
qualification. When host compatibility with v0.1.0 matters, verify downloaded
release checksums and exercise those extracted libraries too; do not rebuild them.

### Local Linux audio transcription package

The [audio-transcriptions plugin](audio-transcriptions/README.md) exposes
`POST /v1/audio/transcriptions` through CPA's own model router. On clean source,
use `VERSION=0.1.0-audio.1 ARCH=amd64 mise run package:audio-transcriptions`.
Like quota rotation, this is a separate local package, not part of the six-ZIP
publication. See its README for the native host fixture and live checks.

### Local refusal-rewrite package

The [refusal-rewrite plugin](refusal-rewrite/README.md) provides an explicitly
configured, bounded OpenAI-compatible orchestration pipeline. Its built-in
prompts are original to this repository and configurable; no upstream prompt is
bundled. Gateway routes can set reasoning defaults per client-visible model.
It has a separate `package:refusal-rewrite` task and is not part of the six-ZIP publication.
See its README for configuration, scoped checks and both-loader native fixtures.

### Local Linux quota rotation package

The `codex-quota-rotation` plugin has a separate local archive.
It is not in `package`, `smoke`, or the six-ZIP `release:publish` set; qualifying
it for one deployment target does not change published artifacts or authorize
publication. Use a clean integrated checkout, the pinned Go toolchain, and a
matching Linux glibc C compiler. For repeat builds use the same compiler/sysroot,
build environment and `umask 022`. On Linux amd64, for example:

```bash
mise run check
mise run compile
mise run test
mise run race
mise run vuln
mise exec -- go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./codex-quota-rotation
export VERSION=0.1.0-quota.1 ARCH=amd64 PLUGIN_COMMIT="$(git rev-parse HEAD)"
umask 022
mise run package:quota-rotation
HOST_CGO=/tmp/cpa-hosts/linux_amd64/cpa-cgo \
  HOST_PUREGO=/tmp/cpa-hosts/linux_amd64/cpa-purego mise run smoke:quota-rotation
```

The package is `dist/quota-rotation/$VERSION/linux_$ARCH/codex-quota-rotation_${VERSION}_linux_${ARCH}.zip`
with `codex-quota-rotation.so` at the archive root (ABI 1, plugin schema 7).
Run `sha256sum -c checksums.txt` inside that target directory before extracting
for deployment. After successful smoke, retain the updated manifest and
`BUILDINFO.json` together with the exact ZIP. The manifest detects corruption;
verify it against a trusted copy when transferring the archive.

Build the clean CPA host pair as above from the intended deployment revision.
The observer was written against CPA `c170307300982e3c55235d1d63524fb7ca00e10c`;
qualify the exact target host revision and architecture, not just any schema-7
host. Run smoke in an isolated environment with only loopback network access.
For Linux arm64, use `ARCH=arm64` and matching host paths; on Linux amd64
also use `CC=aarch64-linux-gnu-gcc` for the build and the QEMU/sysroot above for
smoke. Smoke verifies the archive before running each loader on a disposable
loopback CPA server with a synthetic management key and empty auth directory.
It checks registration at the packaged version, a read-only report via CPA's
local credential list, no key in logs, and clean shutdown. On a native target,
it also tests active routing with synthetic accounts on both loaders. Run this
gate with the network isolated (loopback only). Successful fixture smoke is not live-provider
qualification or evidence of compatibility with a different host or libc.

Bedrock, Kiro, CodeBuddy, Kilo, Copilot, Devin, and Qoder work is preserved on a
local qualification branch, excluded from shipped main and artifacts until
in-flight async shutdown and provider-specific smoke qualification are complete.
GitLab/iFlow remain unintegrated partial work. The existing usage plugin is
excluded for the documented raw-identifier privacy blocker.

The [quota rotation plugin](codex-quota-rotation/README.md) is report-only by
default. Its opt-in scheduler handles Codex and Claude requests. Verify
scheduler exclusivity before enabling active mode on the pinned CPA host.
