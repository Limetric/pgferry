#!/usr/bin/env bash
set -euo pipefail

opencode=$1
umask 077
sandbox=$(mktemp -d "$RUNNER_TEMP/opencode-review.XXXXXX")
trap 'rm -rf -- "$sandbox"' EXIT

export XDG_CONFIG_HOME="$sandbox/config" XDG_DATA_HOME="$sandbox/data"
export XDG_CACHE_HOME="$sandbox/cache" XDG_STATE_HOME="$sandbox/state"
export OPENCODE_CONFIG="$PWD/.github/opencode-review.json"

# V2 imports the V1 auth file when it creates its database. Its importer
# requires a refresh field, so supply an empty string to keep this access-only.
mkdir -p "$XDG_DATA_HOME/opencode"
if ! jq -ce '
  .openai
  | select(.type == "oauth" and (.access | type == "string" and length > 0))
  | {openai: (. + {refresh: ""})}
' <<< "$OPENCODE_AUTH_CONTENT" > "$XDG_DATA_HOME/opencode/auth.json"; then
  echo "::error::OPENCODE_ACCESS_JSON must contain an OpenAI OAuth access credential."
  exit 1
fi
unset OPENCODE_AUTH_CONTENT

report_opencode_failure() {
  local details
  # Only log fixed error categories and numeric HTTP status codes.
  details=$(jq -Rrs '
    [split("\n")[] | fromjson? | objects | select(.type == "error") | .error | objects]
    | last // {}
    | . as $error
    | ($error.type | if IN(
        "unknown", "provider.auth", "provider.rate-limit", "provider.quota",
        "provider.chatgpt-limit", "provider.chatgpt-workspace-limit",
        "provider.budget-limit", "provider.model-budget-limit", "provider.free-limit",
        "provider.go-limit", "provider.invalid-request", "provider.invalid-output",
        "provider.content-filter", "provider.internal", "provider.timeout",
        "provider.transport", "provider.no-route", "provider.unsupported-operation",
        "provider.unknown"
      ) then . else "unclassified" end) as $type
    | ([$error.status | numbers | select(. >= 100 and . <= 599 and . == floor)] | first) as $status
    | "type=\($type)" + (if $status == null then "" else " status=\($status)" end)
  ' "$sandbox/events.jsonl")
  printf '::error::OpenCode v2 review failed (%s).\n' "$details"
}

if ! "$opencode" --standalone run --archived --model "$REVIEW_MODEL#$REVIEW_EFFORT" \
    --format json "$REVIEW_PROMPT" </dev/null > "$sandbox/events.jsonl" 2>/dev/null; then
  report_opencode_failure
  exit 1
fi

# A session can produce prose before tool calls. Publish only the text from
# the final assistant step, and leave the prior round in place on failure.
if ! jq -ers '
  if any(.[]; .type == "error") then error("session failed") else . end
  | ([.[] | select(.type == "step_finish")] | last | .part.messageID) as $final
  | if $final == null then error("missing final step") else . end
  | [.[] | select(.type == "text" and .part.messageID == $final) | .part.text]
  | join("\n\n")
  | gsub("<!-- opencode-review-state[^>]*-->"; "")
  | sub("^\\s+"; "") | sub("\\s+$"; "")
  | if length == 0 then error("missing final answer") else . end
' "$sandbox/events.jsonl" > "$sandbox/review.txt" 2>/dev/null; then
  report_opencode_failure
  exit 1
fi
{
  printf "### OpenCode review\n\nModel: \`%s\` · Effort: %s\n\n" "$REVIEW_MODEL" "$REVIEW_EFFORT"
  cat "$sandbox/review.txt"
} > "$RUNNER_TEMP/opencode-review.txt"
