# LLM Inference

Local LLM inference on AMD RX 7900 XTX (CachyOS Linux) using llama.cpp (Vulkan primary, HIP fallback) and Strata.

## Structure

```
llama.cpp/     ← submodule (upstream: ggml-org/llama.cpp)
llama-swap/    ← submodule (upstream: mostlygeek/llama-swap)
configs/       → llama-swap.yml, sync-models.js, llama-swap.service, llama-keepalive.{service,sh}, speech-tts-proxy.service, speech-omp-proxy.service, speech-realtime.service
docs/          → RUNNING.md, local-frontier-research.md, voice-research.md, speech.md
speaches/      → cachyos Speaches (Kokoro TTS fallback and legacy Whisper STT fallback)
speech-proxy/  → OpenAI-compatible TTS cleanup proxy in front of llama-swap
speech-omp-proxy/ → Go OMP Chat Completions adapter and Realtime voice policy proxy
```

## Setup

```sh
git submodule update --init --depth 1
```

llama.cpp requires a HIP build:

```sh
cd llama.cpp
mkdir build && cd build
cmake .. -DGGML_HIP=ON -DAMDGPU_TARGETS=gfx1100
make -j$(nproc)
```

llama-swap binary: download from [releases](https://github.com/mostlygeek/llama-swap/releases).

## Usage

See [docs/RUNNING.md](docs/RUNNING.md) for the raw llama.cpp examples and the [current production stack](docs/RUNNING.md#current-production-stack) for the llama-swap, Strata, omp, and OpenCode setup.

## Model catalog and client sync

`configs/llama-swap.yml` is the single source of truth for local chat models.
Each chat model entry declares the metadata both clients use:

```yaml
  "tess-4.5-llamacpp":
    # cmd/proxy ...
    name: Tess 4.5 26B A3B (llama.cpp, vision)
    capabilities:
      in: [text, image]   # [text] = text-only
      out: [text]
      tools: true
      context: 262144
    metadata:
      max_tokens: 32768
      thinking: { mode: effort, efforts: [minimal, low, medium, high], defaultLevel: high }
      # or: reasoning: true   (no effort levels, e.g. flint)
```

llama-swap renders these into `GET /v1/models` (`context_length`,
`architecture.input_modalities`, `capabilities`, `supported_parameters`, `meta`).
Run the sync script after changing the catalog:

```sh
bun configs/sync-models.js           # rewrite client configs
bun configs/sync-models.js --check   # exit 1 if they are out of date
```

It rewrites only the generated blocks:

- `~/repos/omp-config/omp/.omp/agent/models.yml` → `providers.llama-cpp.models`
- `~/repos/opencode-config/opencode/.config/opencode/opencode.json` → `providers.llama-cpp.models`

Both clients read these lists at startup (`omp models llama-cpp`, `opencode models`).
Model presets in omp `config.yml` and per-model thresholds in the opencode
magic-context config are still manual. Override paths with `LLAMA_SWAP_YML`,
`OMP_MODELS_YML`, `OPENCODE_JSON` if needed.

Vision and text variants are separate entries pointing at the same weights (with
and without `--mmproj` / strata `--vision`), each with its own `capabilities`
and context; the sync script picks up both automatically.

## Updating submodules

```sh
git submodule update --remote --depth 1
```

This pulls the latest commit from each upstream default branch.
Pin a specific version by committing the submodule change:

```sh
cd llama.cpp
git checkout <tag-or-commit>
cd ..
git add llama.cpp
git commit -m "chore: pin llama.cpp at <tag>"
```
