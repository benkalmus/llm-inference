# LiveKit OMP voice backend

Core backend for a conversational voice agent with asynchronous OMP tool work. The existing HF speech-to-speech stack remains on `master` and in the installed systemd units while this branch is developed.

## Stable identity

- `chat_id == LiveKit room name == Open WebUI chat UUID`.
- The `omp_task` tool sends `chat_id` to the Go worker.
- The Go worker uses the existing `ompagent` session store, so a room name always resolves to the same persistent OMP session UUID.
- The agent closes its LiveKit job and deletes the room when the linked participant disconnects, so reconnecting the same chat ID creates a fresh room and dispatches a new agent job that still resolves to the same OMP session.
- The future Open WebUI realtime bridge will create/join a room using the Open WebUI chat ID, so it never mints room-local conversation IDs.

## Components

- `livekit-omp/livekit_omp/agent.py`: LiveKit Agents process. Fast conversational LLM, local Cohere STT and Qwen3-TTS through the OpenAI-compatible plugins, Silero VAD, and async OMP tools (`omp_task`, `cancel_omp_task`, `steer_omp_task`).
- `speech-omp-proxy/cmd/voice-omp-worker`: Go HTTP worker wrapping `internal/ompagent` and `internal/worker`. The worker is Go; the LiveKit Agents SDK requires Python, so the thin agent process uses Python.
- `livekit-omp/scripts/audio_client.py`: Python LiveKit RTC client used by the e2e harness.
- `speech-omp-proxy/cmd/livekit-bridge`: Go bridge that accepts Open WebUI's OpenAI Realtime WebSocket API and joins the LiveKit room named by `X-OpenWebUI-Chat-Id`. It also exposes `/livekit/token` on `--token-listen` for direct LiveKit clients.
- `livekit-omp/configs/`: Example systemd user units; not installed by this branch. Keep them disabled while the HF stack is still active. The worker unit uses a separate `~/.local/state/livekit-omp/sessions.json` so both stacks cannot overwrite the shared mapping file; switch it to the existing `speech-omp-proxy/sessions.json` only after stopping the HF service. The agent unit uses the LiveKit `devkey`/`secret` placeholders for local `--dev` runs; replace `LIVEKIT_*` with real keys for a non-dev LiveKit server. The bridge requires `LIVEKIT_BRIDGE_TOKEN`; Open WebUI's Realtime API key must equal that token.

## Open WebUI / Conduit bridge

Build the bridge (the LiveKit media SDK needs the `nolibopusfile` tag on this machine):

```bash
cd /home/benkalmus/repos/llm-inference/speech-omp-proxy
go build -tags nolibopusfile -o livekit-bridge ./cmd/livekit-bridge
```

Run it with a LAN listener for Open WebUI and a tailnet listener for direct clients:

```bash
./livekit-bridge \
  --listen 192.168.100.19:8780 \
  --token-listen 100.64.0.1:8781 \
  --livekit-url ws://127.0.0.1:7880
```

Provide `LIVEKIT_API_KEY`, `LIVEKIT_API_SECRET`, and `LIVEKIT_BRIDGE_TOKEN` through the environment or matching flags. In Open WebUI **Admin Settings -> Audio -> Voice calls**, set **Call mode** to **Realtime**, **Provider** to **OpenAI / compatible**, **API Base URL** to `http://192.168.100.19:8780/v1`, **Voice Model** to `omp`, **Voice** to `ryan`, **Input Transcription Model** to `cohere-transcribe-2.0`, and **API Key** to the same value as `LIVEKIT_BRIDGE_TOKEN`. Open WebUI then sends `Authorization: Bearer <token>` and `X-OpenWebUI-Chat-Id`; the bridge validates the token and joins the LiveKit room with that chat ID. Conduit through Open WebUI uses the same path. Open WebUI omits the chat ID for new unsaved chats; the bridge then generates an ephemeral room, so voice starts immediately but OMP session persistence begins once the chat has a real ID.

The bridge ignores Open WebUI's `session.update` instructions, tools, and `conversation.item.create` chat snapshot. The LiveKit agent owns the system prompt, tools, VAD, STT, LLM, and TTS. The bridge synthesizes `input_audio_buffer.speech_started/stopped`, user transcription, `response.created`, assistant transcript, audio deltas, and `response.done` events so Open WebUI saves voice turns in chat history.

The token endpoint returns a room-scoped join token for direct clients and requires the same `Authorization: Bearer <token>` header:

```bash
curl -H "Authorization: Bearer $LIVEKIT_BRIDGE_TOKEN" \
  'http://100.64.0.1:8781/livekit/token?room=<chat-id>&identity=android'
```

The bridge does not serve a browser UI. The LiveKit server on `7880` is only the signaling/WebRTC server. For a browser client, use an HTTPS LiveKit client page; microphone access on a non-localhost HTTP page is blocked by browsers. LiveKit's hosted Meet demo and Agents Playground are cloud-oriented; the bridge's token endpoint is for a direct client you run or build.

## Run e2e locally

```bash
cd /home/benkalmus/repos/llm-inference/livekit-omp
uv sync
.venv/bin/python scripts/make_clips.py --out-dir /tmp/livekit-omp-clips
.venv/bin/python scripts/e2e.py --clips-dir /tmp/livekit-omp-clips
```

`--fake-speech` replaces STT/TTS with deterministic local fakes and needs no GPU or llama-swap model. Without it, the harness uses the real local Cohere STT and Qwen3-TTS endpoints, OpenRouter for the conversational model, and OMP for background tasks. The harness starts and stops `livekit-server --dev`, the Go worker, and the Python agent, then prints a JSON result.

## E2E results recorded on 2026-12-26
 
 - Fake speech: pass. Conversation, background task, unrelated turn, follow-up result, resume with the same OMP mapping, steering accepted, and worker cancellation reached `cancelled`.
 - Real speech: pass. First response audio arrived `0.81s` after the input clip ended; OMP task result was spoken (`zebra`); resume reused mapping `5a67d76f-ddfe-43b0-99da-e4484ccb832f`; steering accepted; cancellation state `cancelled`.
 - Open WebUI bridge fake speech: pass. Token endpoint returned room-scoped metadata, bridge handshake completed `session.created`/`session.updated`, user transcripts arrived, assistant audio deltas and transcripts arrived, and the OMP task follow-up spoke `zebra`.
- Open WebUI bridge real speech: pass. Local STT transcribed the hello clip, the bridge delivered `response.output_audio.delta` PCM and `Two plus two is four.` transcript, the background OMP task follow-up delivered `zebra` audio/transcript, and the token endpoint returned a room-scoped token.
 
Run the bridge e2e with:

```bash
cd /home/benkalmus/repos/llm-inference/livekit-omp
.venv/bin/python scripts/bridge_e2e.py --fake-speech
# or with real clips:
.venv/bin/python scripts/bridge_e2e.py --clips-dir /tmp/livekit-omp-clips
```

## End-to-end acceptance criteria

Run against a local `livekit-server --dev`, the Go worker, the Python agent, and the existing local llama-swap speech services when they are idle.

1. **Conversation turn**
   - User speech is transcribed by the local STT endpoint.
   - The agent answers directly without invoking OMP.
   - First audio response is received within 5 seconds of the end of the user clip, and the transcript contains the expected answer.
2. **Background OMP task**
   - A task request produces an immediate spoken acknowledgement before the OMP task finishes.
   - While the task is running, a second unrelated conversational question receives a direct answer.
   - When the task completes, the agent speaks a follow-up containing the task result token.
   - The worker logs/API and OMP session files show one mapped session for the room.
3. **Conversation resume**
   - Disconnect and reconnect the same room name.
   - A new OMP task reuses the same session mapping and can recall the prior OMP turn.
4. **Cancel and steer**
   - A queued task can be cancelled without running.
   - A running task accepts steering and can be cancelled.
   - Worker tests cover invalid input, missing/terminal task conflicts, SSE terminal events, and single-worker serialization.
   - Agent tools expose cancel and steer; the e2e harness verifies the worker API paths for both.
5. **No regressions**
   - HF speech-to-speech systemd files, ports `8765/8766/8767`, and the existing `speech-omp-proxy` remain untouched and running.

## Edge cases tracked

- No-header/unkeyed and mapped session identity remain covered by existing `ompagent` tests.
- Empty `chat_id` or prompt is rejected by the worker.
- Task queue serializes execution through one `Agent`.
- Tool cancellation calls the worker cancel endpoint.
- Results arriving after an unrelated user turn are still spoken (LiveKit async tool reply template).
- Turnless/no-op tasks are not handed off by the existing session layer.
