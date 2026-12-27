# TODO

## Resume voice session across Open WebUI calls
- [ ] Map Open WebUI `chat_id` to a persistent OMP session UUID so stopping and restarting a call resumes the same OMP session and context.
  - Forward `chat_id` from the Open WebUI backend (durable Dockerfile patch with pinned base) to the Go shim, or use the Open WebUI chat snapshot only as fallback identity. Never inject the snapshot JSON as an OMP system prompt.
  - Use OMP `--session-id`/`--resume` or RPC `new_session`/`switch_session` with the UUID; `autoResume` (cwd-latest) is false by default and unsuitable for the shared `~` cwd.
- [ ] Investigated 2026-12-26: the resume mechanism itself works. Worker API probes proved it end to end: same `chat_id` reuses the mapped OMP session UUID, `omp --session-id` reloads the transcript, and memory survives a worker restart (secret-code probe recalled after restart). The bridge maps `X-OpenWebUI-Chat-Id` → room name → agent `chat_id` → worker task `chat_id` without loss.
  - Failure mode: when Open WebUI sends no `X-OpenWebUI-Chat-Id` header, the bridge mints an ephemeral `voice-<random>` room (`bridge.go` `resolveChatID`), so every call gets a fresh OMP session and the agent sees no prior messages. The session map holds exactly one `voice-` entry, which is the user's real call; the UUID entries are e2e probes.
  - Fixed 2026-12-26 in the bridge: `resolveChatID` now derives a stable room from `X-OpenWebUI-User-Id` when present, else from a hash of the static bearer token, so the same Open WebUI config resumes the same OMP session across calls even without the chat-id header. Verified live: two connections with the same token landed in the same room.
  - The header is only sent when the auth frame carries a `chat_id` (`realtime.py` ~L459): temporary chats send `undefined` (`Chat.svelte` `isTemporaryChatId($chatId) ? undefined : ...`), and the running Open WebUI instance may predate the forwarding commits (`04a64ce9c`, `fbe3bebe4`, `eceba89fc`, all 2026-12-26). Check the deployed instance's version and avoid temporary chats for voice calls.
  - Second gap even with a stable chat id: the conversational LLM's own context is per-room, so OMP history is only reachable through the `omp_task` tool. The agent's "no access to the OMP transcript" claim is consistent with either an ephemeral room or the model choosing not to call `omp_task`. Instructions already tell it to call `omp_task` for prior context; consider seeding the room's chat history into the voice session or making the instruction firmer.

## Audio-native and sound understanding (deferred)
- [ ] Deferred: let a model hear tone/background noises via an audio-capable model. HF `--stt none --llm_backend chat-completions` sends completed VAD segments as `input_audio` WAV to an audio-input model, but emits no user transcripts, needs a chat-completions audio model, keeps only the most recent audio turn by default, and is not a drop-in for the transcript-driven shim or text-only OMP adapter. Revisit if audio LLM cost falls; possible shape is STT + audio branch or a `/live`-style voice front-end delegating to OMP.

## Improved STT model benchmark
- [ ] Benchmark alternatives to `cohere-transcribe-2.0` for the HF s2s `--stt openai` path on the user's phone/noisy recordings and technical terms.
  - Current baseline: Cohere Transcribe 2.0 Q4_K active (1.2 GB; Q6_K 1.8 GB retained as fallback), Apache 2.0, strong overall WER and entity match; HF `--enable_live_transcription` re-uploads the growing utterance to `/v1/audio/transcriptions` for partials.
  - Test first: Qwen3-ASR 1.7B Q6_K with a short technical prompt (speech.cpp/Vulkan), Granite Speech 5.0 2B Q8 with keyword biasing, and Whisper `large-v3` / `large-v3-turbo` (large-v3 had 87.31% VoiceCodeBench entity match versus Cohere's 87.8%, while turbo mean WER was 8.75% versus Cohere's 4.97%); Voxtral Mini 4B Realtime only if streaming responsiveness matters more than accuracy. SOV-Transcribe-1 does not fit 24 GB. Keep Cohere as default until benchmark evidence wins.
  - Benchmarks: Open ASR Leaderboard https://huggingface.co/spaces/hf-audio/open_asr_leaderboard; TheWhisper snapshot https://github.com/TheStageAI/TheWhisper/blob/main/benchmark/README.md; VoiceCodeBench https://besimple.ai/leaderboards/voice-code-bench and https://huggingface.co/blog/voice-code-bench.

## Voice realtime progress narration
- [x] Emit reassuring progress speech from the Go OMP adapter while an OMP turn runs.
  - Implemented in `speech-omp-proxy/internal/chatserver/progress.go` and `server.go`: first phrase after 1.5 s, repeat every random 15–22 s, rotating two-sentence phrases, stop before final chunks, skip warmup/compaction/non-streaming.
  - HF holds the last sentence of a stream; progress updates send two sentences so the first flushes immediately and the held second sentence is spoken before the next update or final answer.
  - Tests cover slow progress before final answer, fast streams without progress, non-chat skipping, and interval bounds.
  - Open question: decide whether to strip progress sentences from `response.output_audio_transcript.*` before Open WebUI saves the assistant transcript, or keep them visible.
  - Optional: use OMP RPC `tool_execution_start` events to choose context-aware phrases such as `Let me look that up.`.

## Echo on Firefox Mobile Android
- [ ] Verify Firefox Mobile Android `getUserMedia` `echoCancellation` settings and speaker/microphone routing. The browser runs on an Android phone, not on cachyos; cachyos PipeWire/VBAN routing is unrelated.
- [ ] Keep headphones as the reliable full-duplex option while the shim lexical echo guard is the speaker-mode mitigation.

## Non-speech audio awareness for omp
- [ ] Decide whether omp voice input should carry non-speech sounds. Today omp dictation sends only Cohere Transcribe text to the model, so music, alarms, and background noises never reach it.
  - Approach: run an audio tagging or captioning model on the dictation clip and inject a short text prefix next to the transcript, or route mic audio to an audio-capable model if one joins the stack.
  - Constraints: no extra GPU resident time while speech models are idle; keep it optional per client.

## Voice session control and tool usage
- [x] Add a new-session option, session switching, and tool usage to the voice stack (`speech-omp-proxy` adapter/worker and the `livekit-omp` voice agent).
  - New session: done. `SessionStore.New` mints a UUID and rebinds the chat; worker `POST /v1/sessions/new`; agent tool `omp_new_session`. The next task relaunches OMP on the fresh session.
  - Session switching: done. `SessionStore.Switch` points the chat at another saved session; worker `POST /v1/sessions/switch`; agent tool `omp_switch_session`. `SessionStore.Swap` plus `POST /v1/sessions/swap` and `omp_swap_session` exchange two chats for multitasking.
  - Tool usage: done. Voice turns drive `omp_task` and the read tools; short spoken progress and result summaries are announced without leaking tool output into the transcript.
  - On-the-fly voice switching: done. `omp_set_voice` updates the live TTS voice and persists it to a state file read on startup. Self-reconfiguration runs through `omp_task`.
  - Context bound: done. `trim_chat_ctx` keeps the LLM prompt under a configurable item count; the voice store stays the durable record.

## ChatGPT realtime voice parity gaps
- [ ] STT emotion and paralinguistics. cohere-transcribe-2.0 emits text only, so tone, hesitation, and emphasis in the user's voice are invisible. Needs an audio-capable STT that tags emotion; see "Audio-native and sound understanding" above.
- [ ] True full-duplex speech-to-speech. The cascade (STT → LLM → TTS) approximates turn taking with the overlap router; a native speech-to-speech model would replace the brain but cannot drive OMP tools today. Deferred with the audio-native item.
- [ ] Visual context. ChatGPT voice-with-video sees the camera and screen; the stack has no camera path. Would need a video track and a vision-capable model in the room.
- [ ] Progressive LLM audio streaming. The conversational LLM is text-only via OpenRouter, so TTS synthesizes per sentence rather than streaming audio from the model. A realtime audio LLM endpoint would close this.
- [ ] Latency tuning to plateau. `livekit-omp/scripts/latency_e2e.py` measures send-to-first-audio per iteration. Fake-speech baseline is median ~1.3s, dominated by the OpenRouter LLM round trip; the plateau is that network call. Further reduction needs a faster or local LLM, prompt trimming, or warmer connections.

---

You are in a very good spot hardware-wise—your **RX 7900 XTX (24 GB VRAM, RDNA3 / `gfx1100`)** is actually right in the sweet spot for both **Qwen4-35B-A3B** (including fine-tunes like `Qwen4-35B-A3B-Unbound`) and **Inkling 2 Mini**. The main constraint to manage carefully is your **32 GB DDR4 RAM** (not your VRAM), and the fact that you’re on **AMD RDNA3**, which immediately rules out some NVIDIA-only formats.

Here is the full breakdown of **Basalt / NVFP4**, **why your previous `llama.cpp` + OpenCode setup choked on interrupts**, and a deep comparison of **Strata vs. PolyStrata vs. Unsloth Desktop** for your exact rig.

---

### 1. Why Your Past `llama.cpp` + `llama-swap` + OpenCode Setup Had Caching & Slowdown Issues

It wasn’t just a bad config—what you hit is a well-documented collision between **OpenCode’s client behavior** and **how hybrid/recurrent models work in `llama-server`**:

1. **Interrupting or injecting a message mid-turn breaks prefix matching:**
   When you interrupt a streaming response in OpenCode (or steer it mid-tool-loop), the client historically discards or rewrites the partial assistant turn. However, `llama-server`’s slot still holds those generated tokens in its cache. On the next request, the token prefix no longer matches the tail of the cache.
2. **Hybrid models (Qwen3.5 / 3.6 / Qwen4) cannot simply "rewind" like pure Transformers:**
   In a pure Transformer, KV cache is stored per token, so chopping off the last 500 tokens takes milliseconds. In modern hybrid models like **Qwen4-35B-A3B** (30 Gated DeltaNet recurrent layers + 10 sparse attention layers), history is folded into a single rolling recurrent state. You **cannot** roll that state backward unless the server previously saved a **context checkpoint** at an earlier token position.
   * In `llama-server`, if an interrupt, tool edit, or stripped `<think>` block pushes the common prefix behind the newest checkpoint—or if `--ctx-checkpoints` / `--cache-ram` weren't sized generously enough—`llama-server` gives up (`forcing full prompt re-processing`) and recomputes your entire 50K–100K+ context from token 0.
3. **Hidden prompt mutations & `llama-swap`:**
   OpenCode injects an `<env>` block (working directory / timestamp) near the start of the prompt, and older Qwen templates dropped prior thinking blocks unless `preserve_thinking: true` was enabled. Either one invalidates the entire prefix cache. And if `llama-swap` ever unloaded/swapped the model, the entire in-memory cache vanished.

---

### 2. Hardware Reality Check: RX 7900 XTX (24 GB) + 32 GB DDR4 + 5600X

Yes, you will definitely run quantized builds (full BF16 `Qwen4-35B-A3B` is ~106 GB). There is one **critical Qwen4-specific quirk** to know for a 32 GB RAM PC:

* **Qwen4’s PLE (Per-Layer Embedding / n-gram) table:** Qwen4-35B-A3B has ~35B MoE weights *plus* a **20.5B-parameter n-gram lookup table** stored in shard 2. It’s just a lookup table (not matrix multiplies), so it lives in **system RAM or streams from SSD**, *not* VRAM.
  * The **Q8_0** PLE table is **21.8 GB** — on a 32 GB RAM machine, that will crowd out Windows/Linux + your IDE and cause SSD swap thrashing.
  * The **IQ4_NL / Q4** PLE table is **11.5 GB** — **always pick this one on 32 GB RAM** (or enable direct SSD PLE reads if RAM is tight).
* **Keep 100% of routed experts in your 24 GB VRAM:** Your Ryzen 5 5600X on dual-channel DDR4 has limited memory bandwidth compared to your 7900 XTX (~960 GB/s). For snappy agent loops and huge context, pick a quant whose main shard is **~15–19 GB** so **all routed experts fit in VRAM** while leaving **4–8 GB of VRAM free for KV cache**:
  * **Qwen4-35B-A3B (`Unbound` or Stock):**
    * *GGUF sweet spots:* `ISTA GSQ-RCO IQ3_XXS` (15.5 GB main) or `nokeepai/Qwen4-35B-A3B-Unbound-GGUF` **`IQ4_XS`** (19.3 GiB main + 10.7 GiB PLE) or **`RCO-IQ3_S`** (15.5 GiB main + 10.7 GiB PLE). Avoid `Q4_K_M` (21.6 GiB main) unless using sparse KV offload, or it will squeeze your context budget.
    * *Strata `.strata` sweet spots:* `nokeepai/Qwen4-35B-A3B-Unbound-Strata` **`Balanced`** (22.6 GB, tight for huge context without KV offload) or **`Compact`** (11.5 GB, tons of VRAM headroom) + `PLE-Q4.gguf` (11.5 GB).
  * **Inkling 2 Mini:** 40 of its 48 looped layers are 1,024-token sliding window and only 8 are full-attention, so KV cache grows very slowly (~32 KB/token in FP16, ~16 KB/token in `q8_0`). **`GSQ-RCO IQ3_S` (11.4 GB)**, **`UD-Q4_K_XL` (17.6 GB)**, or Strata's **`SQ-20` (19.4 GB)** fit completely in your 24 GB VRAM with massive context headroom.

---

### 3. Strata vs. PolyStrata vs. Unsloth Desktop

#### First: What is the difference between Strata and PolyStrata?
* **Strata (`Niko1221/Strata`)** is the **upstream official project**. It ships a polished **Desktop App** (Windows / Linux AppImage / macOS), a CLI (`strata launch`), and a signed auto-updating feed. Instead of one generic engine, Strata compiles **dedicated, hyper-optimized engines per model family** (`strata-q4-lite` for Qwen4-35B-A3B, `strata-inkling` for Inkling 2 Mini, `strata-engine` for Qwen3.8-Flash-Next, `strata-hy4`, `strata-ling32`), plus its own custom `.strata` quant packs alongside Unsloth/ISTA GGUFs.
* **PolyStrata (`simplexai-labs/PolyStrata`)** is a **community fork/extension of Strata**. It was created because upstream Strata initially declined to add extra MoE families (GLM, DeepSeek, Gemma 4, LFM2.5, Flint, Tiel Coder, Ornith, etc.). PolyStrata keeps upstream Strata’s Qwen3.8 engine intact and adds a **second unified multi-architecture GGUF engine (`strata-poly`)** that runs 15+ MoE families directly from standard GGUF files—and pioneers features like **BasinKV** sparse KV offloading. It has **no native Desktop chat app** (CLI + browser Monitor dashboard only).

#### Head-to-Head Comparison (For RX 7900 XTX + 32 GB DDR4 + Long-Context Coding)

| Dimension | **Strata (Official)** | **PolyStrata (`strata-poly`)** | **Unsloth Desktop** |
| :--- | :--- | :--- | :--- |
| **Underlying Engine** | Dedicated custom C++/HIP engines (`strata-q4-lite`, `strata-inkling`, etc.) | Strata core + custom `strata-poly` multi-arch GGUF engine | Wraps **`llama.cpp`** (with auto-downloaded ROCm/Vulkan prebuilts) |
| **RX 7900 XTX (`gfx1100`) Maturity** | **Best.** `gfx1100` is maintainer-tested with signed prebuilt HIP packages + bundled `gfx1100` hipBLASLt tuning tables. | **Very fast, but beta/tinkerer-grade on HIP.** Ships prebuilt `hip-rdna3` archives now, though occasional HIP bugs pop up. | **Good & easy.** Official RDNA3 ROCm/Vulkan support; auto-detects GPU. (Watch Windows commit-limit/pagefile sizing on 32 GB RAM.) |
| **Qwen4-35B-A3B & `Unbound` Fine-Tune** | **Native support.** `nokeepai` publishes native `.strata` packs (`Qwen4-35B-A3B-Unbound-Strata`) *and* Strata loads custom GGUFs (`--model-path`). | **Excellent.** Reads `Unbound-GGUF` directly via `--custom-gguf`. Real RX 7900 XTX benchmarks: **144–170 tok/s decode** & **2,050–3,500 tok/s prefill** (+50–67% faster than `llama.cpp`!). | **Day-zero support.** Loads any `Unbound-GGUF` easily, auto-sets context/sampling, runs at standard `llama.cpp` speed (~95–115 tok/s on IQ3_XXS). |
| **Inkling 2 Mini on AMD** | **Best choice.** Dedicated `strata-inkling` with **DFlash2 enabled by default on RDNA3** (~97 tok/s chat / ~82 tok/s agent measured on 7900 XTX). | **Not recommended on AMD yet.** PolyStrata’s own docs mark Inkling 2 Mini on AMD HIP as experimental/not ready (DFlash2/parallel disabled on AMD). | **Works via `llama.cpp`**, though significantly slower than Strata’s dedicated Inkling engine (no custom looped-MoE/DFlash2 optimizations). |
| **Long Context (128K–256K+)** | **Strong.** Elastic KV cache (`--kv int8` / `--kv-grow`), automatic host KV offloading, and disk conversation spill. | **Best for extreme context.** Adds opt-in **BasinKV (`--basinkv`)**, keeping GPU KV flat at ~60–200 MiB even at 256K–500K so experts never get evicted! | **Standard `llama.cpp`.** Auto-sizes context to fit remaining VRAM (`q8_0` / `q4_0` KV), but lacks BasinKV sparse offloading. |
| **OpenCode & Caching UX** | **Purpose-built.** Has `strata connect`, `"env_to_user": true` (specifically for OpenCode!), `"warm_start": true`, geometric checkpoint spread (`--prompt-cache-spread`), and disk sessions. | **Same server features as Strata** (`env_to_user`, `warm_start`, pinned prefix sessions, prompt-cache spread). *Caveat:* a recent HIP bug with Qwen4 required `--conversation-cache-mib 0` (turn checkpoints still work). | **Very simple (`unsloth start opencode`)**, auto-disables cache-busting agent headers, adds tool-call healing. Still relies on `llama-server`’s hybrid checkpointing underneath. |
| **Simplicity / UI** | **High.** Full Desktop App + built-in chat/monitor + CLI. | **Medium.** CLI / `START-HERE.bat` / `./setup.sh` + local web Monitor UI (pair with OpenCode or Linger). | **Highest.** Polished Tauri GUI, Hugging Face browser with `Fits`/`TIGHT`/`OOM` badges, sandboxed code exec, web search, & no-code fine-tuning. |

---

### 4. Verdict & Practical Recommendation for Your Rig

1. **If you want the best balance of speed, polish, and BOTH Inkling 2 Mini + Qwen4-35B-A3B (`Unbound`) on an RX 7900 XTX → Start with Official Strata (`Niko1221/Strata`).**
   * Your 7900 XTX is a first-class tested target there, `strata-inkling` gives you DFlash2 acceleration on AMD, and `nokeepai` publishes first-class `.strata` packs specifically for `Qwen4-35B-A3B-Unbound` (`strata-q4-lite`).
   * Plus, its server already has built-in fixes for OpenCode’s prompt caching quirks (`"env_to_user": true`, `"warm_start": true`, `--prompt-cache-spread`).
2. **If you want maximum Qwen4 speed on standard GGUFs, huge 128K–256K+ contexts via BasinKV, or lots of other MoE models (Tiel Coder, Flint, Gemma 4, etc.) → Use PolyStrata (`simplexai-labs/PolyStrata`).**
   * On an RX 7900 XTX, `strata-poly` with embedded MTP is dramatically faster than `llama.cpp` (~150–170 tok/s decode vs ~95–115 tok/s on `llama.cpp`), and **embedded MTP actually beats DFlash2 on 24 GB RDNA3 cards** because dropping the external 542 MB DFlash2 drafter lets all 100% of routed experts stay resident in VRAM.
   * Just keep two AMD HIP notes in mind: use `--ple-io` / 11.5 GB `IQ4_NL` PLE for your 32 GB RAM, and if you hit an `idx_pool` error on multi-turn Qwen4, pass `--conversation-cache-mib 0` (your prompt checkpoints still stay active).
3. **If you just want a dead-simple "install and forget" app over `llama.cpp` (or want to experiment with dense models / local fine-tuning) → Use Unsloth Desktop.**
   * Unsloth Desktop’s praise is completely earned for **simplicity**: it eliminates `llama.cpp` flag-wrangling and ROCm compilation headaches, and `unsloth start opencode` is effortless.
   * Just go in knowing that **it doesn’t magically make `llama.cpp` faster**—you’re trading away Strata/PolyStrata’s ~1.5×–1.7× MoE speed advantage and BasinKV sparse context in exchange for a cleaner GUI and universal GGUF compatibility.

#### Quick Tips to Keep Your Rig & OpenCode Fast (Whichever You Pick)
* **Linux > Windows for AMD + 32 GB RAM:** All three tools work on Windows, but Linux native ROCm/HIP avoids Windows WDDM VRAM overhead and the Windows GPU commit-charge limit (if you stay on Windows with 32 GB RAM, set a fixed **64 GB pagefile** so ROCm allocations don't hit commit exhaustion).
* **Reserve VRAM if the 7900 XTX drives your monitor:** Leave ~2–3 GB VRAM headroom (`--vram-reserve-mib 2048` or `3072`) so your desktop/browser doesn't force driver spills to system RAM (which tanks decode speed to single digits).
* **Prevent OpenCode cache wipes:**
  * In **Strata / PolyStrata** config (`strata-*.json`), set `"env_to_user": true`, `"preserve_thinking": true`, `"warm_start": true`, and add `"--prompt-cache-spread"` to `args` so interruptions/rewinds only re-read a small tail instead of restarting from token 0.
  * In **Unsloth Desktop / `llama.cpp`**, keep `--parallel 1`, enable `preserve_thinking`, pass `-ot per_layer_token_embd=CPU` for Qwen4’s PLE table, and keep generous `--ctx-checkpoints` (e.g., 32–64) so hybrid DeltaNet layers can roll back cleanly.
