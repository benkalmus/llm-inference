# Qwen4-35B-A3B looping research

Research date: 2026-12-26. Question: the local Qwen4 Unbound quant in llama-swap and Strata loops often. Is that the Unbound fine-tune, and which alternative tunes or quants in the same size range are worth trying, based on user reports about looping?

## Bottom line

Looping is a base **Qwen4-35B-A3B** behaviour, not something introduced by the Unbound fine-tune. The same loop signatures appear on stock BF16, FP8, NVFP4, official Q4_K_M, Q8_0, Q2_K, Unbound, Swift, abliterated builds, Strata and Basalt packs, on vLLM, llama.cpp, Splash and Strata.

Two things are true at once:

- The local stack used **Unbound v1.1**, which is several releases old. Current upstream was **v2.0** (v1.4 before it). v1.4 fixed a tool-calling regression (Tool-Eval-Bench 87.0% -> 91.7%; stock 94.5%) and v2.0 is a clean rebuild. Upgrading is still worth doing, but it is not a loop cure.
- Context depth and repeated tool calls drive the loops more than the tune does. Most reports cluster above 80k-120k tokens, and the model copies its own recent actions once a few repeats are in context.

## Evidence that the base model loops

| Source | Model / quant / engine | Finding |
|---|---|---|
| [QwenLM/Qwen4#34](https://github.com/QwenLM/Qwen4/issues/34) | Stock official `Q4_K_M` | At 104k-239k context: identical tool call 3+ times, repeated sentences, re-answers previous turn after compaction. Also fails on Swift Q4_K_M (172 loop collapses, 105 duplicate-call suppressions in 1,395 requests / 8.5 h). |
| [QwenLM/Qwen4#23](https://github.com/QwenLM/Qwen4/issues/23) | Official FP8, NVFP4, BF16, abliterated FP8, Unsloth UD-Q4_K_M, Q2_K | "I'll write the tool call" loops. Reporter concludes: model behaviour, not serving or quantization. Abliteration did not change frequency. |
| [QwenLM/Qwen4#16](https://github.com/QwenLM/Qwen4/issues/16) | Stock BF16 | Polling loop reinforces through context: ended turn 40/40 at 0 prior polls, 0/120 at 25+ polls. A "stop now" instruction at the end of context restores 79/80; a system-prompt rule does not. |
| [Qwen4 discussion #179](https://huggingface.co/Qwen/Qwen4-35B-A3B/discussions/179) | Stock Q8_0 vs RCO pack, 112k-165k tokens | No added loop effect from their conversion (2/8 vs 2/8 strict repeats). Replaying stale tool results raised repetition-or-suspect shots from 7/20 to 15/20 (confounded with prompt depth). |
| [Qwen4 discussion #167](https://huggingface.co/Qwen/Qwen4-35B-A3B/discussions/167) | Stock Q4_K_M on llama.cpp, 269 real turns | 1.6% echo rate. Failure mode is verbatim periodic repetition. Their proxy cuts the stream and appends notes on the 3rd/5th identical tool call. |
| [r/LocalLLM "loops A LOT"](https://www.reddit.com/r/LocalLLM/comments/1ydp87y/qwen4_35b_a3b_loops_a_lot/) | Strata Compact, Unsloth UD-IQ3_XXS, Q8, BF16 | "It loops in every quant (including BF16)." Strata Compact loops too. |
| [r/unsloth Q5/Q8_K_XL vs Q8_0](https://www.reddit.com/r/unsloth/comments/1ye86o5/looping_issue_with_qwen4_35ba3b_udq5q8_k_xl_vs_q8/) | Unsloth UD-Q5/Q6/Q8_K_XL, ggml Q8_0 | Loops mostly beyond 80k-120k. Q8_0 loops least but still loops. |
| [r/LocalLLaMA "hmm's and loops"](https://www.reddit.com/r/LocalLLaMA/comments/1yt9tih/do_we_have_a_solution_to_qwen4s_hmms_and_loops/) | GSQ-RCO IQ3_XXS, Q8 KV, Unsloth, Swift | Mixed: one user says "only real answer is use a higher quant", one says Q8 KV still looped until context was capped at 256k / compaction 224k, one says switching to Unbound RCO IQ3_XXS fixed it. |

Unbound is usually reported as better than stock, not worse: one user switched from looping stock to Unbound RCO-IQ3_XXS and stopped looping ([comment](https://www.reddit.com/r/LocalLLaMA/comments/1yt9tih/comment/19unnofrtonmp/)); another had base loop after 30k and Unbound/Swift fine ([comment](https://www.reddit.com/r/LocalLLM/comments/1yj4vum/comment/19u0l81bfxhi9/)). The [5-build Q8 comparison](https://www.reddit.com/r/LocalLLaMA/comments/1ynk0jg/uncensored_qwen435ba3b_5_q8_builds_tested/) ranks Unbound v1.4 best overall (MMLU-Pro 82.9/87.5, 0/30 prompt injections, fastest decode, lowest median tokens).

Users also report Unbound still looping:

- v1.4 Q4_K_M keeps looping on tool calls ("true" loop; thinking says it will stop, then calls again): [r/LocalLLaMA v1.4 thread](https://www.reddit.com/r/LocalLLaMA/comments/1yjxrwr?sort=new)
- "calls the done-turn tool 50 times" on v1.4, same tool-call habit as base: [FeepingCreature](https://www.reddit.com/r/LocalLLaMA/comments/1yjxrwr/comment/19u451n20mmpu/)
- Still loops at 250k-400k context on Basalt: [LaCipe](https://www.reddit.com/r/LocalLLaMA/comments/1yjxrwr/comment/19u3zp66wok8w/)
- Recent post titled "[Unbound v2.0: repetition_penalty vs. infinite thinking loops](https://www.reddit.com/r/LocalLLaMA/comments/1yqg5ic/qwen435ba3bunbound_v20_repetition_penalty_vs/)" (body deleted) has comments suggesting repetition penalty 1.25-1.3.

## What changes loop frequency (user reports)

- **Context length.** Most reports occur after 80k-120k (`#34`, `#23`, r/unsloth). One user eliminated loops by capping at 256k with compaction at 224k. The local llama.cpp entries allow 393,216; the `ctx-size-moe` macro is 90K.
- **Sampling.** The official Qwen card says `presence_penalty` between 0 and 2 can reduce endless repetition; thinking-mode defaults are `temp 1.0, top_p 0.95, top_k 20, min_p 0.0, presence_penalty 0.0, repetition_penalty 1.0`. The local configs previously set `presence_penalty 0.5`; they were moved to `0.0` on 2026-12-26. Across threads the most repeated user fix is `repeat-penalty 1.05` (some use 1.01-1.1, one used 1.25-1.3 on Unbound v2.0). One r/mcp benchmark used `--repeat-penalty 1.1 --reasoning-budget 8192`: 54/54 answers, no loops.
- **Logit bias on hesitation tokens.** A llama.cpp user penalised 18 tokens (`Actually`, `Hmm`, `Wait`, `reconsider`, ...) with `--logit-bias ...-4`: thinking tokens 5,663 -> 2,447 per agent turn, 49/50 on MATH-500. Full flag list: [thread](https://www.reddit.com/r/LocalLLaMA/comments/1ytm6bo/cut_qwen4s_thinking_by_57_on_agent_turns_without/). It does not fix the "OK. Writing. Let me go." loop shape; a loop breaker or budget is needed there.
- **DRY sampler.** Suggested when repeat-penalty disturbs brackets or identifiers: `dry_multiplier` 0.6-0.8, plus `min_p` around 0.05.
- **Harness guard.** Suppress or reject the 3rd identical tool call and append a nudge at the end of context (`#16` measured 87% yield). Pure server-side stop-loss did not stop the model re-issuing the call in `#34`, but it stops the context burn.
- **Not MTP.** Both `#34` and `#23` show loops with healthy MTP acceptance and reproduce without MTP.
- **KV.** Mostly anecdotal: one user looped with fp16 KV but was fine with q8_0 KV; another says nvfp4 KV stopped getting stuck. No consistent pattern.
- **Thinking off is not a safe fix.** One r/mcp run with `enable_thinking=false` got 576 calls / 32 distinct (the same grep 275 times), while another user fixed loops by turning thinking off. Keep thinking on.

## Qwen4 tunes and quants in the same size range

All sizes fit the local 24 GB VRAM + 32 GB RAM envelope (main weights on GPU, 20B n-gram table from host RAM/SSD).

| Candidate | What it is | GGUF footprint | Uncensored | Looping feedback | Verdict |
|---|---|---|---|---|---|
| **Unbound v2.0 `RCO-IQ3_S`** ([GGUF](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound-GGUF)) | Current nokeep release; rebuilt from stock; BFCL 95/100; updated MTP; fresh v2.0 imatrix | **15.47 GiB main + 10.73 GiB engram** (26.20 GiB total, identical to v1.1) | Yes | v1.4 still loops for several users; v2.0 is days old and already has a "repetition_penalty vs infinite thinking loops" thread. Vendor test: repetition loops 36 vs 40 on 800 replies; "0.00% loops" on unboundBench. | **Adopted 2026-12-26.** Same size, drop-in path swap. |
| **Unbound v1.4 `RCO-IQ3_S`** | Previous release; tool calling 600/654 (91.7%) vs v1.3 569 (87.0%); repeated reasoning spans 19/48 vs stock 24/48 (BF16, fixed 48-problem diagnostic) | Same layout as v2.0 | Yes | Loops still reported on v1.4 | Fallback if v2.0 regresses. One user (`silverud`) says each release after the original regressed in their own tests. |
| **Unbound `IQ4_XS`** ([GGUF](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound-GGUF)) | Higher quant, same v2.0 release | 19.28 GiB main + 10.73 GiB engram | Yes | Higher quant reported as less loop-prone by several users, but Q4/Q5/Q8 all still loop | Worth testing if context is shortened to ~64K-90K. |
| **Swift Qwen4-35B-A3B** ([GSQ-RCO GGUF](https://huggingface.co/ukisai/Swift-Qwen4-35B-A3B-GSQ-RCO-GGUF)) | Stock-based fine-tune: 54% fewer thinking tokens (median), TB2.1 70.1 -> 77.1%, LiveCodeBench 65.0 -> 72.2%, DeepSWE 52.2 -> 53.4% | `IQ3_S` weights 15.11 GB on GPU (16.61 GB shard 1); pair with IQ4_NL engram 11.52 GB via `--ple`; KLD 0.116 wiki / 0.071 code | No (stock base) | `superniker` ([#34](https://github.com/QwenLM/Qwen4/issues/34)) still saw loops on Swift Q4_K_M (instrumented). Other users report it fine (`Number1OchoaHater`, `alineali` runs Swift GSQ-RCO IQ3_S at 128k). | **Adopted as Strata-only test entry 2026-12-26.** Not proven loop-free. |
| **SC117 Swift abliterated GSQ-RCO** ([repo](https://huggingface.co/SC117/Swift-Qwen4-35B-A3B-abliterated-GSQ-RCO-GGUF)) | Swift + SC117 abliteration, IQ3_S / IQ3_XXS / IQ2_S | Same shard-1 sizes as Swift | Mostly (99 -> 10% / 97 -> 5% refusals) | No loop data found | Combines uncensored + shorter thinking, if tested later. |
| **Swift VAL-APEX MiniPlus V3 Abliterated** ([repo](https://huggingface.co/IsValorum/Swift-Qwen4-35B-A3B-VAL-APEX-MiniPlus-V3-Abliterated-GGUF)) | Swift abliterated, custom tensor map (routed experts IQ3_S/IQ3_XXS, attention/shared Q8_0, router F32) | 14.39 GiB main plus n-gram | Yes | One user (`MYKY_`) runs it at temp 0.7 and says it works measurably best for them | Experimental, one recommendation only. |
| **HauhauCS Uncensored Aggressive / Balanced** ([repo](https://huggingface.co/HauhauCS/Qwen4-35B-A3B-Uncensored-HauhauCS-Aggressive)) | Weight-edit uncensor, no SFT/DPO, K_P quants, updated MTP, Q8_0 engram | `IQ3_XS` 15.19 GB without engram; `IQ3_M` 16.15 GB; engram Q8_0 21.76 GB mmap'd | Yes (0/465 refusals) | 5 days old, no loop reports found. Card recommends **Balanced** over Aggressive for long-context agentic work. | New, high-quality quant claims, unproven on loops. |
| **SC117 abliterated UD / GSQ-RCO** ([repo](https://huggingface.co/SC117/Qwen4-35B-A3B-abliterated-UD-GGUF)) | Stock + tensor edits; community says "modified tensors to combat overthinking"; P3 LoRA 69 MB can patch official Unsloth tiers | `UD-Q4_K_M` 35.18 GB total, GSQ-RCO IQ3 builds smaller | Mostly | No direct loop data. `kingo86` 5-build test: KLD 0.043, MMLU 78.6/87.5, but followed 4/30 prompt injections vs Unbound 0/30 | Alternative uncensored build if Unbound quality disappoints. |
| **Other abliterated builds** (OpenUncensored, Heretic v3, SpellBreaker/benthecarman, huihui, orcarouter, dealignai, AtomicChat) | Various refusal-removal pipelines | Similar | Yes | OpenUncensored Q4 reported stuck in thinking loops by one user; Heretic no loop reports, 97/102 same as stock in one test; SpellBreaker looks strong in `kingo86`'s follow-up | No loop advantage over Unbound; base model still loops. |
| **Unbound-RR / Ungarbled-v2-RR** ([repo](https://huggingface.co/firelzrd/Qwen4-35B-A3B-Unbound-RR)) | Zero layer-39 `o_proj` heads 9 and 12; based on Unbound v1.4; Ungarbled adds multilingual LoRA | No llama.cpp GGUF (QEngine CUDA / Halogen Strix Halo / safetensors only) | Yes | Earlier release: loop replay 67% -> 29% and 37% -> 7%, Ungarbled 8%. **Contradicted** by `#34`: same head-zeroing did not stop tool-call loops on stock Q4_K_M; `#130` author says it fixed thinking loops but not tool-call loops. | Experimental, needs self-quantizing, weak evidence for tool-call loops. |
| **GSQ-RCO / MACaQ-R / ggml Q8_0 / Unsloth UD (stock)** | Stock quant variants | GSQ-RCO `Q3_K` 15.11 GB; MACaQ-R 3-bit 24.98 GB single file | No | GSQ-RCO IQ3_XXS loops (thread above); Unsloth K_XL loops; Q8_0 loops least but still loops; MACaQ-R recommended by one user in loops thread, no data | Quant change alone is not a fix. |
| **Looped Qwen4** ([internet-projects/looped-qwen4](https://github.com/internet-projects/looped-qwen4), [SargeDev 3X](https://huggingface.co/SargeDev/Qwen4-35B-A3B-Looped-3X), [Shokou1 3x-q3/q4](https://huggingface.co/Shokou1/Looped-Qwen4-35B-A3B-3x-q3)) | Jason Titus loop adapter v2.2, needs patched llama.cpp or vLLM plugin | Adapter is 94 MB on top of any Qwen4 GGUF | No (stock base) | One Reddit user says the 3x looped adapter "stopped all the looping/overthinking" on their GSQ-RCO run. Controlled re-test: ties plain Qwen4 (82.6 vs 82.0), halves thinking tokens on planning/bug-fix, 1.8x slower on math; another analysis says Qwen4 loop gates stay <2%. | Interesting, but experimental: ~55% decode speed at 3 passes, MTP disabled, no uncensored variant. |

## Nearby models (not Qwen4-35B-A3B)

- **Muse Glimmer 1.5 30B** (already in llama-swap, both Strata and llama.cpp): two commenters in the loops thread say "switch to Muse Glimmer 1.5". Counter-evidence: [Muse glimmer 1.5 loops so bad](https://www.reddit.com/r/LocalLLM/comments/1yromjw/muse_glimmer_15_loops_so_bad), [seppia#598](https://github.com/sfumato-ai/seppia/issues/598) tool-call loop bug, and a [repetition-loop fix thread](https://github.com/kindlingai/realmark/issues/24). Zero download to test since it is already configured.
- **Qwen3.8-27B** (dense, not on disk): ~17 GB at Q4_K_M. Loops reported too: [how to stop tool call looping](https://www.reddit.com/r/LocalLLM/comments/1wb5wla/how_to_stop_tool_call_looping_with_qwen3827b), int4 AWQ 4.7 loops per 1k calls vs int8 1.9, abliterated 27B falls apart ([llama.cpp discussion #28430](https://github.com/ggml-org/llama.cpp/discussions/28430)). Some users run fp8 to 262k with "barely ever loops"; the [r/mcp benchmark](https://www.reddit.com/r/mcp/comments/1ye5ifo) calls it the safer judgment choice, 40% slower.
- **Already on disk, loop-prone:** Inkling 2 Mini ([Loop is the deal breaker](https://www.reddit.com/r/LocalLLaMA/comments/1y4c4xg/), [HF discussion #64](https://huggingface.co/thinkingmachines/Inkling-2-Mini/discussions/64), [thinking forever](https://www.reddit.com/r/LocalLLaMA/comments/1y6n9r7/)). Tess 4.5 is an Inkling 2 Mini SFT; no separate loop data found. Ornith-1.0-35B has [tool loops](https://github.com/deepreinforce-ai/Ornith-1/issues/4) and [reasoning degradation at 70-80k](https://huggingface.co/ornith-ai/Ornith-1.0-35B-GGUF/discussions/22). Flint 1.1 had no loop reports in what was checked.

## Local configuration changes (2026-12-26)

- Updated both Unbound entries to Unbound v2.0: llama.cpp `RCO-IQ3_S` (`00001-of-00002` + paired engram shard 2 + v2.0 `mmproj-BF16`) and Strata `Balanced.strata`. Model IDs stay `qwen4-unbound-llamacpp`, `qwen4-unbound-llamacpp-text`, `qwen4-unbound-strata`.
- Added Strata-only test entry `qwen4-swift-strata` (alias `qwen4-swift`) using Swift Qwen4-35B-A3B `GSQ-RCO-IQ3_S` with an `IQ4_NL` engram table and built-in `blk.40` MTP.
- Changed Qwen4 sampling to the upstream recommended values: `presence_penalty 0.0`, `repeat_penalty 1.0`, `temperature 1.0`, `top_p 0.95`, `top_k 20`, `min_p 0.0`.

## Recommended experiment order if loops continue

1. Lower the daily context cap from 393,216 to 90K-128K and keep prompts append-only. Try `repeat-penalty 1.05` or DRY 0.6-0.8. Try the hesitation-token `--logit-bias` list or a reasoning budget with a message. Add a harness guard that rejects a 3rd identical tool call and appends a stop nudge.
2. Compare Unbound v2.0 against Swift `qwen4-swift-strata` on the prompt that loops today.
3. If neither fixes it: test Unbound `IQ4_XS` at a shorter context, another uncensored build (SC117 abliterated GSQ-RCO or HauhauCS Balanced K_P), or an already-installed non-Qwen4 model (Muse Glimmer 1.5 or Tess 4.5).
4. Skip for now: abliterated clones as a loop fix, Unbound-RR (contradicted for tool-call loops, no GGUF), and looped Qwen4 adapters (experimental, slower, muted results on Qwen4).

## Main sources

- QwenLM/Qwen4 issues: [#16](https://github.com/QwenLM/Qwen4/issues/16), [#23](https://github.com/QwenLM/Qwen4/issues/23), [#34](https://github.com/QwenLM/Qwen4/issues/34)
- Qwen4 HF discussions: [#130](https://huggingface.co/Qwen/Qwen4-35B-A3B/discussions/130), [#167](https://huggingface.co/Qwen/Qwen4-35B-A3B/discussions/167), [#179](https://huggingface.co/Qwen/Qwen4-35B-A3B/discussions/179)
- Unbound: [v2.0 changelog](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound/raw/main/docs/CHANGELOG.md), [v1.4 benchmarks](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound/raw/v1.4/docs/BENCHMARKS.md), [GGUF](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound-GGUF), [Strata](https://huggingface.co/nokeepai/Qwen4-35B-A3B-Unbound-Strata)
- Swift: [model card](https://huggingface.co/ukisai/Swift-Qwen4-35B-A3B), [GSQ-RCO GGUF](https://huggingface.co/ukisai/Swift-Qwen4-35B-A3B-GSQ-RCO-GGUF)
- Reddit threads: [Qwen4 35B A3B loops A LOT](https://www.reddit.com/r/LocalLLM/comments/1ydp87y/qwen4_35b_a3b_loops_a_lot/), [looping UD-Q5-Q8_K_XL vs Q8_0](https://www.reddit.com/r/unsloth/comments/1ye86o5/looping_issue_with_qwen4_35ba3b_udq5q8_k_xl_vs_q8/), [Unbound v1.4 thread](https://www.reddit.com/r/LocalLLaMA/comments/1yjxrwr?sort=new), [5 Q8 builds tested](https://www.reddit.com/r/LocalLLaMA/comments/1ynk0jg/uncensored_qwen435ba3b_5_q8_builds_tested/), [cut Qwen4 thinking by 57% with logit bias](https://www.reddit.com/r/LocalLLaMA/comments/1ytm6bo/cut_qwen4s_thinking_by_57_on_agent_turns_without/), [hmm's and loops](https://www.reddit.com/r/LocalLLaMA/comments/1yt9tih/do_we_have_a_solution_to_qwen4s_hmms_and_loops/)
- Local configs: [`configs/llama-swap.yml`](../configs/llama-swap.yml), [`docs/RUNNING.md`](RUNNING.md)
