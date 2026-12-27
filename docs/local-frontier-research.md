# Local Frontier-Level Coding on a 24 GB RX 7900 XTX

Research report, 2026-12-21. Scope: this repo (`~/repos/llm-inference`), the omp configuration under `~/repos/omp-config/omp/.omp/**`, and the host hardware.

> Naming update (2026-12-26): the Strata Qwen4 model ID is `qwen4-unbound-strata` (alias `qwen4-35b-a3b-balanced`); the Strata config's `model_name` remains `qwen4-35b-a3b-balanced` for build recognition. References below to `qwen4-unbound-strata` match the current ID.
>
> Stack update (2026-12-26): both `qwen4-unbound-*` entries were updated from Unbound v1.1 to v2.0 and a Strata-only `qwen4-swift-strata` test entry (Swift GSQ-RCO IQ3_S) was added. See [`docs/qwen4-loop-research.md`](qwen4-loop-research.md) and [`docs/RUNNING.md`](RUNNING.md). References to v1.1 below describe the earlier state.

**Bottom line.** On a 24 GB RX 7900 XTX with 32 GB RAM, the best local coding model is **Qwen4-35B-A3B** (already on disk in Unbound v1.1 form). It is genuinely useful and much cheaper than cloud APIs, but it is **not** at frontier level on the hardest agentic coding benchmarks: independent Artificial Analysis runs put it at **21.2% on Terminal-Bench 4.1** and **16.1% on FrontierCode-AA 2.0**, against **59.1–66.2%** and **44.4–48.8%** for current cloud frontier models ([Hearthscale, 2026-12-16](https://hearthscale.com/blog/local-llm-for-coding)). The practical way to get "close to frontier" is a **local-first stack with mechanical-check escalation**: run Qwen4 locally for the bulk of work, gate every result with tests/build/lint, and escalate only the hard tail to a frontier model. The second-best local model, Qwen3.8 27B, is the dense fallback; Inkling 2 Mini / Tess 4.5 are the fast agent/reasoning alternatives.

## Hardware & constraints

All values below were measured on this host during this research unless marked otherwise.

| Item | Measured | Source |
|---|---|---|
| GPU | AMD Radeon RX 7900 XTX, `gfx1100`, 24 GB class | `rocm-smi --showproductname` |
| VRAM total | 25,753,026,560 B (24,560 MiB) | `rocm-smi --showmeminfo vram` |
| VRAM idle | 1,310,195,712 B used (~1.22 GiB) | `rocm-smi --showmeminfo vram` |
| VRAM after loading Qwen4 RCO-IQ3_S at 384K | 25,667,010,560 B used (~99.7%, ~86 MB free) | `rocm-smi` after local chat request |
| CPU / RAM | Ryzen 5 5600X, 6 cores / 12 threads; 31 GiB RAM total (15 GiB available during research), 63 GiB swap | `lscpu`, `free -h` |
| Disk | 222 GB free on `/home`; model files on `/mnt/ct-nvme` | `df -h` |
| Vulkan | RADV NAVI31, Vulkan 1.4.363, 23,310 MiB free at idle | `vulkaninfo --summary`, `llama-bench --list-devices` |
| ROCm/HIP | ROCm device visible, 24,486 MiB free at idle | `llama-bench --list-devices` (HIP build) |
| llama.cpp | commit `e8e6c7af2` (2026-07-22), builds `build-vulkan/` and `build/` (HIP) | `git -C llama.cpp log -1` |
| llama-swap | service active, PID 947, listening on `0.0.0.0:9900`, `/health` = OK | `pgrep -af`, `curl /health` |
| omp | v19.8.2 (`/home/linuxbrew/.linuxbrew/bin/omp`) | `omp --version` |
| Strata | 0.2.29 installed (`~/.local/bin/strata`); `strata doctor`: terminal_cli ok, monitor_tui 8.2.8, profile not selected | `strata --version`, `strata doctor` |
| Other CLIs | `opencode` present; `docker` present; `aider`, `claude`, `codex`, `strata-poly` missing | `command -v` |

Constraints that shape every decision:

- **24 GB VRAM is a hard ceiling.** The current `qwen4-unbound-llamacpp` configuration (RCO-IQ3_S, 384K context, q4 KV, mmproj) left about 86 MB free while loaded. Keep 2–3 GB of headroom for the desktop, or reduce context / use the Strata engine which moves KV out of VRAM. The local [`configs/llama-swap.yml`](configs/llama-swap.yml) header already records this failure mode ("Over ~23 GB total -> KV silently splits to host RAM, PCIe collapse").
- **32 GB system RAM is the binding constraint for Qwen4.** Qwen4-35B-A3B has a ~20B-parameter n-gram/PLE table (about 10.7–11.5 GiB at 4-bit) that runs from host memory/SSD, not VRAM ([quantized.uk, 2026-12-14](https://quantized.uk/cookbook/qwen4-35b-a3b-24gb-guide/)). On a 32 GB machine, the default 8 GiB `STRATA_RESIDENT_HEADROOM_GIB` starved the prompt lend region (111/866 slots); setting it to 4 restored 866/866 and raised 3K prefill from 1,565 to 3,393 tok/s ([Strata 7900 XTX benchmark, 2026-12-06](https://github.com/Niko1221/Strata/blob/main/docs/bench-results/2026-12-06-community-rx-7900-xtx-32gb-ram-qwen4-ud-q4-k-xl/README.md)).
- **AMD RDNA3 prefers Vulkan for llama.cpp here.** The existing config comment records Vulkan winning over HIP on this card: pp8192 +46–89%, tg +13–30%, prefill flat at long context while HIP decays past 2K ([`configs/llama-swap.yml`](configs/llama-swap.yml)). Note the repo [`README.md`](README.md) still describes only the HIP build; the config is the current source of truth.
- **Network exposure and safety.** llama-swap listens on `0.0.0.0:9900` with no API key (observed); restrict it to `127.0.0.1` unless LAN access is intended. The on-disk `Qwen4-35B-A3B-Unbound` weights are uncensored by design and the model card says not to expose them to end users without moderation ([Unbound v1.1 card](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound/blob/v1.1/README.md)). Use a version-controlled workspace and approval gates.

On-disk models (`/mnt/ct-nvme/llm-models`, observed):

| Model | File(s) | Size |
|---|---|---|
| Qwen4-35B-A3B-Unbound RCO-IQ3_S | main shard + PLE-Q4 + mmproj | 16.61 GB + 11.52 GB + 0.90 GB |
| Inkling 2 Mini UD-Q4_K_M | weights + dspark + mmproj | 16.61 GB + 0.40 GB + 0.64 GB |
| Tess-4.5-26B-A3B IQ4_XS | weights + mmproj | 15.73 GB + 0.35 GB |
| Ornith-1.0-35B Q4_K_M | single file | 21.39 GB |
| Strata packs | Inkling 2 Mini SQ-20, Qwen4 Unbound packs | under `/mnt/ct-nvme/llm-models/strata` |

## Model options & quants

Scores below mix independent and vendor-reported numbers; each row names the source. Remember that vendor harnesses differ, so compare within a table, not across tables.

| Model | Size / fit on 24 GB | Coding evidence | Speed evidence | Source |
|---|---|---|---|---|
| **Qwen4-35B-A3B** (stock; current local primary) | 35B total / 3B active MoE + ~20B n-gram table. `UD-IQ4_XS`: 20.5 GB weights; text-only estimate 20.7 GB @4K, 21.4 GB @32K, 22.3 GB @64K. `Q4_K_M`: 22.3/23.0/23.9 GB, tight to unusable with desktop + long context. 3-bit (RCO-IQ3_S / IQ3_XXS) ~15.5 GB + PLE on host. | Independent AA: Terminal-Bench 4.1 **21.2%**, FrontierCode-AA 2.0 **16.1%**, Intelligence Index v5.0.2 **24.7** (highest of the local models in the table). Vendor chart: DeepSWE v1.1 **61.8**, Terminal-Bench 4.1 **21.2**, NL2Repo **51.7**. | Strata on 7900 XTX (Windows, 32 GB RAM, UD-Q4_K_XL tuned): **116.3/112.2 tok/s** decode @3K/61K, prefill **3,393/3,766 tok/s**. PolyStrata on 7900 XTX (CachyOS, IQ3_XXS 64K): **170.3/160.6 tok/s** decode, **3,337/3,087 tok/s** prefill vs llama.cpp **113.3/96.1** and **2,882/2,502**. Our local llama.cpp RCO-IQ3_S smoke: **48.6 tok/s** decode (16 tokens, cold load 34.3 s). | [Hearthscale](https://hearthscale.com/blog/local-llm-for-coding), [Atomic Agent](https://atomicagent.io/blog/best-local-llm-for-coding/), [quantized.uk](https://quantized.uk/cookbook/qwen4-35b-a3b-24gb-guide/), [Strata bench](https://github.com/Niko1221/Strata/blob/main/docs/bench-results/2026-12-06-community-rx-7900-xtx-32gb-ram-qwen4-ud-q4-k-xl/README.md), [PolyStrata bench](https://github.com/simplexai-labs/PolyStrata/blob/main/docs/bench-results/2026-12-07-community-rx-7900-xtx-qwen4-35b-a3b-ista-iq3-xxs/README.md) |
| **Qwen4-35B-A3B-Unbound v1.1** (local) | Same architecture, Apache-2.0; BF16 card claims GPQA Diamond **84.34%**, HumanEval-164 **96.34%**, BFCL-100 **93.0%**, SWE-bench Verified **86.4%** (v1.0, 100-task seed=0 sample, 184 runs), DeepSWE-mini **98.3%** micro F2P. | `RCO-IQ3_S` uses per-tensor RCO + bartowski 633-entry imatrix, not GSQ. | Already on disk; used by current llama-swap and Strata configs. | [Unbound v1.1 card](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound/blob/v1.1/README.md), [Unbound GGUF](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound-GGUF) |
| **Qwen3.8-27B** (dense fallback) | 27B dense, 256K context, Apache-2.0. `Q4_K_M` ~17 GB (17.5–17.9 GB cited), fits 24 GB with ~64K context. | SWE-bench Pro **61.7**, Terminal-Bench 2.1 **73.0**, LiveCodeBench v6 **90.3** (Qwen card); SWE-bench Verified **77.8%**, DeepSWE v1.1 **42.2**, TB2.1 **73.0** (Thinking Machines table); AA Terminal-Bench 4.1 **5.6%**, FrontierCode **14.9%**. `Q4_K_M` matched BF16 on TB2.1/GPQA/IFBench; 2-bit small drop, 1-bit collapses. | ~50 tok/s estimated on RTX 4090; **31–34 tok/s** measured on RTX 3090. | [Atomic Agent](https://atomicagent.io/blog/best-local-llm-for-coding/), [Hearthscale](https://hearthscale.com/blog/local-llm-for-coding), [Quesma](https://quesma.com/blog/qwen38-27b-quantizations-benchmarked/), [llmrun](https://llmrun.dev/learn/best-local-llms-2026-12), [Unsloth](https://unsloth.ai/docs/models/qwen3.8) |
| **Inkling 2 Mini** (local) | 26.4B total / 3.4B active looped MoE, 1M context, Apache-2.0. `Q4_K_M` ~16.6–17.4 GB. | SWE-bench Verified **79.2%** vs Qwen3.8 77.8; DeepSWE v1.1 **48.2** vs 42.2; SWE-bench Pro v2 Hard **77.9** vs 73.8; TB2.1 **71.6** vs 73.0. AA Terminal-Bench 4.1 **5.6%**, FrontierCode **15.1%**. llmrun's overall 24 GB pick (Score 121.1 vs 120.0) but coding pick stays Qwen3.8. | Estimated 167 tok/s on RTX 4090 vs 50 for Qwen3.8; community reports 51–101 on RTX 3090. Local Tess 4.5 26B-A3B is an Inkling 2 Mini coding SFT (`IQ4_XS` 15.73 GB). | [Atomic Agent](https://atomicagent.io/blog/best-local-llm-for-coding/), [Hearthscale](https://hearthscale.com/blog/local-llm-for-coding), [llmrun](https://llmrun.dev/learn/best-local-llms-2026-12), [Tess 4.5 card](https://huggingface.co/Xylolabs/Tess-4.5-26B-A3B-GGUF) |
| **Nanbeige4.3-33B / Ling-3.2-air** (next tier) | 33B dense; Q4_K_M 20.8 GB + 7.4 GB 8-bit KV at 65K → needs >32 GB total. Ling-3.2-air 124B/5.5B active, ~80 GB at Q4 → not 24 GB. | AA Terminal-Bench 4.1 **29.3%** / **27.3%**, FrontierCode **10.7%** / **8.1%**; above Qwen4's 21.2% on TB4.1. | — | [Hearthscale](https://hearthscale.com/blog/local-llm-for-coding) |
| **GLM-5.3-Flash** (cloud/model-server class) | 320B total / 18B active; FP4 local checkpoint ~166 GiB VRAM → not a 24 GB model. | — | — | [NVIDIA FP4-Local card](https://huggingface.co/nvidia/GLM-5.3-Flash-FP4-Local), [Z.ai](https://z.ai/blog/glm-5.3-flash) |
| **Cloud reference** | Not local. | Fable 5.2 TB4.1 **61.6%**, FrontierCode **48.8%**; GPT-6.3 Astra **66.2% / 48.4%**; Gemini 4 Neon **65.2% / 44.4%**; Opus 5.5 **59.1% / 46.9%**. | — | [Hearthscale](https://hearthscale.com/blog/local-llm-for-coding) |

Quantization rules that matter:

- **4-bit is safe for dense models.** Qwen3.8 27B `Q4_K_M` matched BF16 on Terminal-Bench 2.1, GPQA Diamond and IFBench; 2-bit dropped slightly, 1-bit was around random chance ([Quesma](https://quesma.com/blog/qwen38-27b-quantizations-benchmarked/)).
- **For Qwen4, which layers are quantized matters more than average size.** A uniform 4-bit build had 8.5× higher error than one protecting attention/recurrent/router/shared/output layers; quantizing activations to 4-bit increased error by 37%; 8-bit KV added virtually zero error; `UD-Q4_K_M` is the sweet spot when all experts fit, `UD-Q3_K_XL` on 12–16 GB ([JetBrains Junie local](https://blog.jetbrains.com/junie/2026/12/qwen4-35b-junie-local/)).
- **On 24 GB + 32 GB RAM, keep Qwen4's PLE table host-side.** Use a 3-bit main shard plus the Q4 PLE (~11.5 GB) with mmap/lazy mode or Strata's direct SSD streaming; do not use the 21.8 GB Q8 PLE table ([quantized.uk](https://quantized.uk/cookbook/qwen4-35b-a3b-24gb-guide/), [JetBrains](https://blog.jetbrains.com/junie/2026/12/qwen4-35b-junie-local/)).
- **Vendor vs independent gap.** Qwen's own chart puts Qwen4-35B-A3B at DeepSWE v1.1 61.8 and TB4.1 21.2, while Artificial Analysis runs show TB4.1 21.2 and FrontierCode 16.1 ([Atomic Agent](https://atomicagent.io/blog/best-local-llm-for-coding/), [Hearthscale](https://hearthscale.com/blog/local-llm-for-coding)). Read `TB4.1` and `FrontierCode` as the independent indication of hard-task capability; the gap to cloud (59–66% / 44–49%) is real.
- **Benchmark caveats.** SWE-bench Verified was retired by OpenAI over design and contamination issues, and an audit estimated ~30% of SWE-bench Pro tasks are broken ([OpenAI](https://openai.com/index/separating-signal-from-noise-coding-evaluations/), [OpenAI](https://openai.com/index/why-we-no-longer-evaluate-swe-bench-verified/)). A natural experiment found that a 10.8-point SWE-bench Pro gain did not measurably change developers' PR merge rate ([arXiv:2611.23216](https://arxiv.org/html/2611.23216)). Use benchmarks to order models, not to predict your own work.

## Harness & framework options

**What already exists and was verified:**

- **omp 19.8.2** is the main harness. `~/repos/omp-config/omp/.omp/agent/models.yml` defines a `llama-cpp` provider at `http://cachyos:9900/v1` with six local IDs: `qwen4-unbound-llamacpp`, `qwen4-unbound-strata`, `inkling2mini-llamacpp`, `inkling2mini-strata`, `tess-4.5-llamacpp`, `tess-4.5-strata` (contexts 393,216 / 204,800 / 262,144; thinking effort levels; zero cost). `config.yml` defines local presets (`local-qwen4-strata`, `local-qwen4`, `local-inkling2mini-strata`, `local-tess-strata`) and an agent set (`critic-structure`, `critic-behavior`, `critic-style`, `subtractor`) used by the author-critic loop. Default `modelPreset` is `deepseek` (cloud RouterHub), so local operation needs `--preset local-qwen4-strata` or a config change later.
- **omp smoke test passed locally:** `omp --preset local-qwen4-strata --no-session -p --no-tools --thinking low "Reply with exactly: OK"` printed `OK`, exit 0, 54.7 s (including model load/switch). `cachyos` resolves to `127.0.1.1`; `http://cachyos:9900/v1/models` answered.
- **llama-swap + llama.cpp:** existing `configs/llama-swap.yml` already encodes the important settings: Vulkan server for `qwen4-unbound-llamacpp`, `/mnt/ct-nvme/llm-builds` master builds for Qwen4/Inkling/Tess, `--jinja`, `--reasoning-preserve`, `--ctx-checkpoints 32`, `--cache-ram`, q4 KV, MTP (`--spec-type draft-mtp --spec-draft-n-max 2`) and DSpark/Draft-MTP spec for Inkling/Tess. The four 384K entries are already wired for omp.
- **Strata 0.2.29** is installed. The official 0.2.34 release (2026-12-18) removes `strata-q4-lite` and runs Qwen4-35B-A3B on the main `strata` engine on every AMD card, restores Loop (2 steps) on AMD, and reports RX 7900 XT writing gains of +17% / +21% / +26% / +29% (start / 1K / 4K / 16K); it also notes that several concurrent requests are slower than old q4-lite on RX 7900 XT (total ×0.54–0.70) ([Strata 0.2.34](https://www.stratat.com/en/releases/v0.2.34)). Existing config already calls `--engine strata` for the `qwen4-unbound-strata` / `tess-4.5-strata` / `inkling2mini-strata` entries.
- **Strata in-repo tooling:** `strata bench` (`run`, `report`, `compare`), `strata tune` (`plan`, `run`, `apply`, `rollback`, `auto` — "quick: about 20 minutes"), `strata timeskip` (`run`, `status`, `apply`), and `strata presets` are exposed by the installed CLI. This is a built-in self-tuning and retained-evidence loop; it complements omp's critic loop. `strata doctor` reported `PROFILE_NOT_SELECTED` until a saved run profile is chosen.

**Alternatives worth considering later (not installed / not validated on AMD here):**

- **PolyStrata** (not installed; `strata-poly` is missing). Community fork with a HIP backend; on the same 7900 XTX it measured ~47% faster decode at 4K and ~66% faster at 32K than llama.cpp on Qwen4 `IQ3_XXS` at 64K context, at the same peak VRAM. Caveats: it keeps the mapped 21.76 GB PLE table resident (~35 GiB RSS) and Qwen4 on HIP needs `--conversation-cache-mib 0` until the `idx_pool` bug is fixed ([PolyStrata bench](https://github.com/simplexai-labs/PolyStrata/blob/main/docs/bench-results/2026-12-07-community-rx-7900-xtx-qwen4-35b-a3b-ista-iq3-xxs/README.md), [PolyStrata repo](https://github.com/simplexai-labs/PolyStrata), [AMD_HIP.md](https://github.com/simplexai-labs/PolyStrata/blob/main/docs/AMD_HIP.md)).
- **opencode** is installed and already part of the user's workflow; it speaks the same OpenAI-compatible endpoint. It works with llama-swap, but the current encoder config in this repo is tuned for omp (presets, agent roles, critic loop).
- **Hearthscale** (free local server with Claude Code/Codex/OpenCode integration) and **Atomic Agent** (free open-source agent with local presets and approval gates) are turnkey alternatives ([Hearthscale](https://hearthscale.com/blog/local-llm-for-coding), [Atomic Agent](https://atomicagent.io/blog/best-local-llm-for-coding/)).
- **JetBrains Junie Local** (preview) shows the strongest current Qwen4 local results: 57/100 on a private coding benchmark (tie with full server FP8 vLLM) and 66/88 on TB2.1 in its own local setup, but currently targets NVIDIA GPUs and macOS; AMD tuning is listed as future work ([JetBrains](https://blog.jetbrains.com/junie/2026/12/qwen4-35b-junie-local/)). Its engine optimizations are partially upstreamed into Strata.

**Benchmark/eval harnesses (for future reproduction):**

- `llama-bench` in `llama.cpp/build-vulkan/bin` for single-GGUF throughput (`-p`, `-n`, `-ngl`, `-fa`, `-ctk`, `-ctv`, json output; verified help flags). Note: this Qwen4 build needs `--ple` / `-ot` / speculative flags that `llama-bench` help does not expose, so measure Qwen4 through the server or Strata instead.
- `strata bench run --profile <saved-profile>` (standard-v1 protocol) or `--url <server-root> --suite serving-smoke --out <dir> --json` for serving suites (verified help).
- `omp -p --preset <preset>` for agentic tasks; external anchors: Terminal-Bench 4.1 (Docker is present at `/usr/bin/docker`; see [tbench.ai](https://www.tbench.ai/)), SWE-bench/mini-SWE-agent ([mini-swe-agent](https://github.com/SWE-agent/mini-swe-agent), [swebench.com](https://www.swebench.com/)), Aider polyglot ([leaderboard](https://aider.chat/docs/leaderboards/); `aider` is not installed).

## Recommended stack

A realistic "near-frontier at home" setup is **local-first + mechanical escalation**, not a claim that local keeps pace with frontier on every task.

1. **Primary model: Qwen4-35B-A3B-Unbound v1.1**, already on disk, for daily coding, edits, tests and tool loops. Its independent scores are the best among the 24 GB class (TB4.1 21.2%, FrontierCode 16.1%) and it beats Qwen3.8 27B and Inkling 2 Mini on the newest AA hard-coding suites ([Hearthscale](https://hearthscale.com/blog/local-llm-for-coding)).
2. **Two engines, two jobs:**
   - **Daily / long context: Strata `qwen4-unbound-strata`** (`local-qwen4-strata` preset). On 32 GB RAM set `STRATA_RESIDENT_HEADROOM_GIB=4` and `--vram-reserve-mib 512`; the 7900 XTX community benchmark showed 3K prefill rising 2.2× and 61K prefill 1.15× with those settings ([Strata bench](https://github.com/Niko1221/Strata/blob/main/docs/bench-results/2026-12-06-community-rx-7900-xtx-32gb-ram-qwen4-ud-q4-k-xl/README.md)). Strata 0.2.34 gives another +17–29% decode on RX 7900 XT; update when convenient as a separate approved change ([release](https://www.stratat.com/en/releases/v0.2.34)). Note installed version is 0.2.29.
   - **Fallback / isolated API: llama-swap `qwen4-unbound-llamacpp`** (llama.cpp Vulkan). Reduce its context from 384K to ~90K–128K unless you need the full window, because the 384K load consumed 99.7% of VRAM in this test; or use the Strata entry for long context. Keep the host-side PLE (`-ot per_layer_token_embd=CPU`, mmap/lazy) with Q4 PLE.
   - **Quant:** keep `RCO-IQ3_S` + PLE-Q4 for 24 GB with long context. `UD-IQ4_XS` (~20.5 GB weights) fits only at short context (~21.4 GB at 32K before KV; [quantized.uk](https://quantized.uk/cookbook/qwen4-35b-a3b-24gb-guide/)).
3. **Secondary models:** keep **Inkling 2 Mini / Tess 4.5** (already on disk) for fast agent turns and reasoning/review; add **Qwen3.8-27B Q4_K_M** (~17 GB; [Quesma](https://quesma.com/blog/qwen38-27b-quantizations-benchmarked/)) only after a download is approved — it was the coding pick in llmrun's 24 GB ranking and the dense fallback for simpler, well-scoped code ([llmrun](https://llmrun.dev/learn/best-local-llms-2026-12)). Ornith-1.0 is on disk but has no measured independent coding evidence here; treat as untested.
4. **Harness: omp with the author-critic loop.** Use `--preset local-qwen4-strata` (or switch `modelPreset` in `~/repos/omp-config/omp/.omp/agent/config.yml` from `deepseek` to `local-qwen4-strata` in a future config commit). Keep `critic-structure` / `subtractor` / `critic-behavior` and tests as the falsifier. omp's role presets, LSP, ast-grep, checkpoints and goal mode are already configured locally, and the local preset smoke test works.
5. **Escalation policy.** Run local first; run the task's tests/build/lint; escalate only on a mechanical failure to a frontier model through the existing `routerhub` provider. Track escalation rate per task class. This uses the benchmark reality honestly: local passes the bulk of routine work at zero marginal cost, while the hard tail gets frontier quality. The natural experiment supports this shape: benchmark gains showed up mainly in hard tasks developers rarely hand off ([arXiv:2611.23216](https://arxiv.org/html/2611.23216)); the JetBrains task-flow study showed real sessions are mostly planning/explaining/reviewing, not one-shot coding ([JetBrains Research](https://blog.jetbrains.com/research/2026/10/user-task-flow-paper/)).
6. **Next hardware step.** If a 32 GB+ card or second GPU appears, `Nanbeige4.3-33B` scores 29.3% on TB4.1 vs 21.2% for Qwen4, and Qwen4 `UD-Q4_K_M` fits fully in VRAM (the JetBrains sweet spot for 24–32 GB+ cards) ([Hearthscale](https://hearthscale.com/blog/local-llm-for-coding), [JetBrains](https://blog.jetbrains.com/junie/2026/12/qwen4-35b-junie-local/)). No current 24 GB configuration reaches cloud frontier levels on TB4.1/FrontierCode.
7. **Operational fixes to make later (outside this report's write boundary):** bind llama-swap to `127.0.0.1` unless LAN is needed; switch the default omp preset to a local one for offline work; keep model files version-pinned and checksummed; keep the uncensored model away from untrusted inputs.

## Evidence & sources

**Local evidence (this run, 2026-12-21):**

- `rocm-smi --showproductname --showmeminfo vram`: RX 7900 XTX `gfx1100`; 25,753,026,560 B VRAM; after Qwen4 load, 25,667,010,560 B used.
- `vulkaninfo --summary` and `llama-bench --list-devices`: Vulkan 1.4.363 / RADV NAVI31; Vulkan0 24,560 MiB, 23,310 MiB free; ROCm0 24,486 MiB free.
- `free -h`, `nproc`, `lscpu`, `df -h`: 31 GiB RAM (15 GiB available), 12 CPU threads (Ryzen 5 5600X), 222 GB free on `/home`.
- `git -C llama.cpp log -1`: `e8e6c7af2 2026-07-22`.
- `pgrep -af llama`: llama-swap PID 947, `-config .../configs/llama-swap.yml -listen 0.0.0.0:9900`; `systemctl --user` shows `llama-swap.service` active; `/health` OK.
- Model/config files: [`configs/llama-swap.yml`](configs/llama-swap.yml), [`docs/RUNNING.md`](docs/RUNNING.md), `~/repos/omp-config/omp/.omp/agent/models.yml`, `~/repos/omp-config/omp/.omp/agent/config.yml`, `~/repos/omp-config/omp/.omp/agent/agents/*.md`.
- Local chat smoke (llama-swap → `qwen4-unbound-llamacpp`): HTTP 200, 34.334 s total, prompt 32 tokens at 19.05 tok/s (cold, 1,679.993 ms), 16 completion tokens at 48.57 tok/s (308.841 ms), MTP draft 10/10 accepted.
- Local omp smoke: `omp --preset local-qwen4-strata --no-session -p --no-tools --thinking low "Reply with exactly: OK"` → `OK`, exit 0, 54.72 s; `cachyos` resolves to `127.0.1.1`.
- `omp --help` (v19.8.2): confirms `--preset`, `--goal`, `--print`, `--thinking`, `--tools`, `--no-tools`, etc.
- `strata --version` = 0.2.29; `strata doctor` = terminal_cli ok, monitor_tui 8.2.8, profile not selected; `strata bench/tune/timeskip --help` syntax verified.

**External model and benchmark claims:**

- Local-model comparison and independent Artificial Analysis scores: [Hearthscale, "Best local coding LLM for Claude Code and OpenCode, by VRAM"](https://hearthscale.com/blog/local-llm-for-coding) (updated 2026-12-16).
- Qwen4-35B-A3B stock card: [Qwen/Qwen4-35B-A3B](https://huggingface.co/Qwen/Qwen4-35B-A3B); Unbound v1.1: [nokeepai/Qwen4-35B-A3B-Unbound](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound/blob/v1.1/README.md); GGUF: [nokeepai/Qwen4-35B-A3B-Unbound-GGUF](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound-GGUF); Strata pack: [nokeepai/Qwen4-35B-A3B-Unbound-Strata](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound-Strata).
- Qwen4 24 GB fitting and quant estimates: [quantized.uk](https://quantized.uk/cookbook/qwen4-35b-a3b-24gb-guide/) (2026-12-14/15); Unsloth guide: [unsloth.ai/docs/models/qwen4](https://unsloth.ai/docs/models/qwen4).
- Qwen4 benchmark matrix across engines/GPUs: [lifeidle/qwen4-35b-a3b-benchmarks](https://github.com/lifeidle/qwen4-35b-a3b-benchmarks) (114 runs).
- Qwen3.8 27B: [Unsloth guide](https://unsloth.ai/docs/models/qwen3.8), [quesma quantization benchmark](https://quesma.com/blog/qwen38-27b-quantizations-benchmarked/), [Xylolabs GGUF](https://huggingface.co/Xylolabs/Qwen3.8-27B-GGUF), [Qwen model card](https://huggingface.co/Qwen/Qwen3.8-27B).
- Inkling 2 Mini and Tess 4.5: [Thinking Machines card](https://thinkingmachines.ai/model-card/inkling-2-mini/), [Atomic Agent guide](https://atomicagent.io/blog/best-local-llm-for-coding/), [llmrun December 2026](https://llmrun.dev/learn/best-local-llms-2026-12), [Tess 4.5 GGUF](https://huggingface.co/Xylolabs/Tess-4.5-26B-A3B-GGUF).
- Local model ranking/benchmarks: [Atomic Agent](https://atomicagent.io/blog/best-local-llm-for-coding/), [llmrun](https://llmrun.dev/learn/best-local-llms-2026-12), [LLMBenchmark open-weight coding](https://llmbenchmark.ai/best/open-weight-coding) (blended coding index; used only as a secondary pointer).
- Strata release and benchmarks: [Strata 0.2.34](https://www.stratat.com/en/releases/v0.2.34), [Strata 7900 XTX 32 GB RAM benchmark](https://github.com/Niko1221/Strata/blob/main/docs/bench-results/2026-12-06-community-rx-7900-xtx-32gb-ram-qwen4-ud-q4-k-xl/README.md), [Strata repo](https://github.com/Niko1221/Strata).
- PolyStrata: [repo](https://github.com/simplexai-labs/PolyStrata), [7900 XTX benchmark](https://github.com/simplexai-labs/PolyStrata/blob/main/docs/bench-results/2026-12-07-community-rx-7900-xtx-qwen4-35b-a3b-ista-iq3-xxs/README.md), [AMD HIP guide](https://github.com/simplexai-labs/PolyStrata/blob/main/docs/AMD_HIP.md).
- JetBrains Qwen4 local benchmark and quantization study: [JetBrains Junie blog](https://blog.jetbrains.com/junie/2026/12/qwen4-35b-junie-local/) (2026-12).
- GLM-5.3-Flash size: [NVIDIA FP4 local card](https://huggingface.co/nvidia/GLM-5.3-Flash-FP4-Local), [Z.ai announcement](https://z.ai/blog/glm-5.3-flash).
- Benchmark validity: [OpenAI, "Separating signal from noise in coding evaluations"](https://openai.com/index/separating-signal-from-noise-coding-evaluations/) (2026-07-08), [OpenAI, SWE-bench Verified](https://openai.com/index/why-we-no-longer-evaluate-swe-bench-verified/), [Hua, "Higher-Scoring Coding Models Did Not Get More Work Done"](https://arxiv.org/html/2611.23216) (2026-11-17), [JetBrains Research task-flow paper](https://blog.jetbrains.com/research/2026/10/user-task-flow-paper/) (2026-10).
- Benchmark harnesses: [Terminal-Bench 4.1](https://www.tbench.ai/), [SWE-bench](https://www.swebench.com/), [mini-SWE-agent](https://github.com/SWE-agent/mini-swe-agent), [Aider polyglot](https://aider.chat/docs/leaderboards/).

## Reproduction & benchmarking

This is the operational core: how to rerun the stack, score it, and iterate on it later without redoing the research.

### 1. Probe the host and installed stack

```bash
rocm-smi --showproductname --showmeminfo vram
vulkaninfo --summary | head -40
/home/benkalmus/repos/llm-inference/llama.cpp/build-vulkan/bin/llama-bench --list-devices
/home/benkalmus/repos/llm-inference/llama.cpp/build/bin/llama-bench --list-devices
free -h; nproc; lscpu | grep -E 'Model name|CPU\(s\)'
df -h /home /mnt/ct-nvme
omp --version
/home/benkalmus/.local/bin/strata --version
/home/benkalmus/.local/bin/strata doctor
systemctl --user status llama-swap.service
curl -s http://127.0.0.1:9900/health
curl -s http://127.0.0.1:9900/v1/models | jq -r '.data[].id'
```

Expected results recorded in this run: GPU `gfx1100`, 24,560 MiB VRAM; Vulkan0 and ROCm0 visible; `omp` 19.8.2; Strata 0.2.29; `llama-swap` active on `:9900` with `/health` = OK; model IDs include `qwen4-unbound-llamacpp`, `qwen4-unbound-strata`, `inkling2mini-llamacpp`, `inkling2mini-strata`, `ornith-1.0` (and the Tess entries in config).

### 2. Smoke-test the local API and omp harness

Reproduce the measured smoke request (cold-load timing included):

```bash
curl -sS --max-time 300 -w '\nHTTP %{http_code} total=%{time_total}s\n' \
  http://127.0.0.1:9900/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen4-unbound-llamacpp","messages":[{"role":"user","content":"Reply with exactly the word OK and nothing else."}],"max_tokens":32,"temperature":0,"stream":false}'
```

Observed: HTTP 200, `total=34.334471s` (includes model load), prompt 32 tokens at 19.05 tok/s cold, 16 completion tokens at 48.57 tok/s, `draft_n` 10/10 accepted, VRAM after load 25,667,010,560 B used. Note: a single 16-token completion is a smoke test, not a throughput measurement; use the protocol in step 3 for stable numbers and repeat at least 3 times.

Test the omp path (verified):

```bash
omp --preset local-qwen4-strata --no-session -p --no-tools --thinking low \
  "Reply with exactly: OK"
```

Observed: `OK`, exit 0, 54.7 s including model load/switch.

### 3. Measure throughput and engine behavior

For **Strata**, use its owned benchmark protocol (saved profile is required; `strata doctor` currently reports `PROFILE_NOT_SELECTED`):

```bash
strata bench run --profile <saved-profile> --suite standard-v1 --out <new-dir> --json
# or a serving suite against a running Strata endpoint:
strata bench run --url <server-root> --suite serving-smoke --out <new-dir> --json
strata bench report <dir>
strata bench compare <dirA> <dirB>
```

For **llama.cpp**, measure through `llama-server` timings with the model's real flags (the Qwen4 config needs `--ple`, `-ot per_layer_token_embd=CPU`, mmap/lazy and speculative flags that `llama-bench` does not expose), or use `llama-bench` for plain GGUFs such as Qwen3.8-27B:

```bash
cd /home/benkalmus/repos/llm-inference/llama.cpp/build-vulkan/bin
./llama-bench -m <plain-model.gguf> -ngl 99 -fa on -ctk q8_0 -ctv q8_0 \
  -p 512,4096,8192 -n 128 -r 3 -o json
```

Record per configuration: prompt tok/s, decode tok/s, TTFT/prompt_ms, `draft_n_accepted/include`, VRAM peak, RSS, context length, engine version, git commit, model file SHA-256, and quantization. Compare only same-engine, same-context, same-quant runs.

### 4. Run coding evaluations with mechanical checks

Build and keep a **fixed private eval** of 10–25 tasks from your own repos. For each task store: repo commit, prompt, setup command, test/build/lint command, expected exit status or score, and optional timeout. The runner records per attempt: pass@1, pass after one retry, wall time, prompt/completion tokens (from `timings`), escalation used, and human interventions. Rotate tasks periodically so the eval does not become its own Goodhart target.

A minimal agent invocation pattern using the verified CLI:

```bash
omp --preset local-qwen4-strata --cwd <eval-repo> -p "<task prompt>"
```

Gate the result with the task's own command, for example `pytest`, `go test ./...`, `npm test`, `cargo test`. A task counts as solved only when the mechanical check passes and no unrelated tests regress. Run the same task list against a frontier model in the same harness to calibrate the gap, but keep the local model's cost and privacy advantages in the decision.

For external anchors, run them only at pinned versions and on matching harnesses:

- **Terminal-Bench 4.1** — Docker is installed at `/usr/bin/docker`; follow the official harness at <https://www.tbench.ai/>. Local models currently reach 21.2% independent (Qwen4) vs 59–66% for cloud ([Hearthscale](https://hearthscale.com/blog/local-llm-for-coding)), so use TB4.1 mainly to track hard-task progress.
- **SWE-bench / mini-SWE-agent** — use a pinned subset and record the known validity caveats; ~30% of SWE-bench Pro tasks were estimated broken ([OpenAI](https://openai.com/index/separating-signal-from-noise-coding-evaluations/)).
- **Aider polyglot** — not installed here; install only after approval and compare within its own harness.

### 5. The self-improvement loop

1. **Keep the task set and harness fixed** while changing one thing at a time: model/quant, engine, context size, KV cache, speculative decoding, tool set, prompt preset. Record a JSON/Markdown table per run.
2. **Use omp's goal + author-critic machinery** for code changes: `critic-structure` checks shape and duplication, `subtractor` reduces, `critic-behavior` verifies with tests; each accepted change needs a command that fails before and passes after. This is the in-repo version of controlled self-improvement.
3. **Tune the engine with retained evidence.** Use `strata tune plan/run/apply/rollback` and `strata timeskip run/apply` (or `strata presets`) rather than hand-editing flags; after any apply, rerun the standard benchmark and the private eval before keeping it. For llama-swap, version `configs/llama-swap.yml` in git and re-run the same smoke + eval matrix.
4. **Track the escalation rate.** Log local-pass rate, first-retry pass rate, and how often a task had to go to a cloud model. The home-lab goal is to maximize local pass rate on routine work while keeping the hard tail covered; do not use blended leaderboard scores as the fitness function.
5. **Re-evaluate on new releases and hardware.** When a new local model or engine update lands, rerun the probe, throughput protocol, and private eval; check the independent Terminal-Bench/FrontierCode rows and the fit math (VRAM + host RAM) before downloading. Keep the report's criteria (independent-anchor numbers, fit, speed, license) as the gate.
6. **Pin the environment for reproducibility.** Record the git commits for `llm-inference` (`4fca286` at analysis time) and `llama.cpp` (`e8e6c7af2`), `omp` 19.8.2, `strata` 0.2.29, model file SHA-256 (`sha256sum <file>`), and the exact llama-swap config. After a successful change, commit the config and update this report's numbers.

**Verification bar for the next iteration:** the report exists and is non-empty, all six required sections are present, every model/benchmark claim has a source URL, the local smoke commands return HTTP 200 / exit 0, and a new eval row can be filled from a mechanical check without human grading.
