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
- `livekit-omp/configs/`: Example systemd user units; not installed by this branch. Keep them disabled while the HF stack is still active. The worker unit uses a separate `~/.local/state/livekit-omp/sessions.json` so both stacks cannot overwrite the shared mapping file; switch it to the existing `speech-omp-proxy/sessions.json` only after stopping the HF service. The agent unit uses the LiveKit `devkey`/`secret` placeholders for local `--dev` runs; replace `LIVEKIT_*` with real keys for a non-dev LiveKit server.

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
