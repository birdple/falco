#!/usr/bin/env bash
#
# Re-runs the failed jobs of a release run when every job that did not pass was
# cancelled before any runner ever picked it up.
#
# GitHub's hosted macOS arm64 pool runs short: a job that finds no machine is
# cancelled after about 15 minutes with the annotation "The job was not
# acquired by Runner of type hosted even after multiple attempts". Nothing in
# falco ran, so retrying is safe — but a job that actually ran and failed, or
# was cancelled by concurrency or by a person, must stay red.
#
# Usage: scripts/retry-unacquired.sh <run-id> <attempt> [--dry-run]
set -euo pipefail

if [ "$#" -lt 2 ]; then
  echo "usage: $0 <run-id> <attempt> [--dry-run]" >&2
  exit 2
fi

RUN_ID="$1"
ATTEMPT="$2"
DRY_RUN=0
if [ "${3:-}" = "--dry-run" ]; then
  DRY_RUN=1
fi

: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
: "${GH_TOKEN:?GH_TOKEN is required}"

# Six attempts span roughly an hour and a half of macOS queue (each unacquired
# job is cancelled after ~15 minutes).
MAX_ATTEMPTS="${MAX_ATTEMPTS:-6}"
API="repos/${GITHUB_REPOSITORY}/actions/runs/${RUN_ID}"

if [ "$ATTEMPT" -ge "$MAX_ATTEMPTS" ]; then
  echo "attempt ${ATTEMPT} reached the limit of ${MAX_ATTEMPTS}; leaving the run as it is"
  exit 0
fi

run="$(gh api "$API")"
status="$(jq -r '.status' <<<"$run")"
current="$(jq -r '.run_attempt' <<<"$run")"
if [ "$status" != "completed" ] || [ "$current" != "$ATTEMPT" ]; then
  echo "run ${RUN_ID} is at attempt ${current} (${status}), not the finished attempt ${ATTEMPT}; leaving it alone"
  exit 0
fi

jobs="$(gh api --paginate "${API}/attempts/${ATTEMPT}/jobs" | jq -s '[.[].jobs[]]')"

# Skipped jobs are dependants of a failed job (Publish waits for the binaries)
# and GitHub re-runs them along with it, so they are not failures of their own.
failed="$(jq -c '.[] | select(.conclusion != "success" and .conclusion != "skipped")' <<<"$jobs")"
if [ -z "$failed" ]; then
  echo "run ${RUN_ID} has no failed jobs; nothing to retry"
  exit 0
fi

while IFS= read -r job; do
  id="$(jq -r '.id' <<<"$job")"
  name="$(jq -r '.name' <<<"$job")"
  conclusion="$(jq -r '.conclusion' <<<"$job")"
  runner_id="$(jq -r '.runner_id // 0' <<<"$job")"
  steps="$(jq -r '.steps | length' <<<"$job")"

  # The signature is narrow on purpose: cancelled before being acquired, no
  # runner and not a single step. Anything else is a real result and stays red.
  if [ "$conclusion" != "cancelled" ] || [ "$runner_id" != "0" ] || [ "$steps" != "0" ]; then
    echo "job ${name} (${conclusion}, runner ${runner_id}, ${steps} steps) ran or was cancelled for another reason; leaving the run red"
    exit 0
  fi

  # The annotation is the only thing that separates an unacquired cancellation
  # from a newer push or a person cancelling a queued job.
  if ! gh api --paginate "repos/${GITHUB_REPOSITORY}/check-runs/${id}/annotations" |
    jq -se 'any(.[][]; ((.message // "") | contains("not acquired by Runner of type hosted")))' >/dev/null; then
    echo "job ${name} was cancelled without the unacquired-runner annotation; leaving the run red"
    exit 0
  fi
done <<<"$failed"

if [ "$DRY_RUN" -eq 1 ]; then
  echo "run ${RUN_ID}: every failed job was cancelled without a runner; a retry would be requested"
  exit 0
fi

gh api -X POST "${API}/rerun-failed-jobs"
echo "run ${RUN_ID}: failed jobs cancelled without a runner; requested a rerun"
