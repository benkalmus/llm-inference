## Running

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

  "qwen-27b":
    cmd: >
      /home/benkalmus/repos/llm-inference/llama.cpp/build/bin/llama-server
      --port ${PORT} --host 127.0.0.1
      -m /data/shared/llm-models/Qwen3.6-27B-UD-Q4_K_XL.gguf
      -ngl 99 --cache-type-k q8_0 --cache-type-v q8_0
      --flash-attn on
      --temp 0.6 --top-k 20 --top-p 0.95 --min-p 0.0
      --repeat-penalty 1.0
    proxy: http://127.0.0.1:${PORT}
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
  "provider": "llama-cpp",
  "llama-cpp": {
    "model": "qwen-35b-moe",
    "apiBase": "http://localhost:9900/v1",
    "apiKey": "noop"
  }
}
```

Switch to the 27B dense model by changing `"model"` to `"qwen-27b"`.

### Useful aliases

Add to `~/.bashrc` or `~/.zshrc`:

```sh
alias llama-update='cd /home/benkalmus/repos/llm-inference/llama.cpp && git pull && mkdir -p build && cd build && cmake .. -DGGML_HIP=ON -DAMDGPU_TARGETS=gfx1100 && make -j$(nproc)'
alias llama-server-start='/home/benkalmus/repos/llm-inference/llama.cpp/build/bin/llama-server -m /data/shared/llm-models/Qwen3.6-35B-A3B-UD-IQ4_XS.gguf -ngl 99 --port 9901 --host 127.0.0.1 --cache-type-k q8_0 --cache-type-v q8_0'
alias llama-swap-start='/home/benkalmus/repos/llm-inference/llama-swap/llama-swap -config /home/benkalmus/repos/llm-inference/configs/llama-swap.yml -listen 0.0.0.0:9900'
```
