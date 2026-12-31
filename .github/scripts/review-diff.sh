#!/usr/bin/env bash
# Writes the diffs an automated PR review reads into .review-scope/:
#
#   review.diff   what this round may report on: the commits since DIFF_BASE, or
#                 the whole pull request on a first or forced round
#   pr.diff       the whole pull request, for context (incremental rounds only)
#
# GitHub renders diffs through the API, but refuses ones that touch more than 300
# files (HTTP 406, too_large). Those are built from git in the checkout
# instead. The API stays the default because its output is what the PR page shows.
#
# Run from the root of the pull request checkout.
#
# Environment:
#   GH_TOKEN, GITHUB_REPOSITORY   provided by Actions
#   PR_NUMBER     pull request to review
#   HEAD_SHA      current head of the pull request
#   BASE_REF      branch the pull request targets
#   DIFF_BASE     last reviewed commit, or empty for a full review
set -euo pipefail

# The checked-out PR branch may predate the .gitignore entry for this directory,
# and the review actions commit and push whatever they find in the working tree
# when a run ends. Exclude it per-checkout so the scratch diffs can never be
# committed onto the branch.
mkdir -p .git/info .review-scope
echo '/.review-scope/' >>.git/info/exclude

# The checkout may not persist its credentials. Hand the token to these fetches only, so nothing outlives this step.
git_fetch() {
  git -c credential.helper= \
    -c credential.helper='!f() { echo username=x-access-token; echo "password=$GH_TOKEN"; }; f' \
    fetch --quiet --no-tags "$@"
}

# Builds the diff from git: base...head, as GitHub's three-dot compare does.
# actions/checkout fetches only a few commits, so deepen until the merge base is
# present.
git_diff() {
  local out=$1 base_spec=$2 name=$3
  local base=refs/review-scope/$name/base head=refs/review-scope/$name/head
  local refspecs=("+$base_spec:$base" "+$HEAD_SHA:$head")

  git_fetch --depth=100 origin "${refspecs[@]}"
  local deepen
  for deepen in 400 1600; do
    git merge-base "$base" "$head" >/dev/null && break
    git_fetch --deepen="$deepen" origin "${refspecs[@]}"
  done
  if ! git merge-base "$base" "$head" >/dev/null &&
    [ "$(git rev-parse --is-shallow-repository)" = true ]; then
    git_fetch --unshallow origin "${refspecs[@]}"
  fi

  git diff --no-color --no-ext-diff "$base...$head" >"$out"
}

# Writes the API's diff to $1. Returns 2 when GitHub refuses it as too large.
api_diff() {
  local out=$1 err
  shift
  err=$(mktemp)
  if "$@" >"$out" 2>"$err"; then
    return 0
  fi
  cat "$err" >&2
  if grep -Eq 'HTTP 406|too_large' "$err"; then
    return 2
  fi
  return 1
}

# Writes base...HEAD_SHA to $1. $2 is a commit, or empty for the whole PR.
write_diff() {
  local out=$1 base=$2 name=$3 rc=0
  if [ -n "$base" ]; then
    api_diff "$out" gh api "repos/$GITHUB_REPOSITORY/compare/$base...$HEAD_SHA" \
      -H "Accept: application/vnd.github.v3.diff" || rc=$?
  else
    api_diff "$out" gh pr diff "$PR_NUMBER" -R "$GITHUB_REPOSITORY" || rc=$?
  fi
  case $rc in
    0) ;;
    2)
      echo "::notice::GitHub refused the $name diff as too large -- building it from git."
      git_diff "$out" "${base:-refs/heads/$BASE_REF}" "$name"
      ;;
    *) exit "$rc" ;;
  esac
  echo "::notice::The $name diff is $(wc -l <"$out") lines."
}

write_diff .review-scope/review.diff "$DIFF_BASE" review
if [ -n "$DIFF_BASE" ]; then
  write_diff .review-scope/pr.diff "" pr
fi
