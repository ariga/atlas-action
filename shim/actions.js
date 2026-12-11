// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

const childProcess = require("child_process");
const fs = require("fs");
const path = require("path");
const core = require("@actions/core");
const toolCache = require("@actions/tool-cache");

module.exports = async function run(action) {
  const binaryName = "atlas-action";
  // The bare name in local mode, found on the PATH; otherwise the path of the
  // downloaded file, so that no PATH lookup decides what runs.
  let bin = binaryName;
  // Check for local mode (for testing)
  if (process.env.ATLAS_ACTION_LOCAL === "1") {
    // In the local mode, the atlas-action binary is expected to be in the PATH
    core.info("Running in local mode");
  } else {
    // Download the binary if not in local mode
    const version = process.env.GITHUB_ACTION_REF || "master";
    const isCommitSHA = /^[0-9a-f]{40}$/i.test(version);
    if (!isCommitSHA && !version.startsWith("v") && version !== "master") {
      throw new Error(
        `Invalid version: ${version}. ` +
          `If you are pinning by commit SHA, please use the full 40-character hash. ` +
          `Alternatively, add a step to build the binary using ariga/atlas-action/setup.`
      );
    }
    core.info(`Using version ${version}`);
    // Later steps of the job reuse the binary from RUNNER_TEMP, which the runner
    // empties at the start and end of each job.
    const binDir = path.join(
      process.env.RUNNER_TEMP,
      `${binaryName}-${process.env.GITHUB_RUN_ID}-${process.env.GITHUB_RUN_ATTEMPT}-${version}`
    );
    bin = path.join(binDir, binaryName);
    if (fs.existsSync(bin)) {
      core.debug(`Using downloaded binary: ${bin}`);
    } else {
      const primaryUrl = `https://atlasbinaries.com/atlas-action/atlas-action-${version}`;
      const fallbackUrl = `https://release.ariga.io/atlas-action/atlas-action-${version}`;
      // Download to a new file in RUNNER_TEMP and rename it, so a step that is
      // cancelled mid-download leaves no partial binary for the next one.
      let tmp;
      core.info(`Downloading atlas-action binary: ${primaryUrl}`);
      try {
        tmp = await toolCache.downloadTool(primaryUrl);
      } catch (err) {
        core.warning(`Primary server failed (${err.message}), falling back to release.ariga.io`);
        core.info(`Downloading atlas-action binary: ${fallbackUrl}`);
        try {
          tmp = await toolCache.downloadTool(fallbackUrl);
        } catch (err2) {
          throw new Error(
            `Failed to download atlas-action binary from all sources.\n` +
              `If you are pinning the action by commit SHA, the binary for this commit may not be available.\n` +
              `To fix this, add a setup step before running atlas-action:\n\n` +
              `  - uses: ariga/atlas-action/setup@${version}\n\n` +
              `This will build the atlas-action binary directly in your CI environment.`
          );
        }
      }
      fs.chmodSync(tmp, "755");
      fs.mkdirSync(binDir, { recursive: true });
      fs.renameSync(tmp, bin);
    }
    core.addPath(binDir);
  }
  const child = childProcess.spawn(bin, ["--action", action], {
    stdio: "inherit"
  });
  // On cancellation, the runner signals only this process. Pass the signal on,
  // so atlas-action can stop atlas and report before it exits. Listening also
  // keeps node from exiting on the signal before atlas-action does.
  process.on("SIGINT", () => child.kill("SIGINT"));
  process.on("SIGTERM", () => child.kill("SIGTERM"));
  const { status, error } = await new Promise(resolve => {
    child.on("error", error => resolve({ status: null, error }));
    child.on("close", status => resolve({ status }));
  });
  if (status !== 0 || error) {
    core.error(error);
    core.setFailed(`The process exited with code ${status}`);
    // Always exit with an error code to fail the action
    process.exit(status || 1);
  }
};
