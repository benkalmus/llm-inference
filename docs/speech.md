# Speech stack

Local speech for omp, Open WebUI, and Paseo runs on cachyos. opti no longer runs Speaches.

## Services

| Service | Where | Port | Purpose |
|---|---|---|---|
| `speaches` | cachyos Docker | `0.0.0.0:8002` | Optional Kokoro fallback TTS and legacy Whisper Base STT fallback; not managed by llama-swap |
| `llama-swap.service` | cachyos systemd user | `0.0.0.0:9900` | LLM and speech model manager; starts speech.cpp on demand and unloads after 300 s idle |
| `speech-tts-proxy.service` | cachyos systemd user | `0.0.0.0:8003` | Local custom TTS cleanup proxy in front of llama-swap |
| `speech-omp-proxy.service` | cachyos systemd user | `127.0.0.1:8766` | OMP Chat Completions adapter for the HF realtime voice server |
| `speech-realtime.service` | cachyos systemd user | `192.168.100.19:8765` | Hugging Face speech-to-speech realtime server for Open WebUI voice |

WARN: `llama-swap` listens on `0.0.0.0:9900` with no API key. It is reachable from the LAN as well as Tailscale. The TTS proxy listens on `0.0.0.0:8003` so Open WebUI uses the LAN IP `192.168.100.19` while omp and Paseo use the Tailscale IP `100.64.0.1`; it calls llama-swap over loopback. The HF realtime server listens on `192.168.100.19:8765` without its own authentication so the Open WebUI container on opti can reach it. Keep Open WebUI authentication enabled.

### Why each service exists

`llama-swap.service` is the single owner of GPU VRAM. Before it managed speech, speech.cpp stayed resident and held about 5 GB while idle, competing with local LLM configs near the 24 GB limit. llama-swap starts a backend on the first request for that model, waits for its `/health` check, proxies the request, and stops the backend after its idle TTL. It swaps models when the requested model changes. Speech uses `ttl: 300`; loading an LLM swaps speech out immediately, and loading speech swaps the warm LLM out. The first request after unload pays load time (about 3.2 s for TTS and 1.4 s for STT); warm requests are about 0.29 s and 0.13 s.

The speech backends are not standalone services. They are children of llama-swap, bound to loopback ports:

- `Qwen3-TTS-12Hz-1.7B-CustomVoice` runs `speech serve qwen3-tts-1.7b:q6_k --language en --voice aiden --instructions "Speak calmly in a warm, mature tone."`.
- `cohere-transcribe-2.0` runs `speech serve cohere-transcribe-2.0:q6_k --language en`.

`speech-tts-proxy.service` owns TTS text cleanup and request normalization. Qwen3-TTS speaks assistant output poorly when it contains code blocks, tables, links, JSON, or markdown markers. llama-swap can route and swap requests, but it does not rewrite payloads. The proxy strips or rewrites that content, maps unsupported voices and formats, sets the backend model, and forwards the normalized request to llama-swap. It also answers `/health` and `/v1/models` locally so discovery calls do not wake the GPU.

`speech-tts-proxy.service` is not an upstream project. `speech-proxy/tts_proxy.py` is a local stdlib Python script written for this stack and maintained in this repository. Its tests are in `speech-proxy/test_tts_proxy.py`.

`speaches` is the optional CPU fallback. It runs an OpenAI-compatible server with Kokoro TTS and legacy Whisper Base STT, independent of llama-swap. Clients do not point at it by default. It is not started automatically; start it only when you want the fallback.

Open WebUI still runs on opti in Docker. Its STT calls `192.168.100.19:9900`; its TTS calls `192.168.100.19:8003`. omp and Paseo keep using the Tailscale IP `100.64.0.1` for STT and TTS.

Clients:

| Client | STT | TTS |
|---|---|---|
| omp dictation | `cachyos-speech-stt`, model `cohere-transcribe-2.0` | `cachyos-qwen-tts`, model `Qwen3-TTS-12Hz-1.7B-CustomVoice`, voice `aiden` |
| Open WebUI | base URL `http://192.168.100.19:9900/v1`, model `cohere-transcribe-2.0` | base URL `http://192.168.100.19:8003/v1`, voice `aiden` |
| Paseo | base URL `http://100.64.0.1:9900/v1`, model `cohere-transcribe-2.0` | base URL `http://100.64.0.1:8003/v1`, voice `aiden` |

## TTS model choice

Qwen3-TTS 1.7B CustomVoice Q6_K is the current quality pick for this card. It runs on the RX 7900 XTX through speech.cpp Vulkan and uses less VRAM than Q8_0 while keeping equivalent or better recognition accuracy in the speech.cpp benchmark. Kokoro stays installed in Speaches as a CPU fallback for speech output; dictation uses Cohere Transcribe 2 on the GPU.

The speech server uses voice `aiden` with the default instruction:

```text
Speak calmly in a warm, mature tone.
```

llama-swap manages both speech models with `ttl: 300`. It starts Qwen3-TTS or Cohere Transcribe 2 on the first request and stops the backend after 300 seconds without requests. Loading a speech model unloads the warm LLM, and loading an LLM unloads speech, so idle speech holds no VRAM. The first request after unload waits for the model to load (about 1 second for STT, a few seconds for TTS); later requests are fast.

## STT model choice

Cohere Transcribe 2 Q6_K is the primary speech-to-text model. It runs on the RX 7900 XTX through speech.cpp Vulkan with `--language en` and is Apache 2.0 licensed.

It has the best published English accuracy of the tested local models (4.97% average WER on the Open ASR Leaderboard, versus 6.15% for Qwen3-ASR 1.7B and 7.04% for Parakeet TDT 0.6B v3) and held up better on distant-microphone audio. Local speech.cpp measurements on two 8 second synthetic speech clips on the RX 7900 XTX:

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
Speak calmly in a warm, mature tone.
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

It also maps old or unsupported fields: unknown voices become `aiden`, unsupported response formats become `wav`, and unsupported options such as `speed` are dropped before the Qwen3-TTS backend sees them.

Unit tests:

```sh
cd ~/repos/llm-inference/speech-proxy
/usr/bin/python3 -m unittest -v test_tts_proxy.py
```

## Realtime voice OMP adapter

Open WebUI Realtime keeps using the Hugging Face Speech-to-Speech server as its voice front end. The HF server uses the local OMP adapter as its Chat Completions LLM backend:

```text
Open WebUI voice -> HF speech-to-speech (VAD, STT, TTS) -> omp_proxy.py (127.0.0.1:8766) -> persistent omp --mode rpc session
```

`speech-proxy/omp_proxy.py` exposes `POST /v1/chat/completions`, `GET /v1/models`, and `GET /health`. It starts one long-lived `omp --mode rpc` process with `--no-session --auto-approve --allow-home --cwd ~`, so voice requests have the normal OMP tools and full machine access. The adapter appends a short voice prompt and does not change Open WebUI.

What the adapter owns:

- Only the final assistant message is sent back to HF, and only its `text` blocks. Thinking blocks, tool calls, tool results, bash/eval output, and assistant updates from earlier tool loops are ignored. If the final assistant message has no text, the adapter replies `Done.`
- HF's non-streaming warmup probe (`You are a helpful assistant` / `Hello`) is answered locally with `Hello!` so startup does not consume an OMP turn.
- HF's background history compaction requests are answered locally as deterministic JSON memory summaries without tool output. A changed conversation history, including one rewritten by HF compaction, restarts the OMP process for a clean session.
- One persistent OMP process serves the active voice conversation. Continuing turns send only the new user message. Requests are serialized.
- Streaming replies send SSE keepalives every 5 seconds while OMP works, which keeps HF's 20 second read timeout alive. If the client disconnects, the adapter sends OMP's `abort` command and terminates the process if it does not settle within 5 seconds.
- Interactive OMP dialogs are cancelled instead of stalling the turn. Tool approvals are handled by `--auto-approve`.

### HF server flags

`configs/speech-realtime.service` runs the Hugging Face speech-to-speech checkout at `~/repos/speech-to-speech` with its existing `.venv`. It listens on `192.168.100.19:8765` with two pipelines and `--stream_batch_sentences 1`, and keeps HF's STT and TTS on the local speech stack:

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
--openai_tts_voice aiden \
--openai_tts_response_format wav
```

The LLM backend flags point HF at the OMP adapter:

```sh
--llm_backend chat-completions \
--model_name omp \
--responses_api_base_url http://127.0.0.1:8766/v1 \
--responses_api_stream
```

No API key is required for the loopback adapter. The adapter ignores HF's tool definitions and Open WebUI instructions, so voice turns go directly to the persistent OMP session with its appended voice prompt. OMP uses its normal provider login and settings; if your provider uses environment variables, put them in `~/.config/speech-realtime.env`, which the adapter unit loads when present. Never commit that file.

Open WebUI Admin Settings -> Audio -> Realtime should point at HF:

| Setting | Value |
|---|---|
| Enabled | on |
| Provider | `openai` |
| Auth type | `api_key` |
| API base URL | `http://192.168.100.19:8765/v1` |
| API key | any nonempty dummy value, for example `speech-local` |
| Model | `omp` (HF ignores the query parameter) |
| Voice | `aiden` |
| Transcription model | `cohere-transcribe-2.0` |

Optional adapter flags: `--omp-model <model>` pins the OMP model (default uses OMP's selected model), and `--heartbeat-interval <seconds>` changes the SSE keepalive interval. The default model id advertised to HF is `omp`.

### Service and checks

`configs/speech-omp-proxy.service` and `configs/speech-realtime.service` are tracked. Install and start them:

```sh
ln -sfn ~/repos/llm-inference/configs/speech-omp-proxy.service ~/.config/systemd/user/
ln -sfn ~/repos/llm-inference/configs/speech-realtime.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now speech-omp-proxy.service speech-realtime.service
curl http://127.0.0.1:8766/health
curl http://192.168.100.19:8765/v1/pool
```

`speech-realtime.service` expects the HF checkout and virtualenv at `~/repos/speech-to-speech`, and starts `llama-swap.service` and `speech-tts-proxy.service` when they are not already running. The adapter listens on loopback only. Anyone who can reach the LAN-bound HF server can ask OMP to run tools on this machine. Keep Open WebUI authentication enabled.

Tests:

```sh
cd ~/repos/llm-inference/speech-proxy
/usr/bin/python3 -m unittest -v
```

`test_omp_rpc.py` covers the RPC transport and abort path against `fake_omp_rpc.py`; `test_omp_proxy.py` covers request classification, conversation reuse, reply filtering, SSE keepalives, warmup, and compaction.

## Progress narration

`omp-config/omp/.omp/agent/extensions/voice-progress.ts` plays short progress phrases through the same proxy when an omp turn runs long:

- after 1.8 s: "Working on it."
- after another 20 s: "Still looking into it."

It only runs in the main interactive omp session, not subagents. Phrases are cached under `~/.cache/omp-voice-progress/`. Restart omp after changing the extension.

## Operations

```sh
docker compose -f ~/repos/llm-inference/speaches/docker-compose.yml ps
systemctl --user status llama-swap.service speech-tts-proxy.service speech-omp-proxy.service speech-realtime.service
journalctl --user -u llama-swap.service -u speech-tts-proxy.service -u speech-omp-proxy.service -u speech-realtime.service -f
```

To use the Kokoro fallback, start Speaches with `docker compose -f ~/repos/llm-inference/speaches/docker-compose.yml up -d`, stop `speech-tts-proxy.service`, and point omp and Paseo TTS at `http://100.64.0.1:8002/v1` and Open WebUI TTS at `http://192.168.100.19:8002/v1` with model `speaches-ai/Kokoro-82M-v1.0-ONNX` and voice `am_michael`.

Quick checks:

```sh
curl http://192.168.100.19:8002/health   # Open WebUI LAN, only when Speaches is started
curl http://100.64.0.1:8002/health      # omp/Paseo Tailscale, only when Speaches is started
curl http://192.168.100.19:9900/health  # LAN
curl http://100.64.0.1:9900/health      # Tailscale
curl http://192.168.100.19:8003/health  # Open WebUI LAN
curl http://100.64.0.1:8003/health      # omp/Paseo Tailscale
curl http://192.168.100.19:8003/v1/models
curl http://192.168.100.19:9900/running
curl http://127.0.0.1:8766/health        # OMP adapter, cachyos loopback
curl http://192.168.100.19:8765/v1/pool   # HF realtime server, LAN
```
