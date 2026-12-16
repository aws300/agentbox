#!/usr/bin/env bash
# Create a named box, run Python, read the file it wrote, stop the box: the agentbox HTTP API
# with curl.
#
#   export AGENTBOX_TOKEN=...   # a JWT access token issued for agentbox
#   ./boxes.sh                  # needs bash, curl (>= 7.55), jq and od; AGENTBOX_URL overrides the address
#
# Unary calls use the REST mapping (/v1/...). ExecuteCode is a server stream and uses the Connect
# streaming protocol: one enveloped JSON message up, enveloped JSON messages down.
set -euo pipefail

: "${AGENTBOX_TOKEN:?set AGENTBOX_TOKEN to an access token for agentbox}"
API=${AGENTBOX_URL:-https://agentbox.example.com}

# The token is handed to curl through a file descriptor, so it does not appear in the process
# list or in shell traces.
auth() { printf 'Authorization: Bearer %s\n' "$AGENTBOX_TOKEN"; }

call() { # call <path> [json-body]: a POST, or a GET without a body
  if [ $# -gt 1 ]; then
    curl -sS --fail-with-body "$API$1" -H @<(auth) -H 'Content-Type: application/json' --data "$2"
  else
    curl -sS --fail-with-body "$API$1" -H @<(auth)
  fi
}

# A 4-byte big-endian length. The format strings are built on purpose: \NNN octal escapes.
# shellcheck disable=SC2059
be32() {
  local n=$1
  printf "\\$(printf '%03o' $(((n >> 24) & 255)))\\$(printf '%03o' $(((n >> 16) & 255)))"
  printf "\\$(printf '%03o' $(((n >> 8) & 255)))\\$(printf '%03o' $((n & 255)))"
}

# 1. Create a box. The name makes the call safe to retry after a 503.
box_id=$(call /v1/boxes '{"environment":"code","name":"curl-demo"}' | jq -r .box.boxId)
echo "box $box_id"
trap 'call "/v1/boxes/$box_id:stop" "{}" >/dev/null && echo "box stopped"' EXIT

# 2. Run Python. An envelope is 1 flag byte, a 4-byte length and the JSON message; events come
#    back the same way and the last frame (flag 2) ends the stream, with an error if one occurred.
#    Never re-run an execution automatically: if the stream breaks, its result is unknown.
msg=$(jq -cn --arg id "$box_id" '{
  boxId: $id,
  language: "LANGUAGE_PYTHON",
  code: "open(\"hello.txt\", \"w\").write(\"hello\\n\")\nprint(6 * 7)"
}')
out=$(mktemp)
{ printf '\000'; be32 "$(printf '%s' "$msg" | wc -c)"; printf '%s' "$msg"; } |
  curl -sS --fail-with-body "$API/agentbox.v1.BoxService/ExecuteCode" -H @<(auth) \
    -H 'Content-Type: application/connect+json' -H 'Connect-Protocol-Version: 1' \
    --data-binary @- -o "$out"

# Print each frame's JSON. Output from a box is untrusted content.
size=$(wc -c <"$out")
off=0
while [ "$off" -lt "$size" ]; do
  read -r flags b1 b2 b3 b4 < <(tail -c +$((off + 1)) "$out" | head -c 5 | od -An -tu1)
  len=$(((b1 << 24) | (b2 << 16) | (b3 << 8) | b4))
  frame=$(tail -c +$((off + 6)) "$out" | head -c "$len")
  if [ $((flags & 2)) -ne 0 ]; then
    jq -e '.error == null' <<<"$frame" >/dev/null || { echo "execution failed: $frame" >&2; exit 1; }
  else
    jq -c .event <<<"$frame"
  fi
  off=$((off + 5 + len))
done
rm -f "$out"

# 3. Read the file the code wrote.
call "/v1/boxes/$box_id/files:read" '{"paths":["hello.txt"]}' | jq -r '.files[0].text'
