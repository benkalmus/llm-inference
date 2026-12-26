# FUTURE: OMP `/live` with the local speech stack

Research note, 2026-12-26. Read-only research against OMP v19.8.2 and the local `speech-to-speech` checkout. This is a future direction, not implemented.

## Bottom line

- OMP `/live` custom `live.endpoint` is **not** the standard OpenAI Realtime GA event protocol, despite the docs calling it “OpenAI Realtime WebRTC-compatible.” It uses the Realtime WebRTC call-signaling shape (`POST /v1/realtime/calls`, `Location` call id, sideband `WS /v1/realtime?call_id=<id>`, Opus media, `oai-events` data channel), but the JSON on the sideband is **Codex Frameless Bidi**.
- No published open-source server implements OMP’s full custom-endpoint contract (Realtime-shaped WebRTC signaling + sideband + Frameless Bidi + Thinker/delegation) with local STT/TTS/LLM.
- HF speech-to-speech is closest at the transport layer: it already has `POST /v1/realtime/calls` with `aiortc` optional extra, WebRTC Opus audio, and `oai-events`; it lacks sideband attach by call id, Frameless Bidi mapping, Thinker/delegation semantics, direct `response.speak` TTS, context/state/control ingestion, and `aiortc` is not installed in the current `.venv`.
- Built-in cloud `/live` works today with ChatGPT/Codex (`provider=codex`) or Stencil Cloud (`provider=stencil`). Local reuse of Cohere STT and Qwen3-TTS with OMP `/live` would be a custom HF Python adapter project, not a configuration change.
- Frameless Bidi has richer delegation semantics for long-running coding work: asynchronous `delegation.created`, silent `commentary` progress, spoken final context, `response.speak`, and direct `control.requested` actions (`abort`, `steer`, `follow_up`, `status`) against the same OMP session. Standard Realtime GA tool calls are simpler and more portable but produce more tool-loop/plumbing speech.

## Verified OMP `/live` wire contract (v19.8.2)

Sources: `can1357/oh-my-pi` v19.8.2 `packages/coding-agent/src/live/transport.ts`, `protocol.ts`, `controller.ts`, `public-protocol.ts`, and `crates/voice/src/live.rs`.

### Providers

| Path | Signaling | Sideband/control | Event dialect |
|---|---|---|---|
| `provider=codex` | `POST https://chatgpt.com/backend-api/codex/realtime/calls?intent=quicksilver&architecture=avas`, JSON `{sdp, session}` with Codex Desktop headers | `wss://api.openai.com/v1/live/{rtc_call_id}` | Codex Frameless Bidi |
| `provider=stencil` | Single WS `wss://cloud.stencil.so/v1/live/sessions`; `session.start` carries `{session, transport:{type:"webrtc",sdp}}` | Same socket carries events | Public GPT-Live dialect subset, translated by OMP `PublicLiveAdapter` into Frameless Bidi |
| `live.endpoint` (custom) | `POST {base}/realtime/calls`, `Content-Type: application/sdp`, bare SDP body, optional `Authorization: Bearer <live.apiKey>`, same-origin 307/308 redirects only | `WS {base}/realtime?call_id=<last path segment of Location>`; base path/query preserved, `https→wss` | Raw Frameless Bidi over sideband + WebRTC audio |

The custom endpoint gets no model name. Its first sideband message is `session.update` with `{type:"realtime", instructions, audio?:{output:{voice}}, delegation:{type:"client"}, initial_items?}`. Token usage headers/attestation are not sent to custom endpoints.

### Media and data channel

- OMP creates a WebRTC offer with an Opus audio track (48 kHz, FEC) and a data channel labelled **`oai-events`**.
- After applying the SDP answer, OMP waits for `oai-events` to open, then connects the sideband WebSocket. The server must open/accept that data channel.
- Once the sideband is open, OMP handles only `error` and `session.closed` from the data channel; normal events must arrive on the sideband.
- Audio must travel over WebRTC RTP. `output_audio.delta` is parsed but ignored by the controller.
- OMP host audio enables echo cancellation, noise suppression, and auto gain by default (`live.echoCancellation`, `live.noiseSuppression`, `live.autoGain`), unlike the Open WebUI WebSocket path.

### Client to server (OMP sends over sideband)

| Message | Meaning |
|---|---|
| `session.update` | `{type, session:{type:"realtime", instructions, audio?, delegation:{type:"client"}, initial_items?}}` |
| `delegation.context.append` | `{type, delegation_item_id, channel?:"speakable"|"commentary", content:[{type:"input_text", text}]}`; chunks capped at 500 UTF-8 bytes; omitted channel is speakable, `commentary` is silent progress |
| `session.context.append` | Context outside a delegation, same 500-byte chunking |
| `session.state.update` | Compact replaceable agent state (`agent: running`, pending requests, running tools, recent tools); custom endpoints only |
| `control.result` | Reply to `control.requested`, `{call_id, output}` |
| `response.speak` | `{text, delegation_item_id?}`: direct-to-TTS speech bypassing Thinker regeneration; custom endpoints only, used for final answers ≤600 chars with no code fence |
| `session.close` | Graceful close; OMP waits ~250 ms if no usage was seen, 1 s if usage was seen |

### Server to client (must emit over sideband)

| Event | Meaning |
|---|---|
| `session.started` / `session.updated` | `{session:{id, instructions?}}` |
| `session.usage.updated` / `session.closed` | `{usage:{seconds:int, active_seconds?, paused_seconds?}}` |
| `input_transcript.added` / `output_transcript.added` | `{item:{text}}`; cumulative or delta text is merged |
| `turn.done` | `{turn:{role:"user"|"assistant", transcript}}` |
| `delegation.created` | `{item:{type:"delegation", target:"client", id, content:[{type:"input_text", text}]}}`; non-empty text becomes the coding-agent request |
| `control.requested` | `{call_id, control:{action:"abort", reason?} | {action:"steer", text} | {action:"follow_up", text} | {action:"status"}}` |
| `turn.interrupted` | `{heard_text, full_text?}`: assistant prefix heard before barge-in |
| `error` | Fatal to OMP; do not send nonfatal errors |
| any other type | Logged/ignored; standard OpenAI Realtime GA events are silently ignored |

### Controller semantics

- `delegation.created` sends a request into the normal OMP `AgentSession` with `triggerTurn: true`, keeping the same session, tools, model, and approvals. It attaches up to the newest 12 voice turns / 2000 chars since the previous delegation. Pending delegations queue; new requests while busy join the run.
- While the agent works, tool-use assistant text goes out as `delegation.context.append` with `channel:"commentary"` in 500-byte chunks. Short/no-code final answers use `response.speak`; longer final answers use `delegation.context.append` wrapped in `"Agent Final Message":`.
- Background work updates use `session.context.append` with `"Agent Update":`.
- `control.requested` directly executes `abort` → `session.abort()`, `steer` → `session.steer(text)`, `follow_up` → `session.followUp(text)`, `status` → compact state string; OMP replies `control.result`.
- The bundled live prompt tells the Thinker it and the coding agent are one assistant, with delegation, backchannel, and interruption rules.

### Docs vs implementation

The docs say custom endpoints use “OpenAI Realtime over WebRTC”; only the WebRTC call/signaling URL shape and `oai-events` channel are OpenAI-like. The sideband JSON is Frameless Bidi. A standard Realtime GA server will not produce delegations/transcripts in the form OMP consumes.

## Existing backends and references

No project was found that implements OMP’s complete custom-endpoint contract with local STT/TTS/LLM.

| Project | What it does | Fit |
|---|---|---|
| `malhashemi/opencode-gpt-live` | OMP-equivalent `/live` for OpenCode on ChatGPT subscription; TypeScript server + Rust native audio; mirrors Codex signaling/sideband/context/delegation (MIT, active) | Best reference for client/controller mapping; cloud GPT-Live, not local |
| `kvnloo/z0live` | Broker with GPT-Live WebRTC + Frameless Bidi sideband, delegates to Hermes; detailed behavior A/B (GPL-3.0) | Protocol reference; cloud voice, no local STT/TTS |
| `Synero/hermes-live-voice`, `TheSmokeDev/hermes-talk` | Codex subscription Frameless Bidi clients/brokers; `hermes-talk` also documents a local OpenAI Realtime lane and HF speech-to-speech 1.1.0 testing | Cloud voice; useful mapping code |
| `Cloudgeni-ai/opengeni`, `lidge-jun/opencodex`, `james-6-23/codex2api` | Protocol translation/relay references for Codex realtime/OpenAI bridges; cloud accounts | Reference only |
| `adventists-ai/sophon-realtime` | Local full-duplex voice engine (29B/4B Flash); gateway speaks public GPT-Live at WS `/v1/live/sessions` and OpenAI Realtime at WS `/v1/realtime`; optional OpenAI-compatible delegation backend | Closest local full-duplex engine, but WS-only public GPT-Live/GA dialect, no OMP Frameless Bidi/WebRTC signaling/control events; replaces Cohere/Qwen3-TTS |
| `vishalsingh2972/open-gpt-voice`, `tavallaie/open-gptlive-poc`, `thibautrey/multivibe` | Local GPT-Live-style cascades/POCs with VAD, local ASR/TTS, OpenAI-compatible backend; Multivibe docs describe local WebRTC/sideband attach, public GPT-Live dialect | Closest local cascade architecture; need protocol/transport adaptation to OMP Frameless Bidi |
| `bojieli/OpenRealtime` | Go local/hosted OpenAI Realtime-compatible server over WS/WebRTC with local STT/LLM/TTS | Good Go reference for GA Realtime; no GPT-Live/Frameless Bidi delegation |
| `egotv/open-cascade`, `byte271/Openlive`, `study8677/open-gpt-live` | Local cascades/runtimes with own/LiveKit/Realtime protocols | Not OMP-compatible without new integration |

No published GPT-Live/OMP-specific local Thinker model was found. Sophon is the main open full-duplex family advertising GPT-Live compatibility (public protocol, not OMP Frameless Bidi).

## Adapting Hugging Face speech-to-speech

Local checkout: `/home/benkalmus/repos/speech-to-speech`. Realtime docs: `src/speech_to_speech/api/openai_realtime/README.md`.

### Already present

- `POST /v1/realtime/calls` accepts `application/sdp`, negotiates via `aiortc`, returns 201 with `Location: /v1/realtime/calls/{session_id}` (matches OMP call-id parsing). Returns 501 without `aiortc`; current `.venv` has no `aiortc`.
- WebRTC Opus track: server adds Opus audio track, receives mic track, resamples 48 kHz ↔ 16 kHz, paces output in 20 ms frames; accepts client-created `oai-events` data channel.
- OpenAI Realtime GA subset events, tool calling, VAD/barge-in cancellation, live transcription, TTS streaming, two pipeline slots.
- Go `speech-omp-proxy` is WebSocket-only policy/echo guard; no WebRTC/Opus stack.

### Missing for OMP `/live`

1. **Sideband attach:** `WS /v1/realtime?call_id=<id>` must attach to the existing WebRTC call/pipeline without claiming a second slot (`websocket_router.py` currently ignores `call_id`).
2. **Frameless Bidi codec:** parse/emit `delegation.created`, `turn.done`, `turn.interrupted`, `response.speak`, `delegation.context.append`, `session.context.append`, `session.state.update`, `control.requested/result`, `session.usage.*`, `session.closed`.
3. **Data-channel vs sideband routing:** OMP ignores `oai-events` normal events once sideband is open; audio stays on WebRTC RTP, JSON must be Frameless Bidi on the sideband.
4. **Thinker/delegation semantics:** HF’s LLM currently points at the OMP adapter `:8766`, which would spawn a nested OMP session and speak its answers directly; `/live` needs a Thinker that emits `delegation.created` to the same OMP session or a deterministic delegation stage. Do not point the Thinker at `:8766`.
5. **`session.update` handling:** accept OMP’s Frameless fields (`delegation`, `initial_items`, `audio.output.voice`, instructions); map voice to Qwen3-TTS `aiden`.
6. **Direct speak and context ingestion:** `response.speak` needs a TTS-only WebRTC path; chunked `delegation.context.append` (500-byte chunks, no end marker) must be joined/debounced; commentary is silent progress, speakable/final is spoken; state/control result feed the Thinker.
7. **Transcript/barge-in lifecycle:** emit `input_transcript.added`/`output_transcript.added`, `turn.done`, `turn.interrupted` with heard assistant prefix; avoid fatal `error` for recoverable issues.
8. **Lifecycle/usage:** send `session.started`; handle `session.close` with `session.closed` and integer `usage.seconds`; release the pipeline unit once.

### Recommended architecture

Run a second HF speech-to-speech instance/mode for `/live` (e.g., port 8768), leaving Open WebUI’s instance on 8765 unchanged. Keep it bound to loopback/tailnet; HF has no auth.

```text
omp /live (AgentSession + LiveWebRtcPeer)
  | WebRTC Opus media + oai-events data channel (must open)
  | WS sideband /v1/realtime?call_id=<id> (Frameless Bidi JSON)
  v
HF speech-to-speech instance B
  |-- POST /v1/realtime/calls -> aiortc answer + Location /v1/realtime/calls/{session_id}
  |-- Sideband route: session_id -> existing PipelineUnit; attach FramelessBidiSideband
  |-- Pipeline: VAD -> Cohere STT -> Thinker/delegation -> Qwen3-TTS
  |-- Events: transcripts, turn.done, delegation.created, control.requested, state, usage/closed
  |-- response.speak -> direct TTS over WebRTC; context/control.result -> Thinker/TTS
  v
OMP AgentSession (same session/tools/model) -> commentary/response.speak/context
```

### Staged plan

1. **Stage 1, deterministic Thinker:** final user transcript → `delegation.created` request; fixed short TTS acknowledgment; `response.speak` and final `Agent Final Message` context spoken directly; keyword stop/cancel → `control.requested abort`; commentary/state ignored. Fastest validation of WebRTC and protocol mapping; no extra LLM/VRAM.
2. **Stage 2, local Thinker:** small local LLM/router behind OpenAI-compatible endpoint with `live-instructions.md` prompt and intents `delegate`, `steer`, `follow_up`, `abort`, `status`; answers small talk itself, delegates repo work, injects state/commentary/control results as silent context. Beware llama-swap: loading a Thinker LLM evicts Cohere/Qwen3-TTS (ttl 300); use CPU/tiny router or co-resident policy.
3. **Stage 3, optional:** full-duplex local voice model (e.g., Sophon) replacing the cascade; larger change.

### Work items and risks

- Enable `speech-to-speech[webrtc]`, verify OMP SDP/Opus/`oai-events`/Location interop before building.
- Add call registry + sideband `call_id` attach in `websocket_router.py`; single unit release on sideband/peer close.
- Add `frameless_bidi.py` codec/adapter; map pipeline events and ingest OMP messages.
- Add Thinker/delegation stage, direct `response.speak` TTS path, chunk joining/debouncing, barge-in turn.interrupted, usage/close.
- Risks: `aiortc` ↔ webrtc-rs interop (ICE/Opus/data-channel timing); llama-swap Thinker eviction; 500-byte chunk boundary handling; false/missed delegation with small Thinker; nested OMP session trap; OMP protocol drift across releases (pin tests to v19.8.2; open issues/PRs around custom endpoint edge cases); fatal `error` handling; no auth on HF.
- Rough effort estimate from research: 1–3 focused days for deterministic MVP, 1–2 weeks for robust Thinker, assuming WebRTC interop is clean. Unverified until spike.

## Protocol relationship: why OpenAI and Codex both work with OMP and Open WebUI

There is no single shared realtime standard. There are adapters and different OpenAI APIs:

| System | Transport/protocol | Delegation mechanism | Used by |
|---|---|---|---|
| OpenAI Realtime GA | WS `/v1/realtime` or WebRTC `POST /v1/realtime/calls` + `oai-events`; `session.update`, `conversation.item.*`, `response.create/cancel`, audio/transcript deltas, function calls | Tool/function calling with `function_call_output` | Open WebUI, HF s2s, OpenAI Agents SDK, most “Realtime-compatible” servers |
| OpenAI GPT-Live public API | `/v1/live/sessions` (`session.start`, `session.*` events), WebRTC or WS | Native GPT-Live delegation (`session.delegation.created`, commentary/thinking/instructions) | GPT-Live public models; not OMP custom endpoint directly |
| OpenAI Codex live | `/codex/realtime/calls`, model `gpt-live-1.1-codex`, Frameless Bidi sideband | Native client delegation (`delegation.created`, etc.) | OMP `provider=codex`, Codex Desktop, cloud Frameless Bidi tools |
| Stencil Cloud | Single WS `/v1/live/sessions` | Public GPT-Live subset adapted by OMP `PublicLiveAdapter` to Frameless Bidi | OMP `provider=stencil` |
| OMP custom `live.endpoint` | Realtime-shaped WebRTC signaling + sideband WS; raw Frameless Bidi | Frameless Bidi delegation/control | Custom servers only |
| Open WebUI Realtime bridge | Browser WS → Open WebUI → provider WS; GA subset | `CHAT_TOOL generate_chat_completion` function; Open WebUI runs chat model/tools | Open WebUI voice calls |
| Local HF speech-to-speech | GA subset over WS + optional WebRTC | Function calls passed to LLM stage; no Frameless Bidi | Open WebUI via Go shim |

Open WebUI/HF target OpenAI Realtime GA with tool calls. OMP `/live` targets OpenAI Codex live Frameless Bidi for its default provider and reuses only the WebRTC call-signaling URL shape for custom endpoints; Stencil Cloud adds a public-GPT-Live adapter. A generic GA server like HF will be understood by Open WebUI, but OMP `/live` silently ignores its GA events and needs Frameless Bidi on the sideband.

## Frameless Bidi vs standard Realtime tool calls

- **Frameless Bidi strengths:** native asynchronous delegation, silent commentary, final spoken context, direct `response.speak`, control actions (`abort`/`steer`/`follow_up`/`status`), backend work not canceled by barge-in, less tool-plumbing narration. Better fit for long-running coding-agent work.
- **Caveats:** no generic client function tools on this path (UI/API tools must route through delegations); barge-in stop can be slower; a small Thinker can over/under-delegate; local Thinker can contend with llama-swap speech models.
- **Standard Realtime GA strengths:** portable, documented tool calling; works with Open WebUI/HF/OpenAI today; deterministic client-executed tools. Less natural for long-running agents with progress and steering.

## Recommendation

1. Keep built-in cloud `/live` (ChatGPT/Codex or Stencil Cloud) as the zero-extra-service working option.
2. If local speech-stack reuse is worth custom work, patch the HF Python server (second instance/mode) with sideband attach, Frameless Bidi codec, deterministic delegation first, then a local Thinker. Do not build a separate Go WebRTC proxy unless necessary.
3. Do not expect an existing local OMP-compatible server to appear; Sophon/OpenGPT-Voice/Multivibe are the closest local GPT-Live/Realtime references and would need adaptation or replacement of Cohere/Qwen3-TTS.
4. For day-to-day local voice, continue Open WebUI + Go shim + HF s2s until the `/live` adapter proves stable; it remains simpler and more portable.

## References

- OMP source: `https://github.com/can1357/oh-my-pi/tree/v19.8.2/packages/coding-agent/src/live` (`transport.ts`, `protocol.ts`, `controller.ts`, `public-protocol.ts`)
- OMP docs: `https://github.com/can1357/oh-my-pi/blob/main/site/src/routes/docs/pages/voice.mdx`
- OMP native live peer: `https://github.com/can1357/oh-my-pi/blob/v19.8.2/crates/voice/src/live.rs`
- Local HF realtime docs: `/home/benkalmus/repos/speech-to-speech/src/speech_to_speech/api/openai_realtime/README.md`
- Local service flags: `/home/benkalmus/repos/llm-inference/configs/speech-realtime.service`
- Codex Frameless Bidi source: `https://github.com/openai/codex/blob/main/codex-rs/codex-api/src/endpoint/realtime_websocket/protocol_frameless_bidi.rs`
- OpenAI Realtime WebRTC: `https://developers.openai.com/api/docs/guides/voice-webrtc?api=realtime`
- OpenAI GPT-Live: `https://developers.openai.com/api/docs/guides/live` and `https://developers.openai.com/api/docs/guides/live-delegation`
- Open WebUI Realtime: `https://docs.openwebui.com/features/voice/realtime-voice`
- Candidate projects: `github.com/malhashemi/opencode-gpt-live`, `github.com/kvnloo/z0live`, `github.com/Synero/hermes-live-voice`, `github.com/TheSmokeDev/hermes-talk`, `github.com/adventists-ai/sophon-realtime`, `github.com/bojieli/OpenRealtime`, `github.com/vishalsingh2972/open-gpt-voice`, `github.com/thibautrey/multivibe`
