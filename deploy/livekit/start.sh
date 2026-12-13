#!/bin/sh
# B68.48 — start the LiveKit media server with its API key and secret and nothing else.
#
# The container reads lens.env (docker-compose.yaml, service `livekit`), because lens signs call tokens with the same
# key and secret and lens.env is where an operator sets them, once. `env -i` then starts the server with an empty
# environment holding only LIVEKIT_KEYS, so the rest of lens.env never reaches the media server's process.
set -eu
key="${LENS_LIVEKIT_API_KEY:-}"
secret="${LENS_LIVEKIT_API_SECRET:-}"
if [ -z "$key" ] || [ ${#secret} -lt 32 ]; then
	echo "livekit: set LENS_LIVEKIT_API_KEY and LENS_LIVEKIT_API_SECRET (32 characters or more) in lens.env" >&2
	exit 1
fi
exec env -i LIVEKIT_KEYS="$key: $secret" /livekit-server --config /etc/livekit.yaml
