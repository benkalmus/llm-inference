#!/usr/bin/env bash
set -euo pipefail

env_file=$1
shift
if [[ -f $env_file ]]; then
	set -a
	# shellcheck disable=SC1090
	source "$env_file"
	set +a
fi
exec "$@"
