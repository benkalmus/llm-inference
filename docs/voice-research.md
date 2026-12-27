# Real-Time Voice for Coding Agents on a 24 GB RX 7900 XTX

Research report, 2026-12-24. Scope: local STT/TTS on the RX 7900 XTX (`gfx1100`), remote OpenRouter coding agents, omp/opencode phone access, and the current host configuration in [`configs/llama-swap.yml`](../configs/llama-swap.yml).

**Bottom line.** Local STT and TTS on this card are cheap and ready. The weak links are phone audio plumbing, turning code-heavy agent output into listenable speech, and hiding the agent's thinking time. The working shape is a cascade: phone mic -> local STT -> OpenRouter coding agent -> spoken-prose shaper -> local TTS -> phone. Full-duplex speech-to-speech models (PersonaPlex, Moshi, Haru) replace the brain and do not drive a coding agent with tools, so they do not fit this loop.

## What already exists in omp

| Piece | What it does | Use for this project |
| --- | --- | --- |
| [omp voice](https://github.com/can1357/oh-my-pi/blob/main/site/src/routes/docs/pages/voice.mdx) | `stt.enabled` local dictation (Fluid Speech, Parakeet, Nemotron streaming, Whisper); `speech.enabled` reads replies aloud with `speech.mode: yield` and `speech.enhanced` rewriting; `/live` realtime calls | Dictation and narration are local today. `/live` is cloud-backed (ChatGPT) unless `live.endpoint` points at an OpenAI Realtime server |
| [omp TTS tool](https://github.com/can1357/oh-my-pi/blob/main/docs/tools/tts.md) | `omp say`, WAV generation, local Phonon 31M voice, OpenAI-compatible `/audio/speech` transport | The local speech server can replace the 68 MB default voice |
| [omp `/collab`](https://github.com/can1357/oh-my-pi/blob/main/docs/collab.md) | Shares one live session to another omp or a browser web client; full link can prompt and interrupt; AES-256-GCM; `collab.autoStart`, `omp collab list`, `omp collab link` | Persistent phone session without forking |
| [Tern](https://docs.stencil.so/tern/guides/mobile.html) | Third-party terminal with iPhone/iPad/Android apps attached to the same computer sessions; notifications, Live Activity, approvals | Same-session mobile chat with push; early access waitlist |
| [PinkCollab](https://3xian.github.io/PinkCollab/) | Android app plus self-hosted gateway; persistent sessions across omp exits; model/thinking picker; swipe sessions | Android-only, no voice |
| [ompctl](https://ompctl.ai/) | `ompd` daemon, phone app and web console, scoped tokens | Early; no push yet |
| [Sesori](https://sesori.com/blog/oh-my-pi-remote-control/) | Native iOS/Android apps, Bridge over `omp acp`, steer running turns, push, approvals, voice prompts | Separate install and account |
| [opencode-voice](https://bojackduy.github.io/opencode-voice/) | Dictation, conversation mode, code normalization, local whisper.cpp, Piper/Chatterbox, phone mic over SSH | Reference implementation of the conversation loop |
| [SpeakHarness](https://speakharness.com/) | Desktop reader for OMP/Pi/Codex/Claude sessions; strips markdown and code blocks | Model for the spoken-prose shaper |
| [omp-jarvis](https://github.com/tjboudreaux/omp-jarvis) | Realtime voice supervisor over omp, barge-in, progress narration, approval alerts | Design reference; needs OpenAI |
| [omp-voice](https://github.com/Scott-Simmons/omp-voice) | Phone mic over Termux plus SSH reverse tunnel into a resident Whisper worker | Phone plumbing without a public port |

## Target pipeline

```mermaid
flowchart LR
  P[phone: push-to-talk, earbud or car headset] -->|Headscale tailnet HTTPS + WebSocket| B[voice bridge on home box]
  B --> S[STT 0.6B-1.7B + VAD]
  S --> A[omp or OpenCode -> OpenRouter]
  A --> R[spoken-prose shaper: no code, no paths]
  R --> T[TTS Qwen3-TTS or Kokoro, sentence streaming]
  T -->|audio chunks| P
```

Push to talk avoids noisy-car endpointing. Barge-in stops playback and steers the agent. Replies are chunked at sentence ends so audio starts before the turn finishes.

## Latency

| Stage | Realistic | Notes |
| --- | --- | --- |
| End of speech to transcript | 0.1 to 0.6 s | Parakeet 0.6B ~50 to 100 ms on GPU ([speech.cpp](https://github.com/nyosegawa/speech.cpp)); Qwen3-ASR 1.7B ~160 ms on RTX 2080, 0.39 s median on Radeon 890M ([Mira](https://mira-assist.com/en/engineering/qwen3-tts-asr-radeon-igpu-style-tags)); native streaming final ~420 to 560 ms |
| Network phone to home | 30 to 150 ms | Headscale direct path is fast; DERP relay adds 100 to 200 ms. Opus ~24 kbps |
| Agent first token | 0.5 s to minutes | Dominates. Coding turns with tool calls take seconds to minutes |
| TTS first audio | 30 to 120 ms | speech.cpp measures 29 ms (0.6B) and 41 ms (1.7B) on RTX 2080 Vulkan |
| Sentence chunk plus playback buffer | 200 to 500 ms | Start on the first complete sentence |

"Stop talking" to "first spoken word" is roughly 0.7 to 1.5 s for a short reply. Real coding turns must be asynchronous: acknowledge, work, notify or stream a short summary.

## TTS candidates

Scores from the [Krisp open-weight voice tracker](https://voice-ai-newsletter.krisp.ai/p/open-weight-voice-models-tracker) (updated 2026-12-21) and model cards. Audition on your own text before choosing.

| Model | Size | License | Streaming / latency | Notes | AMD 7900 XTX |
| --- | --- | --- | --- | --- | --- |
| **Qwen3-TTS 1.7B / 0.6B** | 0.6B, 1.7B | Apache 2.0 | Vendor 97 ms first packet; speech.cpp 29 to 41 ms | 10 languages, 3-second clone, nine preset voices; 1.7B accepts style instructions | speech.cpp and llama.cpp `llama-tts` Vulkan; [qingming-qwen3-tts](https://github.com/uulong950/qingming-qwen3-tts) reports 2.5 to 3.5x real time on the 7900 XTX with HIP kernels |
| **Kokoro-82M** | 82M | Apache 2.0 | Very fast, CPU-friendly | 54 voices, 8 languages, no cloning; good, not top-tier naturalness | [Kokoro-FastAPI](https://github.com/remsky/Kokoro-FastAPI) ships CPU, ROCm and OpenAI-compatible streaming servers |
| **Phonon 31M** (`gradium/phonon-31m-en`) | 31M named, 41M total | Apache 2.0 | Fast on one CPU core | English, ~55 MB q8 GGUF; omp's default local voice (`local/phonon-31m`) | CPU, leaves GPU free. Not ranked separately in the tracker |
| **Phonon 13.3M** (`gradium/phonon-13.3m-en`) | 13.3M | CC-BY-NC 4.0 | On-device | The tracker row with 1,104 Arena ELO and 0.77% WER. Non-commercial | CPU |
| **ZONOS3-Mini** | 800M MoE (~100M active) | Apache 2.0 | Vendor <150 ms first audio on M3 | Released 2026-11-09; 43 languages, cloning from up to 60 s | GGUF; less proven on ROCm than Qwen3-TTS |
| **VoxCPM2** | 2B | Apache 2.0 | RTF ~0.3 on RTX 4090 | 48 kHz, 30 languages, cloning, voice design, LoRA | ~8 GB VRAM, PyTorch ROCm; slower |
| **Ming 3.0 TTS 0.5B** | 0.5B | MIT | No streaming | Top open-weight Arena score, 1,174 ELO; 44.1 kHz | Pre-generated narration only |
| Higgs TTS 3 4B, Fish Drama 3 | 4.7B, 35B MoE | Non-commercial / revenue cap | Fast on server GPUs | Best cloning metrics | License rules them out for a general tool |

**Pick:** Qwen3-TTS 1.7B for the live voice (style instructions let the agent mark "brisk" or "serious" sections), 0.6B for lower compute, Phonon 31M or Kokoro on CPU when the GPU is busy with a local LLM. Audition ZONOS3-Mini and VoxCPM2 before settling on one voice. Avoid Chatterbox (retired August 2026), XTTS v2 and F5-TTS weights (non-commercial).

Caveats: Qwen3-TTS 0.6B sometimes starts with silence and ignores style instructions; 1.7B can garble mixed-language sentences at default temperature; Vulkan output is non-deterministic across requests on RADV.

## STT candidates

| Model | Size | Streaming | Quality / speed | Fit |
| --- | --- | --- | --- | --- |
| **NVIDIA Parakeet TDT 0.6B v2/v3** | 0.6B | Chunked, ~50 ms | 6.9 to 7.0% WER, RTFx ~6,000 | Best push-to-talk pick; in omp and speech.cpp |
| **Nemotron 3.5 ASR Streaming 0.6B** | 0.6B | Native, 80 ms to 1.12 s chunks | 40 locales; older English model 7.47% WER; AA streaming 5.36% at 418 ms | Best live partials and language coverage; GGUF, NeMo-Speech.cpp, sherpa-onnx, speech.cpp |
| **Qwen3-ASR 1.7B / 0.6B** | 0.6B, 1.7B | Streaming via vLLM re-feeds audio | 6.15% / 7.07% WER; 30 languages plus 22 Chinese dialects (52 incl. dialects) | Best accuracy and vocabulary prompt; 1.7B slower |
| **Voxtral Mini 4B Realtime 2602** | 4B | Native, 671 ms final | 4.48% WER on AA streaming, 13 languages | Best accuracy if ~9 GB is free |
| **Whisper large-v3-turbo** | 0.8B | Rolling windows | 8.75% WER, 99 languages | Baseline; already in omp |

**Pick:** Parakeet TDT 0.6B v3 for push-to-talk finals, Nemotron 3.5 streaming for words as you speak, Qwen3-ASR 1.7B with a project vocabulary prompt for file names and identifiers. Use Silero VAD or FireRedVAD only for hands-free endpointing; volume thresholds fail in road noise. `speech enhance` (RE-USE) cleans noisy car audio.

## Fit on this box

- Vulkan is the proven path on `gfx1100`. [`configs/llama-swap.yml`](../configs/llama-swap.yml) records Vulkan beating HIP on this card, and speech.cpp ships a Linux Vulkan build.
- The local LLM configs pin roughly 20 to 23 GB of 24 GB, plus about 1.5 GB for the desktop. Qwen3-TTS 1.7B plus ASR plus VAD needs a few GB. If a local model is warm, voice must evict it (`llama-swap` `globalTTL: 600`) or run on CPU. With coding on OpenRouter, keep local LLMs unloaded during voice sessions.
- PersonaPlex-7B runs at 2.46x real time on an RX 7900 XTX with custom HIP kernels, but its port is Windows-only and untested on Linux. It is a conversational model, not a coding agent. Skip it.

## Phone and remote UI options

The user has a Headscale server and the phone is a client node, so any listener on the home box is reachable over the tailnet without a vendor relay or public port.

| Option | Same live session | Phone app | Voice / TTS | Self-hosted transport | Notes |
| --- | --- | --- | --- | --- | --- |
| **omp `/collab`** | Yes, exact running session | Browser (add to home screen); `omp join` on another terminal | No TTS; full link can prompt and interrupt | Hosted `my.omp.sh` relay by default. Custom relay URL supported; production relay not distributed. `local-relay.ts` stand-in plus static browser client can run locally with `collab.relayUrl` and `collab.webUrl` | No push notifications; one session per room; view-only or full-control links |
| **Tern mobile** | Yes, same sessions on computer | Native iPhone/iPad (TestFlight) and Android APK | Desktop has mic and `/live`; mobile voice not documented | Own remote service on the computer, UDP 8376 direct or Stencil relay; QR pairing | Early-access waitlist; notifications and Live Activity; approvals on lock screen |
| **PinkCollab** | Persistent sessions across omp exits; starts sessions from phone | Android only | No voice | Self-hosted Gateway; Tailscale Serve/Funnel or own HTTPS proxy | Swipe sessions; model/thinking picker; file upload |
| **ompctl** | `ompd` daemon owns sessions | Native app and web console | No voice documented | Outbound to `hub.ompctl.ai` | Scoped tokens; no push notifications yet; one operator |
| **Sesori** | Steers a running OMP turn | Native iOS and Android plus desktop | Voice prompts; hosted features | Local Bridge over `omp acp`; E2E relay and account | Free app; separate install |
| **Telegram bridges** | Depends on bridge; newer ones have persistent chat-to-session bindings | Telegram | TTS possible through bot if added | Telegram cloud | Older behavior forked a session per message; `/bindings`-style bridges fix that |

## Car, bus, walk

- The home box must stay online for both voice and OpenRouter. A home internet drop kills the loop even when cellular works. On-phone STT/TTS removes that dependency at lower voice quality.
- Browsers need HTTPS for mic access. iOS Safari kills background microphone sessions and routes WebAudio to the ringer channel; playback through an `<audio>` element ignores the mute switch. Android needs a foreground service for screen-off capture.
- Use an earbud or headset mic in the car. Half-duplex (mute mic while TTS plays) avoids self-triggering; headphones make barge-in cleaner.
- Never auto-approve edits or shell commands from a misheard sentence. Keep approvals on-screen or require a spoken confirmation phrase. A read-only review mode is safer while walking.
- Raw diffs and paths are unusable aloud. Ask for plain-sentence summaries (`speech.enhanced` does this) and describe code instead of reading it.

## Cost and security

Local STT and TTS cost electricity. OpenRouter cost does not change per spoken turn; voice tends to produce more, shorter turns. Cloud realtime voice is metered and needs an account.

Bind speech servers to `127.0.0.1`. speech.cpp's server has no authentication. Reach the host only over the tailnet, put auth on any custom bridge, and keep the OpenRouter key on the home box. Treat a full `/collab` link as a password.

## Recommended path

1. Audition locally: enable omp `stt.enabled` and `speech.enabled` with `speech.mode: yield`; run `omp setup speech`; install speech.cpp and compare `qwen3-tts-1.7b`, `qwen3-tts-0.6b`, `parakeet-tdt-0.6b-v3`, `nemotron-3.5-asr-streaming-0.6b`, `qwen3-asr-1.7b` on own recordings.
2. Try `/collab` first: run `omp` in a tmux session on the home box, `/collab`, open the link on the phone, add to home screen. Set `collab.autoStart: control` to host every interactive session. This gives the exact same session with prompt and interrupt.
3. Build a custom bridge only if those two miss the voice controls (repeat, stop, spoken progress). Use omp RPC/ACP or `/collab`, speech.cpp, and a push-to-talk PWA.

## Local speech-to-speech candidates

Research for the deferred full-duplex gap (parity doc gap 2). All run on one GPU;
the target card is the RX 7900 XTX (24 GB, RDNA3). VRAM figures are for the
weights plus a live session, from the model cards and local runs reported below.

| Model | Size | VRAM (live) | Duplex | Notes for this box |
| --- | --- | --- | --- | --- |
| [PersonaPlex-7B](https://huggingface.co/nvidia/personaplex-7b-v1) | 7.2B | ~16.9 GB FP16, ~9.7 GB FP8, ~6.1 GB INT4 | full | Persona control via text prompts and voice conditioning. NVIDIA-tested (A100/H100); a [ROCm port](https://github.com/HrMarcussen/personaplex-rocm) exists for AMD. Fits 24 GB at FP16 with headroom. |
| [Moshi](https://github.com/kyutai-labs/moshi) | 7.2B | same family as PersonaPlex (PersonaPlex is built on it) | full | The base model; Mimi streaming codec. Reference implementation is CUDA-centric; AMD needs the ROCm/Vulkan path. |
| [Haru-4B](https://huggingface.co/higurashi-ai/Haru-4B) | 4B | ~12 GB, real-time on a 16 GB card | full | 133 ms frames, listens and speaks at once, multilingual. A [vllm-omni recipe](https://github.com/vllm-project/vllm-omni/blob/main/recipes/higurashi-ai/Haru-4B-H200.md) exists for WebSocket serving. Lightest full-duplex option; leaves VRAM for the LLM and TTS. |
| [SALMONN-omni](https://proceedings.neurips.cc/paper_files/paper/2025/file/233aee920dab065709145371b5900b8f-Paper-Conference.pdf) | speech LLM | not published for local | full | Standalone speech LLM without codec injection; Mamba streaming encoder. Heavier engineering to serve. |
| [Voxtral](https://mistral.ai/news/voxtral) | 3B / 24B | 3B fits easily | no (understanding only) | Speech understanding, not duplex generation; useful as an STT upgrade, not a brain replacement. |
| [Dialogue-to-Duplex](https://huggingface.co/penguinfish1688/dialogue-to-duplex) | derived | depends on base | full | Turns a pretrained speech model into full-duplex; a path to reuse whatever audio model lands next. |

Fit verdict for the RX 7900 XTX: Haru-4B (~12 GB) is the safest first trial because
it leaves room for the conversational LLM and TTS beside it; PersonaPlex-7B at FP8
(~9.7 GB) or FP16 (~16.9 GB) fits with the ROCm port. The open risk is AMD: every
reference implementation is PyTorch/CUDA, so the first step is proving a frame loop
runs real-time on RDNA3 before wiring it into the room.

### Haru-4B local setup (done)

Haru-4B is downloaded and registered in llama-swap as a managed model, so it loads
and unloads on demand beside the LLM and TTS instead of running as a standalone
service.

- Checkpoint: `/mnt/ct-nvme/s2s-models/Haru-4B` (9.9 GB, `higurashi-ai/Haru-4B`).
- Server code: `~/repos/Haru` (shallow clone); the PyTorch package lives in `Haru/haru/`.
- Virtualenv: `~/repos/Haru/.venv` with `torch 2.9.1+rocm6.3` (ROCm 6.3) and the
  `haru-speech` package installed editable from `Haru/haru/`.
- llama-swap entry `haru-4b` in `configs/llama-swap.yml`: runs
  `haru-server --model /mnt/ct-nvme/s2s-models/Haru-4B --port ${PORT} --warmup-frames 0`,
  proxies to `http://127.0.0.1:${PORT}`, health at `/api/ready`, `unlisted`, global TTL.
  The conversation is the `/api/chat` WebSocket; the demo page is at `/`.
- `configs/llama-swap.service` now passes `-watch-config` so config edits hot-reload
  without a restart.
- Smoke test: requesting the model loads it, `GET /upstream/haru-4b/api/ready` returns
  200 and `/api/config` lists the languages, then `POST /api/models/unload/haru-4b`
  frees the VRAM. It has not been driven through a live conversation yet; that is the
  next step once the GPU is free of the coding model.

## Sources

- [Krisp open-weight voice models tracker](https://voice-ai-newsletter.krisp.ai/p/open-weight-voice-models-tracker)
- [speech.cpp](https://github.com/nyosegawa/speech.cpp)
- [Qwen3-TTS](https://github.com/QwenLM/Qwen3-TTS), [qingming-qwen3-tts](https://github.com/uulong950/qingming-qwen3-tts)
- [Mira: Qwen3-TTS and Qwen3-ASR on Radeon](https://mira-assist.com/en/engineering/qwen3-tts-asr-radeon-igpu-style-tags)
- [Kokoro-FastAPI](https://github.com/remsky/Kokoro-FastAPI)
- [Phonon 31M card](https://huggingface.co/gradium/phonon-31m-en), [Phonon 13.3M card](https://huggingface.co/gradium/phonon-13.3m-en)
- [Nemotron 3.5 ASR Streaming](https://huggingface.co/nvidia/nemotron-3.5-asr-streaming-0.6b), [Voxtral Mini 4B Realtime 2602](https://huggingface.co/mistralai/Voxtral-Mini-4B-Realtime-2602)
- [Local streaming STT guide](https://speechmodelmatch.com/guides/best-local-stt-for-streaming)
- [Best local TTS models, Dec 2026](https://freakyjolly.com/best-local-tts-models/)
- [omp voice docs](https://github.com/can1357/oh-my-pi/blob/main/site/src/routes/docs/pages/voice.mdx), [omp TTS docs](https://github.com/can1357/oh-my-pi/blob/main/docs/tools/tts.md), [omp collab docs](https://github.com/can1357/oh-my-pi/blob/main/docs/collab.md), [omp Tern docs](https://github.com/can1357/oh-my-pi/blob/main/site/src/routes/docs/pages/tern.mdx)
- [Tern mobile](https://docs.stencil.so/tern/guides/mobile.html), [Tern remote](https://docs.stencil.so/tern/guide/remote.html)
- [PinkCollab](https://3xian.github.io/PinkCollab/), [ompctl](https://ompctl.ai/), [Sesori OMP remote control](https://sesori.com/blog/oh-my-pi-remote-control/)
- [Building a voice agent that drives with me](https://amoghshendre.com/blog/building-a-voice-agent-that-drives-with-me)
- [Local_Voice mobile notes](https://github.com/focusai/Local_Voice/blob/main/docs/mobile.md)
- [PersonaPlex ROCm port](https://github.com/HrMarcussen/personaplex-rocm)
