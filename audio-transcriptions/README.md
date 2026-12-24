# Audio transcriptions

`POST /v1/audio/transcriptions` accepts OpenAI multipart uploads under normal CPA client authentication. This native ABI 1 plugin requires body-aware ingress (schema 9), `host.model.execute` and `host.context.done`. It calls the host's own model router, not a loopback URL. It needs no provider keys, does not forward client headers, and does not log recordings or transcripts. Review the host's request logging and provider retention policies separately.

## Configuration

Install `audio-transcriptions.so` in the host's platform-specific plugin directory. Merge this entry into `plugins.configs` and enable plugins globally. Use a fresh host process when installing or replacing a library. Do not overwrite a mapped file in place.

```yaml
plugins:
  enabled: true
  configs:
    audio-transcriptions:
      enabled: true
      default_model: gpt-6.3-astra
      fallback_models: [gemini-4-neon, gemini-3.5-flash-lite]
      endpoint: /v1/responses
      reasoning_effort: low
      # service_tier: priority
      vocabulary: "CLIProxyAPI, CPA, Plannotator, Go, TypeScript, Kubernetes"
```

- `default_model` defaults to `gpt-6.3-astra`. Omit `fallback_models` to use only that model. **Each fallback can send the same audio and prompt to another provider.** Confirm availability, consent and billing before enabling a chain. A model must be routable in CPA and accept audio. Do not use `gpt-6.2-sol` for audio.
- An omitted model, `whisper-1`, or the configured default starts at the first model. An explicit fallback starts there and can use only later entries. Other names return 404. Models are tried in order on unavailability, unsupported audio, rate limits, transport/server failures and unusable output. Authentication failures, cancellation and ordinary invalid requests stop the chain. The host may also retry credentials within one model.
- `endpoint` selects the input and output protocol: `/v1/responses` (default) or `/v1/chat/completions`. CPA translates to the provider's actual wire format. Requests are non-streaming. Astra defaults to low reasoning, Gemini to minimal; `reasoning_effort` overrides the default model only. Remove the explicit `low` when changing the example to a Gemini default. Astra rejects `minimal`.
- `service_tier` is omitted by default. `priority` or `fast` requests `priority` on non-Gemini models. This is a request, not a guarantee. CPA's Codex translator can remove temperature and payload rules can override the tier. The quota-rotation plugin's Sol `ultrafast` rule is unrelated.
- `prompt` replaces the instruction to transcribe verbatim in the original language, preserving Vietnamese diacritics, English, code and technical terms. `vocabulary` adds spelling hints without replacing that instruction. The client's `prompt` is additional context, not a replacement system instruction.

## Client contract

```bash
curl -fsS "$CPA_BASE_URL/v1/audio/transcriptions" \
  -H "Authorization: Bearer $CPA_API_KEY" \
  -F file=@voice.wav -F model=whisper-1 -F language=vi \
  -F 'prompt=CLIProxyAPI, vn3' -F temperature=0 -F response_format=json
```

Send one uncompressed `multipart/form-data` request with one `file` (up to 25 MiB; whole request up to 26 MiB). WAV and MP3 are sent as `input_audio` without transcoding. The plugin checks the WAV container or MP3 frame header, including ID3 tags, and checks any supplied extension and MIME type for agreement. It does not decode the codec. Convert other formats first, for example `ffmpeg -i recording.webm -ac 1 -ar 16000 voice.wav`. Provider limits may be lower. CPA buffers the whole request and the model protocol base64-encodes audio; size concurrency accordingly.

`model`, `language`, `prompt`, `temperature` (0–1) and `response_format` are optional. `json` returns `{"text":"…"}`; `text` returns UTF-8 plain text. `verbose_json` adds `task: transcribe`, the supplied language if present and an empty `segments` array. The model supplies text, not duration, detected language or time alignment. No invented timestamps, SRT, VTT, diarization or streaming. Malformed fields return 400, oversized uploads 413 and unsupported media 415. Errors from the plugin use an OpenAI `error` object; CPA can reject authentication and body limits before the plugin runs.

## Linux package and fixture

From a clean monorepo commit, using mise's Go and a matching glibc compiler:

```bash
export VERSION=0.1.0-audio.1 ARCH=amd64
# For cross-compilation from macOS: export CC='zig cc -target x86_64-linux-gnu.2.36'
mise run package:audio-transcriptions
out="dist/audio-transcriptions/$VERSION/linux_$ARCH"
(cd "$out" && sha256sum -c checksums.txt && unzip -o "audio-transcriptions_${VERSION}_linux_${ARCH}.zip" audio-transcriptions.so)
for host in "$HOST_CGO" "$HOST_PUREGO"; do
  python3 -B tests/audio_transcriptions_e2e.py --host "$host" --library "$out/audio-transcriptions.so" --arch "$ARCH"
done
```

Use a disposable Linux environment with loopback only and matching CPA v8 hosts. The fixture starts a fresh process per protocol with empty auth storage and a synthetic OpenAI-compatible provider. It checks authentication, rejection before upstream work, exact WAV bytes at the provider, JSON response, log privacy and shutdown. Test the intended deployment binary too. This local package does not change the published set. No code was extracted from Plus; the C entry point follows this repository's native shim.

## Opt-in live integration and rollback

1. Verify the trusted ZIP checksum, build provenance, architecture, libc and CPA version. Save the prior configuration and Inbox image privately. Install only the new versioned library, restart if needed and check health, plugin registration and ordinary existing routes. Do not enable request-body logging.
2. From the Inbox network, check that an anonymous upload gets 401 and an authorized non-audio file gets 415. With an authorized client and non-sensitive speech, compare clean WAV, MP3, 3 dB noisy and mixed Vietnamese/English clips against known words. Check the three response formats, technical spellings and latency. Never share a real recording without consent.
3. Exercise both entry protocols in an isolated configuration. Test each named model and a deliberately unavailable primary to verify fallback. Compare Astra low with and without priority using the same clip; inspect effective payload overrides and returned `service_tier`/`actual_tier`, not just wall time. Do not infer that a faster run received priority.
4. Set Inbox Voice → Own server to `http://cli-proxy-api:8317/v1` on the private Docker network, bind its CPA client key to that address, and set `inboxVoice.apiModel` to the configured default or `whisper-1`. Check a synthetic clip through Inbox itself, then retire the bridge. Confirm health and a second transcript after restart.
5. On failure, restore the previous Inbox image, voice settings and address-bound key first. Restore the previous CPA plugin configuration, move the new library out of the loader directory and restart CPA if required. Verify the bridge and unrelated CPA calls before closing the change.
