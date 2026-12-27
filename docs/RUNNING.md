## Running

For the active multi-model setup (llama-swap, Strata, keepalive), see [Current production stack](#current-production-stack) below. The sections before that describe raw llama.cpp setup and older examples.

### Quick reference

```sh
cd /home/benkalmus/repos/llm-inference/llama.cpp/build/bin
```

### Test a model

```sh
./llama-cli -m /data/shared/llm-models/Qwen3.6-35B-A3B-UD-IQ4_XS.gguf \
  -ngl 99 -p "Say OK" -n 64 \
  --cache-type-k q8_0 --cache-type-v q8_0
```

### Single-model server (direct, no proxy)

```sh
./llama-server -m /data/shared/llm-models/Qwen3.6-35B-A3B-UD-IQ4_XS.gguf \
  -ngl 99 --port 9901 --host 127.0.0.1 \
  --cache-type-k q8_0 --cache-type-v q8_0
```

Starts OpenAI-compatible API at `http://127.0.0.1:9901/v1`. Web UI at `http://127.0.0.1:9901`.

### Multi-model router server

llama-server can serve many models from one process, automatically loading/unloading on demand.

#### Option A: models directory

Drop GGUF files into a directory. Server scans it and serves them all.

```sh
./llama-server --models-dir /data/shared/llm-models \
  -ngl 99 --port 9901 --host 127.0.0.1 \
  --cache-type-k q8_0 --cache-type-v q8_0 \
  --models-max 2
```

Models appear as their filenames (minus `.gguf`). Requests use the `"model"` field to pick one.

`--models-max 2` means only 2 models loaded in VRAM at once. Others get swapped automatically.

#### Option B: preset file (per-model flags)

Create `/data/shared/llm-models/llama-preset.ini`:

```ini
version = 1

[*]
ngl = 99
cache-type-k = q8_0
cache-type-v = q8_0
flash-attn = on

[Qwen3.6-35B-A3B-UD-IQ4_XS]
; model key matches the filename (without .gguf)
load-on-startup = true
c = 32768

[Qwen3.6-8B-Q4_K_M]
c = 65536
```

Then start:

```sh
./llama-server --models-preset /data/shared/llm-models/llama-preset.ini \
  --port 9901 --host 127.0.0.1 --models-max 2
```

Note: `--models-dir` not needed when using a preset. Preset keys auto-resolve to files in the same directory.

### opencode integration

In `~/.config/opencode/opencode.json`, add under `"provider"`:

```jsonc
"llama-cpp": {
    "model": "Qwen3.6-35B-A3B-UD-IQ4_XS",
    "apiBase": "http://localhost:9901/v1",
    "apiKey": "noop"
}
```

For llama-swap multi-model, use the alias as model name and point at llama-swap's port.

### Systemd user service (autostart on login)

`~/.config/systemd/user/llama-server.service`:

```ini
[Unit]
Description=llama.cpp inference server (Qwen 3.6 MoE)
After=network.target

[Service]
Type=exec
ExecStart=/home/benkalmus/repos/llm-inference/llama.cpp/build/bin/llama-server \
  -m /data/shared/llm-models/Qwen3.6-35B-A3B-UD-IQ4_XS.gguf \
  -ngl 99 --port 9901 --host 127.0.0.1 \
  --cache-type-k q8_0 --cache-type-v q8_0

Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
```

Enable:

```sh
systemctl --user daemon-reload
systemctl --user enable --now llama-server.service
journalctl --user -u llama-server.service -f
```

### LAN access

llama-swap listens on `0.0.0.0:9900` by default, so other machines on the LAN can reach it at `http://<this-host>:9900/v1`. Their opencode config would set:

```jsonc
"llama-cpp": {
    "model": "qwen-35b-moe",
    "apiBase": "http://<hostname-or-ip>:9900/v1",
    "apiKey": "noop"
}
```

### Per-model sampling parameters

Each model in llama-swap.yml has its own sampling defaults set via llama-server flags. These are server-side fallbacks -- the client can override per-request.

Recommended values from HuggingFace model cards:

| Mode | temp | top_p | top_k | min_p | presence_penalty | repeat_penalty |
|------|------|-------|-------|-------|-----------------|----------------|
| Think / coding | 0.6 | 0.95 | 20 | 0.0 | 0.0 | 1.0 |
| Think / general | 1.0 | 0.95 | 20 | 0.0 | 1.5 | 1.0 |
| Instruct / general | 0.7 | 0.8 | 20 | 0.0 | 1.5 | 1.0 |
| Instruct / reasoning | 1.0 | 1.0 | 40 | 0.0 | 2.0 | 1.0 |

Current models use coding defaults (`temp=0.6`). Adjust per-model by editing their `cmd:` lines in `llama-swap.yml`.

### Key flags

| Flag | What |
|------|------|
| `-ngl 99` | Offload all layers to GPU |
| `-c N` | Context size in tokens (default: model's default) |
| `--cache-type-k q8_0` | KV cache for K in 8-bit (saves VRAM) |
| `--cache-type-v q8_0` | KV cache for V in 8-bit |
| `--flash-attn on` | Flash attention (faster at long context, 8K+) |
| `-np N` | Number of parallel slots (default: auto) |
| `--cont-batching` | Continuous batching (default: on) |
| `--alias NAME` | Set model name for API responses |
| `--temp N` | Sampling temperature (default: 0.8) |
| `--top-k N` | Top-K sampling (default: 40) |
| `--top-p N` | Top-P sampling (default: 0.9) |
| `--min-p N` | Min-P sampling (default: 0.05) |
| `--repeat-penalty N` | Repetition penalty (default: 1.1) |
| `--mlock` | Lock model in RAM (prevents swapping) |
| `--no-mmap` | Slower load but avoids pageouts |
| `--metrics` | Prometheus-compatible metrics at `/metrics` |
| `--sleep-idle-seconds N` | Sleep after N seconds idle (power saving) |

### RX 7900 XTX tuning

- 24 GB VRAM is enough for Qwen3.6-35B-A3B IQ4_XS (~17 GB) plus KV cache
- `--cache-type-k q8_0 --cache-type-v q8_0` halves KV cache size vs f16
- For the 35B MoE model (3B active), generation is very fast. VRAM bottleneck is KV cache at long context, not compute.
- CPU threads (`-t`) matter little when GPU is doing all layers

### Model swap: how it works

llama-server's router mode (`--models-dir` or `--models-preset`) loads models on demand. When a request comes in for a model not currently loaded:

1. Server loads it from disk into VRAM
2. If VRAM is full, the least recently used model gets unloaded first
3. Subsequent requests to the unloaded model trigger a reload

This is NOT truly instant (loading a 17 GB model takes 10-30s from SSD), but it works without manual intervention. No other inference engine on AMD does this. Alternatives for instant swap:

- Run separate `llama-server` instances on different ports (one per model). opencode can point different projects at different ports.
- Keep only one model loaded and accept the load time.

### Model download

Download GGUF files via HuggingFace:

```sh
# List available models in cache
./llama-cli --cache-list

# Download via llama.cpp's built-in HF support
./llama-cli --hf-repo Qwen/Qwen3.6-8B-GGUF --hf-file qwen3.6-8b-q4_k_m.gguf \
  -m /data/shared/llm-models/qwen3.6-8b-q4_k_m.gguf

# Or use huggingface-cli
huggingface-cli download Qwen/Qwen3.6-8B-GGUF qwen3.6-8b-q4_k_m.gguf \
  --local-dir /data/shared/llm-models --local-dir-use-symlinks False
```

### llama-swap (model swap proxy)

[llama-swap](https://github.com/mostlygeek/llama-swap) sits in front of `llama-server` and spawns/kills model processes on demand. Unlike llama-server's router (in-process model loading), llama-swap adds:

- TTL-based auto-unload (free VRAM after N idle seconds)
- Model aliases (call your local model "gpt-4o-mini")
- Request filters (strip/set params before forwarding)
- Works with any OpenAI-compatible backend (vllm, tabbyAPI, etc.)

Config: `/home/benkalmus/repos/llm-inference/configs/llama-swap.yml`

```yaml
healthCheckTimeout: 60

models:
  "qwen-35b-moe":
    cmd: >
      /home/benkalmus/repos/llm-inference/llama.cpp/build/bin/llama-server
      --port ${PORT} --host 127.0.0.1
      -m /data/shared/llm-models/Qwen3.6-35B-A3B-UD-IQ4_XS.gguf
      -ngl 99 --cache-type-k q8_0 --cache-type-v q8_0
      --flash-attn on
      --temp 0.6 --top-k 20 --top-p 0.95 --min-p 0.0
      --repeat-penalty 1.0
    proxy: http://127.0.0.1:${PORT}
    aliases:
      - "opencode"
      - "default"
    ttl: 600
```

Start:

```sh
/home/benkalmus/repos/llm-inference/llama-swap/llama-swap \
  -config /home/benkalmus/repos/llm-inference/configs/llama-swap.yml \
  -listen 0.0.0.0:9900
```

Models load on first request only (nothing loaded at startup).

#### Systemd user service

Service file at `/home/benkalmus/repos/llm-inference/configs/llama-swap.service`.
Symlink into `~/.config/systemd/user/`:

```sh
mkdir -p ~/.config/systemd/user
ln -sf \
  /home/benkalmus/repos/llm-inference/configs/llama-swap.service \
  ~/.config/systemd/user/llama-swap.service
systemctl --user daemon-reload
systemctl --user enable --now llama-swap.service
journalctl --user -u llama-swap.service -f
```

#### opencode config for llama-swap

```jsonc
{
  "llama-cpp": {
    "api": "http://cachyos.local:9900/v1",
    "options": {
      "apiKey": "noop",
      "baseURL": "http://cachyos.local:9900/v1"
    },
    "models": {
      "qwen-35b-moe": {
        "name": "Qwen 3.6 35B MoE",
        "limit": {
          "context": 131072,
          "output": 32768
        }
      },
      "qwen-27b": {
        "name": "Qwen 3.6 27B",
        "limit": {
          "context": 131072,
          "output": 32768
        }
      }
    }
  }
}
```

Switch to the 27B dense model by changing `"model"` to `"qwen-27b"`.

## Current production stack

Active setup on `cachyos` (RX 7900 XTX, 24 GB VRAM, 32 GB RAM). `llama-swap` listens on `0.0.0.0:9900` and starts per-model `llama-server` or Strata backends on demand. The model config is [`configs/llama-swap.yml`](../configs/llama-swap.yml); the service is [`configs/llama-swap.service`](../configs/llama-swap.service).

### Models

| Model ID | Backend | Quant / pack | Context | Notes |
| --- | --- | --- | --- | --- |
| `qwen4-unbound-strata` | Strata main engine | Unbound **v2.0** `Balanced` + `PLE-Q4` + MTP | 317,440 | Primary omp/OpenCode model; text only. Alias `qwen4-35b-a3b-balanced`. Strata config sets `--vram-reserve-mib 3600` so TTS/STT fit alongside (21.74 GB used). Sampling: `presence_penalty 0.0`, `repeat_penalty 1.0`. Config: `/mnt/ct-nvme/strata/config/llama-swap-qwen4-35b-a3b-balanced.json`. |
| `qwen4-unbound-llamacpp` | llama.cpp Vulkan master | Unbound **v2.0** `RCO-IQ3_S` + paired IQ4_NL engram + v2.0 mmproj + MTP | 393,216 | Alias `qwen4-llamacpp`. `--no-mmproj-offload` (CPU projector) leaves 2.93 GB free for TTS/STT. Sampling: `presence-penalty 0.0`, `repeat-penalty 1.0`. |
| `qwen4-swift-strata` | Strata q4_lite HIP | Swift `GSQ-RCO-IQ3_S` + IQ4_NL engram + `blk.40` MTP | 262,144 | Test entry; text only. Alias `qwen4-swift`. `--vram-reserve-mib 3600`; config `/mnt/ct-nvme/strata/config/llama-swap-qwen4-35b-a3b-swift.json`. |
| `inkling2mini-llamacpp` | llama.cpp Vulkan master | `UD-Q4_K_M` + `dspark-Q8_0` | 204,800 | Alias `inkling2mini`; mmproj runs on CPU. |
| `inkling2mini-strata` | Strata | `SQ-20` + DFlash2 | 393,216 | |
| `tess-4.5-llamacpp` | llama.cpp Vulkan master | `IQ4_XS` + DSpark | 262,144 | Alias `tess-llamacpp`. |
| `tess-4.5-strata` | Strata | `SQ-15` + Vision-v2 | 262,144 | Alias `tess-strata`. |
| `muse-glimmer-1.5-strata` | Strata | `UD-Q4_K_XL` + DFlash-2 | 524,288 | Alias `muse-glimmer`; text only. |
| `flint-1.1-llamacpp` | llama.cpp Vulkan master | `UD-Q3_K_XL` | 262,144 | Alias `flint-1.1`; no drafter. |
| `flint-1.1-polystrata` | PolyStrata local checkout | `UD-Q3_K_XL` | 65,536 | Experimental alternative; requires the local `PolyStrata/` checkout. |
| `qwen3.5-4b-advisor` | llama.cpp Vulkan master | `Q4_K_M` | 32,768 | `ttl: 300`; matrix `advisor` set pairs it with LLMs that leave 3.64 GB free. |
| `ornith-1.0` | llama.cpp Vulkan | `Q4_K_M` | 90,000 | |

The model files live under `/mnt/ct-nvme/llm-models`; Strata state and configs live under `/mnt/ct-nvme/strata` and are symlinked into the home directory to keep `/` free. llama-swap uses the current `llama.cpp` master builds under `/mnt/ct-nvme/llm-builds/build-{vulkan,hip}`.

### Start and check

```sh
ln -sf /home/benkalmus/repos/llm-inference/configs/llama-swap.service ~/.config/systemd/user/llama-swap.service
ln -sf /home/benkalmus/repos/llm-inference/configs/llama-keepalive.service ~/.config/systemd/user/llama-keepalive.service
systemctl --user daemon-reload
systemctl --user enable --now llama-swap.service
systemctl --user enable --now llama-keepalive.service
systemctl --user status llama-swap.service llama-keepalive.service
journalctl --user -u llama-swap.service -f
```

`llama-keepalive.service` runs `configs/llama-keepalive.sh`. While a `llama-server` or Strata process is running, it holds a logind sleep inhibitor; it releases the inhibitor after the last backend exits and the model has idled out.

### Smoke tests

`llama-swap` loads a model on its first request, so the first call includes the model load. `/health` does not load a model.

```sh
curl -sS http://127.0.0.1:9900/health
curl -sS http://127.0.0.1:9900/v1/models | jq -r '.data[].id'

curl -sS --max-time 300 http://127.0.0.1:9900/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen4-unbound-strata","messages":[{"role":"user","content":"Reply with exactly: OK"}],"max_tokens":64,"temperature":0}'
```

Test the omp local preset directly:

```sh
omp --preset local-qwen4-strata --no-session -p --no-tools --thinking low "Reply with exactly: OK"
```

Check the OpenCode config and its llama.cpp thresholds:

```sh
cd /home/benkalmus/repos/opencode-config && make verify
```

### Maintenance

- **Change a model or backend:** edit [`configs/llama-swap.yml`](../configs/llama-swap.yml), validate the YAML, then run `systemctl --user restart llama-swap.service`. The service uses `globalTTL: 600` and `healthCheckTimeout: 300`; per-model `ttl` values override the idle timeout. `llama-swap` currently binds `0.0.0.0:9900` and has no API key; restrict the listen address or firewall the port if LAN access is not intended.
- **Keep model IDs and limits in sync:** edit `configs/llama-swap.yml`, then run `bun configs/sync-models.js` to refresh omp's generated `modelOverrides` and opencode's generated `providers.llama-cpp.models` block, restart `llama-swap`, and run `omp models refresh`. A local model must also match the presets in omp `config.yml` and the `llama-cpp/<id>` keys in `~/repos/opencode-config/cortexkit/.config/cortexkit/magic-context.jsonc`. Strata configs also carry `model_name` (for example `qwen4-35b-a3b-balanced`, which llama-swap exposes as `qwen4-unbound-strata` via `useModelName`). After changing identifiers or limits, restart `llama-swap`, run the `omp` smoke test, and run `make verify` in `opencode-config`.
- **Logs and health:** `journalctl --user -u llama-swap.service -f`; `systemctl --user status llama-swap.service llama-keepalive.service`; `curl -sS http://127.0.0.1:9900/health`; `curl -sS http://127.0.0.1:9900/v1/models | jq -r '.data[].id'`. The host also has a local drop-in at `~/.config/systemd/user/llama-swap.service.d/memory-guard.conf` that caps llama-swap memory; it is not stored in this repo.
- **VRAM and processes:** check `rocm-smi --showmeminfo vram` and `pgrep -af 'llama-server|strata'`. To unload immediately, restart `llama-swap.service`; otherwise the idle TTL does it.
- **Update backends:** `llama.cpp` and `llama-swap` are submodules; pull and rebuild the needed build directories, then update the paths in `configs/llama-swap.yml` if the builds move. Strata configs live in `/mnt/ct-nvme/strata/config`; keep the `--engine strata` entrypoint and `model_name` aligned with `llama-swap.yml`.
- **Keepalive:** if a backend process name changes, update `PATTERN` in `configs/llama-keepalive.sh` (currently `llama-server`, `strata-q4-lite`, and `strata-inkling`) and run `systemctl --user restart llama-keepalive.service`. Check active locks with `systemd-inhibit --list`.
- **Housekeeping:** `PolyStrata/` is a local optional checkout for `flint-1.1-polystrata` and is ignored by git. The legacy storage directory `/mnt/ct-nvme/llm-models/qwen4-unbound-strata` keeps its old name because the Strata pack embeds absolute paths; rename both the directory and all config paths together if you want to clean that up.

### Quirks

- **24 GB VRAM is a hard ceiling.** The llama.cpp header in `configs/llama-swap.yml` records that loading over ~23 GB total causes KV cache to spill to host RAM and collapse over PCIe. `qwen4-unbound-llamacpp` at 384K is close to that ceiling; use the Strata entry for long-context work or lower context size.
- **32 GB system RAM is the Qwen4 constraint.** Qwen4's PLE table is large and should stay host-side (`--ple-io direct` for Strata; `--load-mode mmap --lazy-mode on -ot per_layer_token_embd=CPU` for llama.cpp) with the Q4 PLE file. If Strata prefill is starved on this host, set `STRATA_RESIDENT_HEADROOM_GIB=4` in the service environment; the default headroom can leave too little RAM for prefill.
- **Hybrid-model prompt caching is fragile.** Interrupts, prompt rewrites, or a changed early prompt can force llama.cpp to discard checkpoints and reprocess the full context. Keep prompts append-only, keep `--reasoning-preserve`, and keep the Strata `env_to_user`, `preserve_thinking`, and `warm_start` settings enabled. `llama.cpp` uses `--cache-ram` and `--ctx-checkpoints 32`; do not disable attention rotation.
- **Backend contexts differ.** The primary Strata Qwen4 model is 317,440 tokens; `qwen4-unbound-llamacpp` is 393,216. Client limits in omp, OpenCode, and `magic-context` must match the model ID they point at.
- **Keepalive is a proxy, not a model check.** It holds a sleep inhibitor whenever any matching process exists, including an explicitly loaded `llama-server` for Flint or a matrix fixture. `llama-swap` keeps processes alive for the idle TTL, so the system stays awake until that TTL expires.
- **PolyStrata is experimental here.** `flint-1.1-polystrata` expects the local `PolyStrata/` checkout, its virtualenv, and `/home/benkalmus/repos/llm-inference/PolyStrata/terminal/strata-flint-ud-q3_k_xl.json`; it is not part of the main model clients.
- **Qwen4 looping and sampling.** Qwen4-35B-A3B loops on long agent sessions across stock, Unbound, Swift and quantized builds; see [`docs/qwen4-loop-research.md`](qwen4-loop-research.md). Both Unbound entries now use the upstream thinking-mode sampling defaults (`temperature 1.0`, `top_p 0.95`, `top_k 20`, `min_p 0.0`, `presence_penalty 0.0`, `repetition_penalty 1.0`). The quickest mitigations from user reports are a lower context cap, `--repeat-penalty 1.05`, a reasoning budget, and a harness loop guard.
- **Local model safety.** The configured Qwen4 Unbound weights are uncensored and the API has no authentication. Keep the port private and do not expose the model to untrusted users.
