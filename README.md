# LLM Inference

Local LLM inference on AMD RX 7900 XTX (CachyOS Linux) using llama.cpp (Vulkan primary, HIP fallback) and Strata.

## Structure

```
llama.cpp/     ← submodule (upstream: ggml-org/llama.cpp)
llama-swap/    ← submodule (upstream: mostlygeek/llama-swap)
configs/       → llama-swap.yml, llama-swap.service, llama-keepalive.{service,sh}
docs/          → RUNNING.md, local-frontier-research.md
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
