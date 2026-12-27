# Speech stack

Local speech for omp and Open WebUI runs on cachyos.

## Services

| Service | Where | Port | Purpose |
|---|---|---|---|
| `llama-swap.service` | cachyos systemd user | `0.0.0.0:9900` | LLM and speech model manager; starts speech.cpp on demand and unloads after its idle TTL (900 s global) |
| `speech-tts-proxy.service` | cachyos systemd user | `0.0.0.0:8003` | Local custom TTS cleanup proxy in front of llama-swap |
| `speech-omp-proxy.service` | cachyos systemd user | `127.0.0.1:8766`, `192.168.100.19:8767` | Go OMP Chat Completions adapter and Realtime voice policy shim |
| `speech-realtime.service` | cachyos systemd user | `192.168.100.19:8765` | Hugging Face speech-to-speech realtime server for Open WebUI voice |

WARN: `llama-swap` listens on `0.0.0.0:9900` with no API key. It is reachable from the LAN as well as Tailscale. The TTS proxy listens on `0.0.0.0:8003` so Open WebUI uses the LAN IP `192.168.100.19` while omp uses the Tailscale IP `100.64.0.1`; it calls llama-swap over loopback. The Realtime shim listens on `192.168.100.19:8767` and the HF realtime server listens on `192.168.100.19:8765`, both without their own authentication so the Open WebUI container on opti can reach them. Keep Open WebUI authentication enabled.

### Why each service exists

`llama-swap.service` is the single owner of GPU VRAM. Before it managed speech, speech.cpp stayed resident and held about 5 GB while idle, competing with local LLM configs near the 24 GB limit. llama-swap starts a backend on the first request for that model, waits for its `/health` check, proxies the request, and stops the backend after its idle TTL. Measured on 2026-12-26: TTS+STT use 2.75 GB, the 32K-context 4B advisor uses 3.64 GB, and every LLM config leaves at least 2.93 GB free so the matrix `voice` set keeps speech alongside any LLM. The matrix `advisor` set pairs the advisor only with LLMs that leave 3.64 GB free, and `voice_full` lets only tess-4.5 Strata (6.70 GB free) carry the advisor and speech together. Speech uses the 900 s global TTL (`globalTTL` YAML anchor). The first request after unload pays load time (about 3.2 s for TTS and 1.4 s for STT); warm requests are about 0.29 s and 0.13 s.

The speech backends are not standalone services. They are children of llama-swap, bound to loopback ports:

- `Qwen3-TTS-12Hz-1.7B-CustomVoice` runs `speech serve qwen3-tts-1.7b:q4_k --language en --voice ryan --instructions "Speak clearly and naturally at a slightly brisk conversational pace, in a steady warm voice."` with temperature 0.65, top-k 40, and matching code-predictor sampling defaults.
- `cohere-transcribe-2.0` runs `speech serve cohere-transcribe-2.0:q4_k --language en`.

Both speech entries are marked `unlisted: true` in `configs/llama-swap.yml`. They do not appear in llama-swap's `GET /v1/models`, so omp's `llama-cpp` discovery lists only chat models; they remain requestable by exact model ID for the clients below.

`speech-tts-proxy.service` owns TTS text cleanup and request normalization. Qwen3-TTS speaks assistant output poorly when it contains code blocks, tables, links, JSON, or markdown markers. llama-swap can route and swap requests, but it does not rewrite payloads. The proxy strips or rewrites that content, maps unsupported voices and formats, sets the backend model, and forwards the normalized request to llama-swap. It also answers `/health` and `/v1/models` locally so discovery calls do not wake the GPU.

`speech-tts-proxy.service` is not an upstream project. `speech-proxy/tts_proxy.py` is a local stdlib Python script written for this stack and maintained in this repository. Its tests are in `speech-proxy/test_tts_proxy.py`.

Open WebUI runs on opti in Docker. Its STT calls `192.168.100.19:9900`; its TTS calls `192.168.100.19:8003`. omp keeps using the Tailscale IP `100.64.0.1` for STT and TTS.

Clients:

| Client | STT | TTS |
|---|---|---|
| omp dictation | `cachyos-speech-stt`, model `cohere-transcribe-2.0` | `cachyos-qwen-tts`, model `Qwen3-TTS-12Hz-1.7B-CustomVoice`, voice `ryan` |
| Open WebUI | base URL `http://192.168.100.19:9900/v1`, model `cohere-transcribe-2.0` | base URL `http://192.168.100.19:8003/v1`, voice `ryan` |

## Glossary and stack

**VAD (Voice Activity Detection)** is a lightweight model, Silero VAD v5 here, that classifies microphone audio as speech or silence/noise and emits `speech_started` and `speech_stopped` events. It does not transcribe words, identify sound categories, or cancel echo. HF uses VAD to segment user turns and avoid sending silence to STT. **Endpointing** is the decision that a user finished speaking: VAD speech-stopped, silence duration, and optionally Smart Turn. Speaker TTS can false-trigger VAD, which is the echo feedback loop.

| Term | Meaning |
|---|---|
| **Open WebUI realtime bridge** | Browser captures mic audio with an AudioWorklet and sends PCM over WebSocket to Open WebUI; Open WebUI opens a WebSocket to the Go shim. The browser plays TTS audio and pauses or cancels playback on VAD and transcript events. |
| **Go realtime shim** (`speech-omp-proxy`, `:8767`) | WebSocket policy proxy between Open WebUI and HF. Forces `create_response=false` and `interrupt_response=false`, hides speech during active responses, routes steering/follow-up/interrupt phrases, and applies the lexical echo guard. |
| **HF speech-to-speech server** (`speech-to-speech serve`, `:8765`) | Core realtime pipeline server. Speaks the OpenAI Realtime WebSocket subset and orchestrates VAD, STT, LLM, and TTS. It is not a single model. |
| **STT (Speech-to-Text)** | Converts a speech segment to text. Here Cohere Transcribe 2.0 through llama-swap on `:9900`. `--enable_live_transcription` re-sends the growing utterance to `/v1/audio/transcriptions` for partials. |
| **LLM / agent stage** | HF calls OpenAI-compatible Chat Completions at the Go OMP adapter on `:8766`. The adapter is not a model; it maps user text to a long-lived `omp --mode rpc` process, which holds the coding model, tools, rules, and session files. |
| **TTS (Text-to-Speech)** | `speech-tts-proxy` on `:8003` cleans and normalizes code and markdown, then forwards text to llama-swap on `:9900` (`Qwen3-TTS`), which streams speech audio back. |
| **AEC (Acoustic Echo Cancellation)** | Signal processing that removes speaker playback from microphone input using a far-end reference. Headphones avoid the loop physically. Browser/WebAudio echo cancellation is weaker than native voice processing or WebRTC AEC. |
| **Lexical echo guard** | Text-level matching in the Go shim. Compares transcripts with recent assistant speech and drops or strips echoes. It does not cancel sound; it catches echoes that already reached VAD or STT. |
| **Barge-in** | Interrupting assistant playback or work by speaking. Here it happens through anchored interrupt phrases or hidden steering/follow-up. |

## TTS model choice

Qwen3-TTS 1.7B CustomVoice Q4_K is the active config for this card to reduce speech VRAM while keeping the 1.7B model. It runs on the RX 7900 XTX through speech.cpp Vulkan. Q6_K remains fetched on disk as the quality fallback; Q4_K weights are 1.33 GB versus 1.82 GB for Q6_K. Dictation uses Cohere Transcribe 2 on the GPU.

The speech server uses voice `ryan` with the default instruction:

```text
Speak clearly and naturally at a slightly brisk conversational pace, in a steady warm voice.
```

TTS sampling defaults are temperature 0.65, top-k 40, code-predictor temperature 0.65, and code-predictor top-k 40 to reduce non-speech artifacts. HF batches final-answer sentences with `--stream_batch_sentences 3`, while progress phrases still flush immediately through the U+241E marker.

llama-swap manages both speech models with the 900 s global TTL (`globalTTL` YAML anchor). It starts Qwen3-TTS or Cohere Transcribe 2 on the first request and stops the backend after 900 seconds without requests. The matrix `voice` set allows any LLM with both speech models; `advisor` adds the 4B advisor for LLMs that fit; `voice_full` allows LLM + advisor + speech for tess-4.5 Strata. Speech still unloads after its idle TTL. The first request after unload waits for the model to load (about 1 second for STT, a few seconds for TTS); later requests are fast.

## STT model choice

Cohere Transcribe 2 Q4_K is the active primary speech-to-text model. It runs on the RX 7900 XTX through speech.cpp Vulkan with `--language en` and is Apache 2.0 licensed. Q4_K reduces weights from 1.78 GB (Q6_K) to 1.22 GB; Q6_K remains on disk as the quality fallback.

It has the best published English accuracy of the tested local models (4.97% average WER on the Open ASR Leaderboard, versus 6.15% for Qwen3-ASR 1.7B and 7.04% for Parakeet TDT 0.6B v3) and held up better on distant-microphone audio. Local speech.cpp measurements on two 8 second synthetic speech clips on the RX 7900 XTX (Q6_K benchmark; Q4_K active config has not been re-benchmarked yet):

| Model | Local latency | Notes |
|---|---:|---|
| Cohere Transcribe 2 Q6_K | 0.10 to 0.14 s | Best accuracy; 14 languages; no custom prompt terms |
| Parakeet TDT 0.6B v3 Q8_0 | 0.06 to 0.07 s | Fastest; 25 European languages; lower accuracy |
| Qwen3-ASR 1.7B Q6_K | 0.13 to 0.15 s | 30 languages and custom prompt terms; slightly lower English accuracy |
| Nemotron 3.5 streaming 0.6B Q6_K | 0.19 to 0.20 s | Streaming variant, lower accuracy; not selected |

If broader language coverage or custom technical terms matter more than English accuracy, switch the speech role and service to `qwen3-asr-1.7b:q6_k` and model id `Qwen3-ASR-1.7B`.

## Voice style and emphasis

Qwen3-TTS takes one natural-language `instructions` string for the whole request. The proxy forwarding code already preserves `instructions`; the default is:

```text
Speak clearly and naturally at a slightly brisk conversational pace, in a steady warm voice.
```

It does not expose SSML or word-level emphasis controls. Punctuation, sentence structure, and the instruction string steer delivery. Markdown emphasis is stripped before synthesis, so `**important**` does not become emphasis today.

Current client behavior:

- omp speech mode sends text, voice, and speed, but does not send `instructions`. Every reply uses the proxy default. `speech.enhanced` rewrites replies into spoken prose with the smol model, but it does not control TTS intonation.
- Open WebUI stock read-aloud sends `input` and voice. Its backend merges `audio.tts.openai.params` into every request, so setting `{"instructions": "..."}` there applies one style globally. Stock Open WebUI has no per-message style control.

Ways to add control:

1. Global style: set `instructions` in Open WebUI `audio.tts.openai.params`, and add a default instruction setting to the proxy for omp.
2. Per-message style: have the assistant emit a small style marker such as `[style: excited]` at the start of the reply; have the proxy extract it as `instructions` and remove it from the text. omp needs a prompt or extension to emit it; Open WebUI needs a system prompt or custom pipe.
3. Per-sentence emphasis: split the text into segments, synthesize each with its own instruction, and concatenate the WAV files. This costs additional model calls and needs caching. Qwen3-TTS cannot follow inline SSML emphasis inside one request.
4. Word-level emphasis without segmentation requires a TTS engine that supports SSML or emphasis markup, such as a cloud TTS provider.

## Speech cleanup proxy

`speech-proxy/tts_proxy.py` accepts OpenAI `POST /v1/audio/speech` requests and forwards normalized requests to speech.cpp.

It removes or rewrites text that TTS handles badly:

- fenced code blocks are removed
- markdown tables are removed
- raw JSON blocks are removed
- links become "the link", headings and bullet markers are stripped
- inline code that looks like a path, identifier, or expression becomes "the code"

If the cleaned reply is empty, it speaks a short status such as "I've put the code in the reply."

It also maps old or unsupported fields: unknown voices become `ryan`, unsupported response formats become `wav`, and unsupported options such as `speed` are dropped before the Qwen3-TTS backend sees them.

Unit tests:

```sh
cd ~/repos/llm-inference/speech-proxy
/usr/bin/python3 -m unittest -v test_tts_proxy.py
```

## Realtime voice OMP adapter and policy shim

Open WebUI Realtime talks to a Go policy shim in `speech-omp-proxy/`. The shim sits between Open WebUI and the Hugging Face Speech-to-Speech server, and the same process serves the OMP Chat Completions adapter:

```text
Open WebUI voice -> Go realtime shim (192.168.100.19:8767) -> HF speech-to-speech (192.168.100.19:8765) -> Go OMP adapter (127.0.0.1:8766) -> persistent omp --mode rpc session
```

`speech-omp-proxy/` replaces the former `speech-proxy/omp_proxy.py` and `omp_rpc.py`. Build the binary after checkout:

```sh
cd ~/repos/llm-inference/speech-omp-proxy
go build -o speech-omp-proxy ./cmd/speech-omp-proxy
```

What the Go service owns:

- `POST /v1/chat/completions`, `GET /v1/models`, and `GET /health` on `127.0.0.1:8766`. It starts `omp --mode rpc --auto-approve --allow-home --cwd ~` with the normal OMP tools and full machine access, plus a short appended voice prompt. In Open WebUI voice mode, the `X-OpenWebUI-Chat-Id` handshake header maps the chat to a persisted OMP session UUID in `~/.local/state/speech-omp-proxy/sessions.json`; the adapter launches OMP with `--session-id <uuid>` so stopping and resuming the same Open WebUI conversation continues the same OMP session, including after a proxy restart. Without the header, one long-lived OMP process runs as before. The service passes `configs/voice-omp-overlay.yml` with `--config`; the overlay selects the `deepseek` model preset and disables OMP's advisor runtime and `autoResume` for voice sessions only. It also passes `--omp-model openrouter/deepseek/deepseek-v4.1-flash-1214` because a resumed OMP session restores its committed-head model and ignores the preset override; the explicit model flag keeps resumed voice chats on DeepSeek. The regular interactive OMP config keeps its selected preset, advisor, and auto-resume.
- Only the final assistant message is sent back to HF, and only its `text` blocks. Thinking blocks, tool calls, tool results, bash/eval output, and assistant updates from earlier tool loops are ignored. If the final assistant message has no text, the adapter replies `Done.`
- HF's non-streaming warmup probe (`You are a helpful assistant` / `Hello`) is answered locally with `Hello!` so startup does not consume an OMP turn.
- HF's background history compaction requests are answered locally as deterministic JSON memory summaries without tool output. In chat-keyed mode, each Open WebUI realtime call starts with only the new user message and continues the mapped OMP session without replaying history. Without the chat header, a changed conversation history, including one rewritten by HF compaction, restarts the OMP process for a clean conversation and a new saved OMP session.
- Continuing turns send only the new user message. Requests are serialized. Streaming replies send SSE keepalives every 5 seconds while OMP works. If the client disconnects, the adapter sends OMP's `abort` command and terminates the process if it does not settle within 5 seconds.
- Interactive OMP dialogs are cancelled instead of stalling the turn. Tool approvals are handled by `--auto-approve`.
- The WebSocket shim on `192.168.100.19:8767` proxies `/v1/realtime` to HF `ws://192.168.100.19:8765/v1/realtime`. It forces HF `turn_detection.create_response=false` and `interrupt_response=false` so the shim owns interruption and response creation.
- While a response is active, the shim suppresses `input_audio_buffer.speech_started` and ordinary transcripts to Open WebUI. That keeps Open WebUI playback running instead of clearing audio mid-sentence.
- Ordinary speech while OMP is working goes to omp RPC `steer`; the hidden transcript is removed from HF conversation history so it is not replayed. Ordinary speech after OMP has finished the current turn is kept as a hidden HF user item; once `response.done` arrives the shim sends `response.create`, producing a normal follow-up turn.
- Interrupt phrases are standalone utterances only, anchored to the whole transcript (never mid-sentence): `stop`, `stop that`, `stop talking`, `cancel it`, `cancel that`, `abort`, `hang on a second`, `hold on`, `wait a moment`, `never mind`, `forget it`, and polite prefixes/suffixes such as `please stop right now`. An interrupt forwards the transcript to Open WebUI so it clears playback and cancels the active response, removes the item from HF history, clears pending hidden follow-ups, and converts the browser's follow-up `response.create` into an empty completed response so OMP is not prompted with the interrupt phrase.
- Speaker echo guard: the shim tracks assistant `response.output_audio_transcript.delta/done` text and per-response playback end, extending playback by each audio chunk and preserving gaps between progress phrases. During an active response and estimated playback tail (5 second margin) it suppresses VAD events and stores the assistant text audible when speech started. At transcript completion it compares against the current or stored snapshot, drops full echoes, and strips a contiguous assistant echo from mixed transcripts so only the user remainder is steered or followed up. Consecutive hidden follow-ups are capped at 3 without a visible user turn or interrupt to stop a mistranscribed echo loop. This is a lexical guard, not acoustic echo cancellation; headphones remain the most reliable full-duplex option.
- Hidden steering/follow-up transcripts reach OMP and HF, and do not appear in Open WebUI chat history. OMP does store them in its saved session.

### Echo feedback loop notes

With speakers, the browser microphone captures assistant TTS audio. HF's server VAD remains active during assistant playback (`VAD/vad_handler.py:564-644`) and emits `speech_started` plus transcripts. Open WebUI already disables HF-side cancellation (`turn_detection.interrupt_response=false`, `create_response=false` at `routers/audio/realtime.py:486-499`), so HF logs `speech during response: interrupt_response disabled, ignoring`. The actual canceller is Open WebUI's browser: `RealtimeCall` pauses playback on every `speech_started` (`realtime.ts:366-371`) and calls `stopSpeaking()` on every non-empty transcript (`realtime.ts:374-387`), which sends `response.cancel` and clears the AudioWorklet queue (`realtime.ts:683-709`). With headphones there is no acoustic loop, so conversation flows normally.

Open WebUI config cannot disable that browser behavior. `audio.realtime.input_params` is null and only affects `audio.input`; HF v1.1.0 applies only `threshold` and `silence_duration_ms` from `turn_detection`, and a partial `turn_detection` object replaces the whole object because of the dict spread. Raising threshold or `min_speech_ms` for HF only reduces sensitivity and hurts quiet barge-in. HF v1.1.0's server path has no echo-cancellation flag or VAD gate during playback; its local mic-blocking flags are for the `talk` client only.

The browser runs on an Android phone in Firefox Mobile with Open WebUI; cachyos PipeWire and VBAN sinks are not in this path. Firefox requests `echoCancellation: true` (`realtime.ts:145-147`), but the phone speaker output still reached the phone microphone and was transcribed by HF. Treat this as insufficient echo cancellation in the Firefox Mobile/Web Audio speaker path. With headphones the acoustic loop disappears. The shim's policy suppression and lexical echo guard handle the self-interrupt/feedback path at the WebSocket boundary without disabling ordinary steering during work; headphones remain the reliable full-duplex option. Verify Firefox Mobile Android `getUserMedia` track settings and speaker/microphone routing if tuning the browser side.

### HF server flags

`configs/speech-realtime.service` runs the Hugging Face speech-to-speech checkout at `~/repos/speech-to-speech` with its existing `.venv`. It listens on `192.168.100.19:8765` with two pipelines and `--stream_batch_sentences 3`, and keeps HF's STT and TTS on the local speech stack:

```sh
--stt openai \
--openai_stt_base_url http://127.0.0.1:9900/v1 \
--openai_stt_api_key= \
--openai_stt_model cohere-transcribe-2.0 \
--openai_stt_response_format json \
--tts openai \
--openai_tts_base_url http://127.0.0.1:8003/v1 \
--openai_tts_api_key= \
--openai_tts_model Qwen3-TTS-12Hz-1.7B-CustomVoice \
--openai_tts_voice ryan \
--openai_tts_response_format wav
```

The LLM backend flags point HF at the OMP adapter:

```sh
--llm_backend chat-completions \
--model_name omp \
--responses_api_base_url http://127.0.0.1:8766/v1 \
--responses_api_stream
```

VAD background-noise tuning adds `--thresh 0.7` and `--min_speech_ms 500` to `speech-realtime.service`, requiring stronger speech confidence and at least 500 ms of active speech for a new turn. Other people's voices are still valid speech to VAD; speaker filtering needs push-to-talk or a separate speaker-verification layer.

No API key is required for the loopback adapter. The adapter ignores HF's tool definitions and Open WebUI instructions, so voice turns go directly to the persistent OMP session with its appended voice prompt. The prompt asks for short, natural spoken sentences, plain words without markdown or tool narration, and treats repeated or garbled transcripts as speech-to-text noise rather than echo to comment on. OMP uses its normal provider login and settings; if your provider uses environment variables, put them in `~/.config/speech-realtime.env`. The unit runs `configs/run-speech-omp-proxy.sh`, which sources the file with shell syntax before `exec`, so `export KEY=value` lines work and systemd never logs their contents. Never commit that file.

Open WebUI Admin Settings -> Audio -> Realtime should point at the Go shim, which proxies to HF:

| Setting | Value |
|---|---|
| Enabled | on |
| Provider | `openai` |
| Auth type | `api_key` |
| API base URL | `http://192.168.100.19:8767/v1` |
| API key | any nonempty dummy value, for example `speech-local` |
| Model | `omp` (HF ignores the query parameter) |
| Voice | `ryan` |
| Transcription model | `cohere-transcribe-2.0` |

Open WebUI upstream carries a small patch on branch `voice/chat-id-header` in the `benkalmus/open-webui` fork: the realtime backend adds `X-OpenWebUI-Chat-Id` to the upstream WebSocket handshake. The Go shim consumes the header and does not forward it to HF. On opti, the fork lives at `~/repos/open-webui`; `~/repos/ollama-openwebui/docker-compose.yml` builds its custom layer from the locally built `open-webui-voice:local` source image, and `~/repos/ollama-openwebui/update.sh` pulls the branch, rebuilds that image, and restarts the container.

Optional flags: `--omp-model <model>` pins the OMP model (default uses OMP's selected model), `--omp-config <path>` passes an OMP config overlay via `--config`, `--heartbeat-interval <seconds>` changes the SSE keepalive interval, `--realtime-listen` changes the shim listen address (empty disables it), `--realtime-upstream` changes the HF WebSocket URL, and `--session-map` changes the chat-to-OMP-session store path. The default model id advertised to HF is `omp`.

### Service and checks

`configs/speech-omp-proxy.service` and `configs/speech-realtime.service` are tracked. Build the Go binary, then install and start them:

```sh
cd ~/repos/llm-inference/speech-omp-proxy
go build -o speech-omp-proxy ./cmd/speech-omp-proxy
ln -sfn ~/repos/llm-inference/configs/speech-omp-proxy.service ~/.config/systemd/user/
ln -sfn ~/repos/llm-inference/configs/speech-realtime.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now speech-omp-proxy.service speech-realtime.service
curl http://127.0.0.1:8766/health
curl http://192.168.100.19:8765/v1/pool
```

`speech-realtime.service` expects the HF checkout and virtualenv at `~/repos/speech-to-speech`, and starts `llama-swap.service` and `speech-tts-proxy.service` when they are not already running. The Chat Completions adapter listens on loopback only; the Realtime shim listens on the LAN so Open WebUI can reach it. Anyone who can reach the LAN-bound shim or HF server can ask OMP to run tools on this machine. Keep Open WebUI authentication enabled.

Tests:

```sh
cd ~/repos/llm-inference/speech-omp-proxy
gofmt -w cmd internal
go build ./...
go vet ./...
go test -race ./...
cd ~/repos/llm-inference/speech-proxy
/usr/bin/python3 -m unittest -v test_tts_proxy.py
```

The Go tests cover RPC transport and chunk reassembly, abort and steering against a fake OMP peer, conversation reuse, Chat Completions parsing/streaming/keepalives, anchored interrupt classification, WebSocket steering/follow-up/interrupt flows, session.update policy enforcement, and assistant-echo filtering.

## Progress narration

Two independent paths cover long pauses:

- **Realtime Open WebUI voice:** `speech-omp-proxy` streams short single-sentence Chat Completions text deltas while an OMP chat turn is still running. The first update is emitted after 1.5 s; later updates repeat after a random 15–22 s delay, rotating phrases such as "Working on it." and "Still working on it." Each progress delta ends with a U+241E flush marker that HF strips before `state.clean_text`, assistant history, and transcript output; HF flushes the phrase immediately as one TTS request instead of holding the last sentence for the next update. The progress timer stops before the final answer chunks; TTS requests stay sequential, so progress speech does not overlap the model's actual answer. Warmup, compaction, and non-streaming requests are skipped. Progress text currently remains visible in the Open WebUI transcript.
- **omp dictation/TUI:** `omp-config/omp/.omp/agent/extensions/voice-progress.ts` plays short progress phrases through the same proxy when an omp turn runs long: "Working on it." after 1.8 s and "Still looking into it." after another 20 s. It only runs in the main interactive omp session, not subagents. Phrases are cached under `~/.cache/omp-voice-progress/` with the voice name in the cache key. Restart omp after changing the extension.

## Operations

```sh
systemctl --user status llama-swap.service speech-tts-proxy.service speech-omp-proxy.service speech-realtime.service
journalctl --user -u llama-swap.service -u speech-tts-proxy.service -u speech-omp-proxy.service -u speech-realtime.service -f
```

Quick checks:

```sh
curl http://192.168.100.19:9900/health  # LAN
curl http://100.64.0.1:9900/health      # Tailscale
curl http://192.168.100.19:8003/health  # Open WebUI LAN
curl http://100.64.0.1:8003/health      # omp Tailscale
curl http://192.168.100.19:8003/v1/models
curl http://192.168.100.19:9900/running
curl http://127.0.0.1:8766/health        # OMP adapter, cachyos loopback
curl http://192.168.100.19:8765/v1/pool   # HF realtime server, LAN
ss -ltnp | grep -E ':(8766|8767)\b'       # Go adapter and realtime shim
```
