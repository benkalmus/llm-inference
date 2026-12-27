# Local model benchmark (2026-12-26)

GPU: AMD RX 7900 XTX (gfx1100), 25.75 GB VRAM pool. Host: `cachyos`, llama-swap on `:9900`.
Script: `configs/bench-models.sh` (cold-unloads each model, sends one ~4K-token prompt with
`max_tokens: 64` and `stream: true, stream_options.include_usage: true`, then reads
`tokens.prompt_per_second` and `tokens.tokens_per_second` from `/api/metrics/activity`).
VRAM is the model's used-VRAM delta measured with `rocm-smi` against the ~0.53 GB desktop baseline.
`total_s` includes cold model load (page cache warm) and the 64-token reply.
Prompt tokens per model: 3963-4113 (tokenizer differences).
Vision/text twins were not compared (per request); the canonical non-`-text` entry is listed.
`ornith-1.0` was skipped per request (earlier VRAM probe: 22.06 GB delta).

| Model | Engine | VRAM (GB) | Prompt tok/s | Decode tok/s | Draft accepted | total_s |
|---|---|---:|---:|---:|---|---:|
| qwen4-unbound-strata | Strata HIP (q4_lite) | 21.74 | 3871.9 | 95.6 | 22/38 (58%) | 42.0 |
| qwen4-unbound-llamacpp | llama.cpp Vulkan master | 22.29 | 1676.8 | 110.6 | 34/56 (61%) | 32.2 |
| tess-4.5-strata | Strata HIP (inkling) | 18.52 | 2162.8 | 85.4 | 28/46 (61%) | 45.9 |
| tess-4.5-llamacpp | llama.cpp Vulkan master | 21.88 | 1415.4 | 25.1 | 25/247 (10%) | 24.6 |
| inkling2mini-strata | Strata HIP (inkling) | 19.57 | 2223 | 70.8 | 0/0 | 39.0 |
| inkling2mini-llamacpp | llama.cpp Vulkan master | 21.29 | 1406.8 | 59.3 | 31/91 (34%) | 24.2 |
| muse-glimmer-1.5-strata | Strata HIP (glimmer) | 22.05 | 1126.1 | 106.9 | 51/119 (43%) | 12.5 |
| muse-glimmer-1.5-llamacpp | llama.cpp Vulkan master | 19.60 | 887.5 | 45.6 | none | 23.3 |
| flint-1.1-llamacpp | llama.cpp Vulkan master | 20.74 | 2865.6 | 138.0 | none | 23.1 |
| flint-1.1-polystrata | PolyStrata HIP | 21.30 | 3168.9 | 87.6 | 22/32 (69%) | 11.3 |
| qwen3.5-4b-advisor | llama.cpp Vulkan master | 3.64 | 4689.4 | 168.7 | none | 5.5 |

Notes:
- **Qwen4 model versions:** these measurements were taken with Unbound v1.1 on 2026-12-26. Later that day both `qwen4-unbound-*` entries were repointed to Unbound v2.0 and `qwen4-swift-strata` was added; its rows are not in this table yet.
- These numbers are prefill/decode at ~4K context. Long-context prefill and decode are slower:
  earlier requests measured 424 prompt tok/s and 9.9 decode tok/s for `muse-glimmer-1.5-strata`
  at ~254K tokens, and 3398.7 prompt tok/s and 126.7 decode tok/s for `qwen4-unbound-strata`
  at ~259K tokens.
- `flint-1.1-llamacpp` and `qwen4-unbound-llamacpp` were re-benchmarked after the 2026-12-26
  VRAM-fit changes (`${kv-q4}` and `--no-mmproj-offload`); `qwen4-unbound-strata` after
  `--vram-reserve-mib 3600` (prefill 4749.6 -> 3871.9, decode 110.9 -> 95.6); `qwen3.5-4b-advisor`
  after `--ctx-size 32768` (VRAM 4.24 -> 3.64 GB, speed unchanged).
- Draft columns come from the engine's reported draft tokens; `-1` on llama.cpp entries without a
  drafter means no draft count was reported.
- Free VRAM after each model (25.22 GB usable minus VRAM delta): tess-4.5-strata 6.70,
  inkling2mini-strata 5.65, muse-glimmer-1.5-llamacpp 5.62, flint-1.1-llamacpp 4.48,
  inkling2mini-llamacpp 3.93, flint-1.1-polystrata 3.92, tess-4.5-llamacpp-text 3.80,
  tess-4.5-llamacpp 3.34, muse-glimmer-1.5-strata 3.17, ornith-1.0 3.16, qwen4-unbound-strata 3.48,
  inkling2mini-llamacpp-text 2.99, qwen4-unbound-llamacpp(-text) 2.93.
  TTS+STT use 2.75 GB; the 32K advisor uses 3.64 GB. See `docs/speech.md` for the matrix tiers.
