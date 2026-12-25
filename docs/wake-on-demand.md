# Wake-on-demand research: cachyos endpoints behind OpenWebUI

Status: research only, nothing implemented for the OpenWebUI proxy into `llama-swap`/speech on cachyos. Superseded in part: Open WebUI now uses the LAN IP `192.168.100.19`; omp and Paseo keep using Tailscale `100.64.0.1`; see `docs/speech.md`.

## Current facts

- `cachyos` runs `llama-swap` on `0.0.0.0:9900` (llama + Strata models), user unit `llama-swap.service` is `enabled`, `Linger=yes`. It starts on boot without a desktop login.
- `cachyos` speech backends are children of `llama-swap` on `0.0.0.0:9900`; `speech-tts-proxy.service` listens on `0.0.0.0:8003` and forwards to `127.0.0.1:9900`. Optional Speaches listens on `0.0.0.0:8002` when started.
- OpenWebUI on opti uses the LAN IP for chat and speech: `http://192.168.100.19:9900/v1` and `http://192.168.100.19:8003/v1`. omp and Paseo keep Tailscale `http://100.64.0.1:9900/v1` and `http://100.64.0.1:8003/v1`. No `speaches` container runs on opti.
- The stale `cachyos` `extra_hosts` mapping to `192.168.100.18` was removed. OpenWebUI Ollama and ComfyUI settings also use `192.168.100.19`; `cachyos:9900`, `cachyos.local:9900`, and `cachyos:8188` are no longer used in OpenWebUI settings.
- `cachyos` WoL: `/sys/class/net/enp42s0/device/power/wakeup` is `enabled`; confirm `sudo ethtool enp42s0` reports `Wake-on: g`.
- `opti` has `wol-http` active on `*:8000` (systemd user unit); `GET http://127.0.0.1:8000/wake/cachyos` sends the magic packet (config has `cachyos`). `wol.benkalmus.com` and `wake.benkalmus.com` point at opti.
- `pi-gate` (Raspberry Pi 4, `192.168.100.16`) already implements the public-domain edge wake path for opti; see below.

## Proposed OpenWebUI-on-demand proxy

Always-on intermediary on opti (for example port 9901), reachable from the OpenWebUI container as `host.docker.internal:9901`.

Flow:

1. OpenWebUI points both cachyos connections at `http://host.docker.internal:9901/v1`.
2. For real work requests (`POST /v1/chat/completions`, `/v1/completions`, `/v1/audio/*`), proxy probes `cachyos.local:9900` with a short 2-3s connect timeout.
3. If the short probe fails, call `GET http://127.0.0.1:8000/wake/cachyos` immediately.
4. Readiness loop: retry TCP connect to upstream up to ~90s; then relay bytes bidirectionally (streaming SSE passes through).
5. Concurrent requests share one in-flight wake (single-flight), rather than sending repeated wake packets.
6. `/v1/models` (and the Ollama discovery paths OpenWebUI polls, likely `/api/tags`, `/api/version`) must be served from a cached last-known list or an empty 200 **without waking** cachyos. OpenWebUI loads connection model lists when the UI opens; a raw TCP proxy would otherwise wake the work PC on page load.
7. Upstream target should be `cachyos.local` or a pinned DHCP reservation, not hard-coded `.19` (currently dynamic). Either point both OpenWebUI connections at the proxy and remove the stale `.18` extra_hosts entry.

Options considered:

- **A. Minimal:** `socat` + shell script/systemd unit on opti calling `/wake/cachyos`, polling, then `socat - host:9900`. Simple, but raw TCP wakes on `/v1/models` too.
- **B. Small Go HTTP proxy on opti (recommended):** distinguish discovery GETs from completion requests, serve cached model list, wake with single-flight, clear timeout/503 behavior.
- **C. OpenWebUI filter/pipe:** only covers requests routed through the function; native connections still fail. Not recommended.

Open questions: option A vs B; whether speech (`100.64.0.1:8002/8003`) should be moved behind the same proxy/wake gate or stay independent; first-request latency vs OpenWebUI client timeout.

## Existing external wake path for opti: pi-gate

`~/repos/pi-gate` is an always-on Raspberry Pi 4 (`192.168.100.16`, hostname `pi-gate`) that is the public edge for opti:

- `pi-gate-80.service` / `pi-gate-443.service` run `socat TCP4-LISTEN:<port>,fork ... SYSTEM:/usr/local/sbin/pi-gate-forward <port>`.
- `pi-gate-forward` targets `192.168.100.5:<port>`, probes it with a 1s TCP connect; on failure sends a WOL magic packet to `a4:bb:6d:79:06:96` via `wakeonlan -i 192.168.100.255` (rate-limited to once per 10s), logs to `/var/log/pi-gate-splice.log`, then runs `socat STDIO TCP4:192.168.100.5:<port>,retry=45,interval=2` (waits up to ~90s for opti to boot/resume).
- TLS terminates at Caddy on opti (unchanged); pi just splices TCP so ACME/certs stay on opti.
- Public DNS for `*.benkalmus.com` resolves to `81.179.170.5`; router forwards WAN TCP 80/443 to the pi (per README; verify router config).
- `opti-sleep-guard.timer` runs every 15 min; outside 01:00-08:00 it is a no-op unless `--force`. It suspends with `rtcwake -m mem` until 08:00 (or `--rtc N` seconds). Busy checks: pi edge traffic >=32KB/30s (read over SSH from pi `/var/run/pi-gate-edge-status`), host ESTABLISHED conns on `:22`/`:8000`, Jellyfin `:8096` sessions, active `apt-daily-upgrade`.
- Important guard caveats:
  - Run the dry-run as root: `sudo /usr/local/sbin/opti-sleep-guard --dry-run`. The root SSH key on opti (`root@opti`) is authorized on the pi and the pi auth log shows accepted public-key SSH from `192.168.100.5` during past 01:00-08:00 windows. Running dry-run as benkalmus on opti prints false `BUSY (pi-gate edge status unreadable)` because benkalmus has no key on the pi.
  - `--force` only bypasses the 01:00-08:00 time gate. BUSY checks (edge traffic, SSH/wake-UI session, Jellyfin, apt) still block suspend. Confirm `IDLE` from the root dry-run before scheduling a test.
  - Close all SSH sessions to opti before the guard evaluates, otherwise C2 (`:22` established) keeps it BUSY. From SSH, schedule with a delay so the session exits first:
    ```sh
    ssh opti.local 'sudo systemd-run --unit=opti-sleep-test --on-active=10s /usr/local/sbin/opti-sleep-guard --force --rtc 180'
    ```
  - The 15-minute timer is a no-op outside 01:00-08:00; testing in the daytime has no timer race. If testing inside the window, stop `opti-sleep-guard.timer` first.
- Test procedure (from pi-gate README):
  ```sh
  sudo /usr/local/sbin/opti-sleep-guard --dry-run     # expect IDLE
  # schedule the suspend after the SSH session closes (see above), then from elsewhere:
  ping -c1 -W2 192.168.100.5   # expect 100% loss
  curl --resolve movie.benkalmus.com:443:192.168.100.16 https://movie.benkalmus.com/ -o /dev/null -w '%{http_code} %{time_total}\n'
  # expect 302 after wake (~8s if opti was suspended, longer if full boot)
  ```
  For a real external test, hit `https://movie.benkalmus.com` (or `wake.benkalmus.com`) from a phone on mobile data. Verify pi splice log `/var/log/pi-gate-splice.log` and opti uptime/journal after wake. The splice log has already shown public peers (e.g. `86.20.5.242`) and the router (`192.168.100.1`) arriving on pi-gate -> opti:443.

## VBAN audio note

- `cachyos` loads `libpipewire-module-vban-send` (`vban-sender`, 5ch s16le 48kHz) sending VBAN to opti over LAN UDP 6980.
- `opti` loads `libpipewire-module-vban-recv` (`vban-receiver` / `vban-receiver-windows`, pipewire listening on UDP 6980).
 - VBAN is direct LAN traffic from cachyos to opti, not through pi-gate. The sleep guard's checks do not include VBAN or active audio, so an active VBAN stream does not keep opti awake; suspending opti cuts the audio until it wakes. Verify VBAN receiver/sender recovery after wake in the test.

## Live test results (2026-12-24)

1. **15:40 UTC — Pi edge wake via LAN-side curl.** `opti` suspended (S3); `curl --resolve movie.benkalmus.com:443:192.168.100.16 https://movie.benkalmus.com/` reached `pi-gate:443`, which sent a magic packet. `opti` resumed at 15:40:34 (`e1000e eno2: PHY Wakeup cause - Magic Packet`); request completed HTTP 302 in 36.6s. Uptime was unchanged (S3 resume). VBAN modules and UDP 6980 came back after wake.
2. **15:43 UTC — public TCP hit.** `opti-sleep-guard` suspended at 15:43:09 with `rtcwake` set for 15:46:10. Pi splice log shows `86.20.5.242:54434 -> 192.168.100.5:443` at 15:43:34; `opti` resumed at 15:43:37 by Magic Packet, well before the RTC fallback. RDAP: `86.20.5.242` is Virgin Media Limited (AS5089, GB), a consumer broadband range, not a datacenter. Caddy access log right after wake shows `ai.benkalmus.com` requests from a Windows Firefox client and `wake.benkalmus.com` from a Linux Firefox client (both arriving via pi), plus Nextcloud polling `cloud.benkalmus.com`. The trigger is therefore likely an already-open browser tab/client auto-reconnecting, not a verified phone-on-4G request. A clean phone-4G wake test is still pending.

### Follow-up risks

- `pi-gate-forward` sends a magic packet on **any** TCP connection to `:80`/`:443` (no SNI, path, or source check). Internet scanners, open browser tabs, and polling clients can wake `opti` unexpectedly and defeat the 01:00-08:00 auto-sleep. Options: accept the behavior, restrict/keys the public endpoint, or inspect SNI/path before waking.
- Any established SSH or `:8000` connection counts as BUSY in `opti-sleep-guard`, including agent/IDE SSH ControlMaster connections. Close all SSH sessions before sleep; our agent's ControlMaster was closed for the test.
