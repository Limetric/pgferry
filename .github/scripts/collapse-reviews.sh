#!/usr/bin/env bash
# Collapses the review comments a round superseded (PRIOR_REVIEW_IDS, from
# review-scope.sh), so the thread shows one live review. Only once this
# round's review is posted, which carries MARKER_LINE: a round whose review
# failed leaves the previous one readable.
set -euo pipefail

[ -n "${PRIOR_REVIEW_IDS:-}" ] || exit 0

bodies=$(gh api --paginate "repos/$GITHUB_REPOSITORY/issues/$PR_NUMBER/comments" \
  --jq '.[] | select(.user.type == "Bot") | .body')
# A here-string, not a pipe: grep -q stops reading at the first match, and
# with pipefail the writer's SIGPIPE would fail the check.
if ! grep -Fq -- "$MARKER_LINE" <<<"$bodies"; then
  echo "::notice::This round's review isn't posted; the previous one stays expanded."
  exit 0
fi

for node_id in $PRIOR_REVIEW_IDS; do
  gh api graphql -F id="$node_id" -f query='
    mutation($id: ID!) {
      minimizeComment(input: { subjectId: $id, classifier: OUTDATED }) {
        minimizedComment { isMinimized }
      }
    }' >/dev/null 2>&1 ||
    echo "::warning::Could not collapse previous review comment $node_id"
done
