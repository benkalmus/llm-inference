# Voice parity with ChatGPT realtime mode

Design and decision log for the self-hosted voice stack (Open WebUI → Go bridge →
LiveKit → Python agent → Go OMP worker → OMP process). Goal: match ChatGPT realtime
voice mode using only this machine and OpenRouter. Each gap below lists what ChatGPT
does, what the stack does today, the options considered, the choice, and the cost
accepted. Updated as each step lands.

## Current stack

| Layer | Component | Detail |
| --- | --- | --- |
| Frontend | Open WebUI voice call | Browser mic/speaker, `X-OpenWebUI-Chat-Id` header |
| Bridge | `speech-omp-proxy` livekit-bridge | Stable room id from chat/user/token (`resolveChatID`) |
| Transport | LiveKit server | Ephemeral rooms, audio + data topics |
| Agent | `livekit-omp` Python agent | claude-haiku-5.5 conversational LLM, overlap router, echo guard |
| Worker | `voice-omp-worker` Go service | Task queue, OMP session process, voice store, dialogs |
| STT | cohere-transcribe-2.0 (llama-swap :9900) | Text only, no emotion |
| TTS | Qwen3-TTS-12Hz-1.7B-CustomVoice (tts_proxy :8003) | Per-request `instructions`, voice `ryan` |
| Memory | SQLite voice store + sessions.json | Spoken turns and chat→session map |

## Parity gaps and decisions

### 1. Expressive, intentional TTS (emotion, intonation, emphasis)

**ChatGPT:** varies tone, pace, and emotion with context; sounds intentional.
**Today:** Qwen3-TTS CustomVoice runs one generic instruction at temperature 0.65, so
prosody drifts randomly between calm, frantic, chaotic, and whisper.
**Options:**
- (a) Pin one instruction and lower temperature. Consistent but flat; loses emotion.
- (b) Let the conversational LLM emit a style tag per reply. Extra latency and a
  fragile contract with the model.
- (c) Classify the assistant text at synthesis time and pick a delivery instruction.
  No extra model call, fully testable, context-driven.
**Choice:** (c). A `ContextTTS` subclass of the OpenAI TTS plugin classifies each
utterance into a delivery mode and sets the Qwen3-TTS `instructions` field before the
`ChunkedStream` snapshots options. Modes: neutral, urgent, lively, soft, serious.
**Cost:** keyword classifier can misfire on mixed-tone text; accepted because the
fallback is the neutral instruction, which is the current behaviour.

### 2. STT emotion and paralinguistics

**ChatGPT:** hears tone, hesitation, emphasis in the user's voice.
**Today:** cohere-transcribe-2.0 emits text only.
**Options:** (a) add an audio-capable STT that tags emotion; (b) accept text-only STT.
**Choice:** (b) for now. An audio model needs GPU residency and a new endpoint; the
TODO.md "Audio-native and sound understanding" item already tracks revisiting this.
Raised as a parity TODO, not implemented.

### 3. OMP session control (new, switch, swap)

**ChatGPT:** one continuous conversation; no explicit session control.
**Today:** one persistent OMP session per chat, created on first task, never changed.
**Options:**
- (a) Worker HTTP endpoints + agent tools for new/switch/swap.
- (b) Spoken phrases only, parsed in the agent.
**Choice:** (a). The worker owns the session map, so mutation lives there; the agent
exposes `omp_new_session`, `omp_switch_session`, `omp_swap_session` tools. New session
mints a UUID and rebinds the chat; switch points the chat at another saved session;
swap exchanges two chats' sessions for multitasking.
**Cost:** rebinding discards the live OMP process for that chat and relaunches on the
next task; the spoken transcript survives in the voice store.

### 4. Voice chat history under context size

**ChatGPT:** keeps the whole conversation in context, compacts when needed.
**Today:** the agent seeds `chat_ctx` from the last 10 voice turns and lets it grow
unbounded for the life of the room.
**Options:** (a) rolling window trimming the oldest items; (b) summarize-and-compact.
**Choice:** (a) rolling window first. The voice store is the durable record, so
trimming `chat_ctx` only bounds the LLM prompt, never the history. Compaction can be
added if a window proves too lossy.
**Cost:** very old turns drop from the live prompt but remain searchable via
`omp_transcript` and `omp_search`.

### 5. On-the-fly voice switching and self-reconfiguration

**ChatGPT:** pick a voice in settings; no voice-driven reconfiguration.
**Today:** voice is fixed at session build from `OMP_VOICE_TTS_VOICE`.
**Options:** (a) agent tool that updates the TTS voice and rewrites the agent config;
(b) rebuild the session.
**Choice:** (a). A `omp_set_voice` tool calls `update_options(voice=...)` on the live
TTS and persists the choice; a self-reconfiguration path lets the user ask the agent to
improve its own config through an OMP task.
**Cost:** voice change applies to the next utterance, not the one in flight.

### 6. Latency

**ChatGPT:** sub-second turn taking.
**Today:** post-warmup latency is the target; not yet measured end to end.
**Options:** measure with an e2e harness, then tune the slowest stage.
**Choice:** build an e2e latency harness (bridge → agent → worker → store) and tune
until the hardware/network plateau. Iterative; see the latency section below as it lands.

### 7. Barge-in and interruption

**ChatGPT:** full-duplex, interrupts and is interrupted naturally.
**Today:** session-wide interruption is disabled so the overlap router sees
transcripts; stop keywords force-interrupt; backchannels steer without stopping.
**Choice:** keep the overlap router. It is the open-source approximation of ChatGPT's
turn taking and already handles echo, backchannels, and stop words.

## Remaining parity TODOs

Tracked in TODO.md under "ChatGPT realtime voice parity gaps".

- STT emotion/paralinguistics (gap 2): needs an audio-capable model.
- True full-duplex speech-to-speech (replaces the cascade brain): deferred, see
  TODO.md "Audio-native and sound understanding". Candidate models researched in
  docs/voice-research.md "Local speech-to-speech candidates": Haru-4B (~12 GB) and
  PersonaPlex-7B (~9.7 GB FP8) fit the RX 7900 XTX; the open risk is the AMD frame loop.
- Visual context (ChatGPT voice-with-video): no camera path in the stack yet.
- Progressive audio streaming from the LLM: the conversational LLM is text-only via
  OpenRouter; TTS synthesizes per sentence.
- Latency tuning to plateau: the harness measures send-to-first-audio; the fake-speech
  baseline is median ~1.3s, dominated by the OpenRouter LLM round trip. The real
  STT/TTS pipeline answers end to end (first response ~0.8s); repeated-identical-clip
  measurement is limited because the real STT segments the clip and the agent skips
  replies that overlap its in-flight speech (interruption is disabled by design), so
  the fake-speech harness stays the deterministic tuning tool.

## Implementation log

- 2026-12-27: parity analysis written.
- 2026-12-27: ContextTTS per-utterance delivery instructions (gap 1) landed.
- 2026-12-27: session new/switch/swap control across worker and agent (gap 3) landed.
- 2026-12-27: rolling-window chat context trim under a configurable item bound (gap 4) landed.
- 2026-12-27: on-the-fly voice switching with persistence (gap 5) landed; self-reconfiguration
  runs through the existing omp_task tool, which can edit the agent's own config.
- 2026-12-27: latency_e2e.py harness landed; fake-speech baseline median ~1.3s, p95 ~1.7s.
- 2026-12-27: real STT/TTS pipeline confirmed end to end (first response ~0.8s); harness
  hardened against stale audio and unmeasured iterations.