#!/usr/bin/env bash
# Run e2e.yaml in Azure Pipelines and report the result of every step that used
# the extension. Fails if the build failed, or if it ran another version of the
# extension than the expected one.
#
# Required:
#   AZURE_ORG_URL      e.g. https://dev.azure.com/my-org
#   AZURE_PROJECT      project of the pipeline
#   AZURE_PIPELINE_ID  ID of the pipeline created from e2e.yaml
#   AZURE_TOKEN        Microsoft Entra token, or AZURE_PAT with a personal access
#                      token that has the "Build (read & execute)" scope
# Optional:
#   TASK               AtlasActionDevPrivate (default) or AtlasAction
#   SETUP              how the pipeline installs Atlas: task (default), the setup
#                      action of the extension, or script, for versions without it
#   EXPECTED_VERSION   version the extension must have, e.g. 1.19.3. Without it,
#                      the version that ran is only reported.
#   BRANCH             branch to run the pipeline from (default: the pipeline's
#                      default branch)
#   TIMEOUT            seconds to wait for the build (default: 900)
#   POLL_INTERVAL      seconds between two status checks (default: 10)
set -euo pipefail

: "${AZURE_ORG_URL:?}" "${AZURE_PROJECT:?}" "${AZURE_PIPELINE_ID:?}"
TASK="${TASK:-AtlasActionDevPrivate}"
SETUP="${SETUP:-task}"
TIMEOUT="${TIMEOUT:-900}"
POLL_INTERVAL="${POLL_INTERVAL:-10}"
EXPECTED_VERSION="${EXPECTED_VERSION:-}"
EXPECTED_VERSION="${EXPECTED_VERSION#v}"
BUILDS="${AZURE_ORG_URL%/}/${AZURE_PROJECT}/_apis/build/builds"

die() {
  echo "error: $*" >&2
  exit 1
}

if [ -n "${AZURE_TOKEN:-}" ]; then
  auth="header = \"Authorization: Bearer $AZURE_TOKEN\""
elif [ -n "${AZURE_PAT:-}" ]; then
  auth="user = \":$AZURE_PAT\""
else
  die "set AZURE_TOKEN or AZURE_PAT"
fi

# The credentials go through a config file, to keep them out of the process list.
api() {
  curl -sS --max-time 60 -K <(printf '%s\n' "$auth") "$@"
}

body="$(jq -n --argjson id "$AZURE_PIPELINE_ID" --arg branch "${BRANCH:-}" --arg task "$TASK" --arg setup "$SETUP" \
  '{definition: {id: $id}, templateParameters: {task: $task, setup: $setup}}
  + if $branch == "" then {} else {sourceBranch: "refs/heads/\($branch)"} end')"
build="$(api --fail-with-body -H 'Content-Type: application/json' -d "$body" "$BUILDS?api-version=7.1")" ||
  die "cannot start the pipeline: $build"
# Azure DevOps answers a rejected token with a sign-in page and a 2xx status.
id="$(jq -er .id <<< "$build" 2> /dev/null)" ||
  die "unexpected response when starting the pipeline, check the token"
echo "Started build $id: ${AZURE_ORG_URL%/}/${AZURE_PROJECT}/_build/results?buildId=$id"

deadline=$((SECONDS + TIMEOUT))
until [ "$(jq -r .status <<< "$build")" = completed ]; do
  [ "$SECONDS" -lt "$deadline" ] || die "build $id did not complete in $TIMEOUT seconds"
  sleep "$POLL_INTERVAL"
  build="$(api --fail --retry 3 "$BUILDS/$id?api-version=7.1")" || die "cannot read build $id"
done
result="$(jq -r .result <<< "$build")"

timeline="$(api --fail --retry 3 "$BUILDS/$id/timeline?api-version=7.1")" ||
  die "cannot read the timeline of build $id"
steps="$(jq --arg task "$TASK" '[.records[] | select(.task.name == $task)] | sort_by(.order)' <<< "$timeline")"
report="$(jq -r --arg title "$TASK: build $id $result" '
  "### \($title)\n\n| Step | Result | Version | Log |\n|---|---|---|---|",
  (.[] | "| \(.name) | \(.result) | \(.task.version) | \(.log.url // "-") |")' <<< "$steps")"
echo "$report"
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  echo "$report" >> "$GITHUB_STEP_SUMMARY"
fi

# The pipeline has a step that must fail, so a good build is partiallySucceeded.
# The pipeline itself verifies that the step failed.
case "$result" in
  succeeded | partiallySucceeded) ;;
  *)
    jq -r '.records[] | select(.result == "failed") | .name as $n | .issues[]? | "\($n): \(.message)"' <<< "$timeline" >&2
    die "build $id $result"
    ;;
esac
jq -e 'length > 0' <<< "$steps" > /dev/null || die "build $id did not run $TASK"
if [ -n "$EXPECTED_VERSION" ]; then
  jq -e --arg v "$EXPECTED_VERSION" 'all(.task.version == $v)' <<< "$steps" > /dev/null ||
    die "build $id ran another version of $TASK than $EXPECTED_VERSION, the organization may not have the update yet"
fi
