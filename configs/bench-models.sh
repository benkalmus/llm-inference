#!/usr/bin/env bash
# Measure prefill and decode speed for llama-swap models with a fixed ~4k-token prompt.
# Usage: configs/bench-models.sh [model ...]
# Without arguments it benchmarks every chat model listed by /v1/models.
set -euo pipefail

SWAP=${LLAMA_SWAP_URL:-http://127.0.0.1:9900}
MAX_TOKENS=${BENCH_MAX_TOKENS:-64}
PARA="The benchmark measures prompt processing and token generation speed for local language models served through llama-swap. It uses a fixed block of prose so every model sees close to the same input length while tokenizer differences are reported as measured."
PROMPT=""
for _ in $(seq 1 90); do
	PROMPT+="$PARA "
done

if [ "$#" -gt 0 ]; then
	MODELS=("$@")
else
	mapfile -t MODELS < <(curl -s "$SWAP/v1/models" | jq -r '.data[].id')
fi

printf 'model\tinput_tokens\tcache_tokens\tprompt_tok_s\toutput_tokens\tdecode_tok_s\tdraft_tokens\tdraft_accepted\ttotal_s\thttp\n'
for m in "${MODELS[@]}"; do
	curl -s -o /dev/null -X POST "$SWAP/api/models/unload/$m" || true
	sleep 2
	id0=$(curl -s "$SWAP/api/metrics/activity" | jq -r '.data[0].id // 0')
	payload=$(jq -n --arg model "$m" --arg prompt "$PROMPT" --argjson max "$MAX_TOKENS" \
		'{model:$model, messages:[{role:"user", content:$prompt}], max_tokens:$max, stream:true, stream_options:{include_usage:true}}')
	http=$(curl -s -o /dev/null --max-time 600 -w '%{http_code}' -X POST "$SWAP/v1/chat/completions" \
		-H 'Content-Type: application/json' --data-binary "$payload" || echo 'curl-fail')
	rec=""
	for _ in $(seq 1 20); do
		rec=$(curl -s "$SWAP/api/metrics/activity" | jq -c --arg m "$m" --argjson id0 "$id0" \
			'[.data[] | select(.id > $id0 and .model == $m)][0] // empty')
		[ -n "$rec" ] && break
		sleep 0.5
	done
	if [ -z "$rec" ]; then
		printf '%s\t\t\t\t\t\t\t\t\t%s\n' "$m" "$http"
	else
		jq -r --arg m "$m" --arg http "$http" \
			'[$m, .tokens.input_tokens, .tokens.cache_tokens, .tokens.prompt_per_second, .tokens.output_tokens, .tokens.tokens_per_second, .tokens.draft_tokens, .tokens.draft_acc_tokens, (.duration_ms / 1000), $http] | @tsv' <<<"$rec"
	fi
	curl -s -o /dev/null -X POST "$SWAP/api/models/unload/$m" || true
done
