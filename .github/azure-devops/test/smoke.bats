#!/usr/bin/env bats
# Smoke tests for a packaged Azure DevOps extension. They unpack the .vsix and
# run its scripts the way the Azure Pipelines agent does, without Azure.
#
#   VSIX=path/to/extension.vsix bats .github/azure-devops/test/smoke.bats
#
# Build the package first with make atlas-action azure-devops (needs go and
# tfx-cli). Requires atlas, jq, node and unzip.

bats_require_minimum_version 1.5.0

MIGRATIONS="$BATS_TEST_DIRNAME/../../../atlasaction/testdata/migrations"

setup_file() {
  : "${VSIX:?set VSIX to the path of the packaged extension}"
  export EXT="$BATS_FILE_TMPDIR/ext"
  unzip -q "$VSIX" -d "$EXT"
}

setup() {
  # Every test gets its own copy, as the shim changes the mode of the binary.
  TASK_DIR="$BATS_TEST_TMPDIR/task"
  cp -r "$EXT/action" "$TASK_DIR"
  chmod -x "$TASK_DIR/atlas-action"
  export HOME="$BATS_TEST_TMPDIR/home"
  WORKSPACE="$BATS_TEST_TMPDIR/workspace"
  mkdir -p "$HOME" "$WORKSPACE/s"
  cd "$WORKSPACE/s"
}

# Run a script of the task with only the variables of a pipeline job and the
# given NAME=value pairs.
run_task() {
  local script="$1"
  shift
  env -i PATH="$PATH" HOME="$HOME" \
    TF_BUILD=True \
    PIPELINE_WORKSPACE="$WORKSPACE" \
    BUILD_REPOSITORY_PROVIDER=TfsGit \
    BUILD_REPOSITORY_NAME=demo \
    BUILD_REPOSITORY_URI=https://example.invalid/demo \
    BUILD_SOURCEBRANCH=refs/heads/main \
    BUILD_SOURCEVERSION=0000000000000000000000000000000000000000 \
    "$@" node "$TASK_DIR/$script"
}

# Put a curl on the PATH that serves an installer for a fake atlas, so the setup
# action runs without network access. The fake login leaves a grant in ~/.atlas.
fake_installer() {
  mkdir -p "$BATS_TEST_TMPDIR/bin"
  cat > "$BATS_TEST_TMPDIR/bin/curl" << 'EOF'
#!/bin/sh
cat << 'INSTALLER'
echo "installer: version=$ATLAS_VERSION"
cat > "$2" << 'ATLAS'
#!/bin/sh
echo "fake atlas: $*"
echo grant > "$HOME/.atlas/grant"
ATLAS
chmod +x "$2"
INSTALLER
EOF
  chmod +x "$BATS_TEST_TMPDIR/bin/curl"
  export PATH="$BATS_TEST_TMPDIR/bin:$PATH"
}

@test "the extension and the task have the same version" {
  task="$(jq -r '.version | "\(.Major).\(.Minor).\(.Patch)"' "$EXT/action/task.json")"
  [ "$task" != "0.0.0" ]
  grep -q "<Identity [^>]*Version=\"$task\"" "$EXT/extension.vsixmanifest"
}

@test "only the release extension is public" {
  if grep -q '<Identity [^>]*Id="atlas-action"' "$EXT/extension.vsixmanifest"; then
    grep -q '<GalleryFlags>[^<]*Public' "$EXT/extension.vsixmanifest"
  else
    run ! grep -q '<GalleryFlags>[^<]*Public' "$EXT/extension.vsixmanifest"
  fi
}

@test "migrate apply succeeds and sets the outputs" {
  run run_task shim.js \
    INPUT_ACTION="migrate apply" INPUT_DIR="file://$MIGRATIONS" INPUT_URL="sqlite://smoke.db"
  echo "$output"
  [ "$status" -eq 0 ]
  [[ "$output" == *"variable=applied_count;]1"* ]]
  [ -s smoke.db ]
}

@test "migrate apply fails the task on an error" {
  run run_task shim.js \
    INPUT_ACTION="migrate apply" INPUT_DIR="file://missing" INPUT_URL="sqlite://smoke.db"
  echo "$output"
  [ "$status" -eq 1 ]
  [[ "$output" == *"##vso[task.issue"*"type=error"*"no such file or directory"* ]]
}

@test "a missing action fails the task" {
  run run_task shim.js
  echo "$output"
  [ "$status" -ne 0 ]
  [[ "$output" == *"Missing required input: action."* ]]
}

@test "setup installs atlas and the post-job script saves the grant" {
  fake_installer
  run run_task shim.js \
    INPUT_ACTION="setup" INPUT_ATLAS_VERSION="v1.2.3" INPUT_FLAVOR="extended" INPUT_CLOUD_TOKEN="secret"
  echo "$output"
  [ "$status" -eq 0 ]
  [[ "$output" == *"installer: version=extended-v1.2.3"* ]]
  [[ "$output" == *"##vso[task.prependpath]$WORKSPACE/.atlas-bin"* ]]
  [[ "$output" == *"fake atlas: login --token secret --grant-only"* ]]
  [ -x "$WORKSPACE/.atlas-bin/atlas" ]
  [ ! -e "$WORKSPACE/.atlas/grant" ]

  run run_task post-shim.js INPUT_ACTION="setup"
  echo "$output"
  [ "$status" -eq 0 ]
  [ -s "$WORKSPACE/.atlas/grant" ]
}

@test "the post-job script does nothing for other actions" {
  mkdir -p "$HOME/.atlas"
  run run_task post-shim.js INPUT_ACTION="migrate apply"
  echo "$output"
  [ "$status" -eq 0 ]
  [ ! -e "$WORKSPACE/.atlas" ]
}
