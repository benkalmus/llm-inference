#!/usr/bin/env bash
# Install: ln -snf $(pwd)/configs/llama-keepalive.service ~/.config/systemd/user/
# llama-keepalive: hold a logind sleep-inhibitor while any llama-server runs.
#
# llama-swap keeps spawned llama-server processes alive for `ttl` seconds
# after the last request (globalTTL: 600 in llama-swap.yml), so "a llama-server
# is running" is a good proxy for "an LLM model is loaded / recently used".
#
# While the inner inhibitor runs, the system cannot suspend. The lock is
# released a few seconds after the last llama-server exits, letting the
# machine sleep once the model has idled out.
set -u

# Bracket trick: the regex never matches this script's own command line
# (the literal text "[l]lama-server" does not contain "llama-server").
PATTERN='[l]lama-server|[s]trata-q4-lite|[s]trata-inkling'
CHECK_INTERVAL=30
POLL_INTERVAL=30

inhibit_while_loaded() {
    # systemd-inhibit holds the sleep lock for as long as its child runs.
    # The child re-checks every few seconds and exits once the model unloads.
    systemd-inhibit \
        --what=sleep \
        --who=llama-keepalive \
        --why="Local LLM model loaded (llama-server or strata running)" \
        bash -c "while pgrep -f '$PATTERN' >/dev/null 2>&1; do sleep $CHECK_INTERVAL; done"
}

while true; do
    if pgrep -f "$PATTERN" >/dev/null 2>&1; then
        echo "llama-server active: acquiring sleep inhibitor"
        inhibit_while_loaded || echo "inhibitor exited abnormally, will retry"
    fi
    sleep "$POLL_INTERVAL"
done
