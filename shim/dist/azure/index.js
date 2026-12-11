/******/ (() => { // webpackBootstrap
/******/ 	var __webpack_modules__ = ({

/***/ 317:
/***/ ((module) => {

"use strict";
module.exports = require("child_process");

/***/ }),

/***/ 896:
/***/ ((module) => {

"use strict";
module.exports = require("fs");

/***/ }),

/***/ 857:
/***/ ((module) => {

"use strict";
module.exports = require("os");

/***/ }),

/***/ 928:
/***/ ((module) => {

"use strict";
module.exports = require("path");

/***/ })

/******/ 	});
/************************************************************************/
/******/ 	// The module cache
/******/ 	var __webpack_module_cache__ = {};
/******/ 	
/******/ 	// The require function
/******/ 	function __nccwpck_require__(moduleId) {
/******/ 		// Check if module is in cache
/******/ 		var cachedModule = __webpack_module_cache__[moduleId];
/******/ 		if (cachedModule !== undefined) {
/******/ 			return cachedModule.exports;
/******/ 		}
/******/ 		// Create a new module (and put it into the cache)
/******/ 		var module = __webpack_module_cache__[moduleId] = {
/******/ 			// no module.id needed
/******/ 			// no module.loaded needed
/******/ 			exports: {}
/******/ 		};
/******/ 	
/******/ 		// Execute the module function
/******/ 		var threw = true;
/******/ 		try {
/******/ 			__webpack_modules__[moduleId](module, module.exports, __nccwpck_require__);
/******/ 			threw = false;
/******/ 		} finally {
/******/ 			if(threw) delete __webpack_module_cache__[moduleId];
/******/ 		}
/******/ 	
/******/ 		// Return the exports of the module
/******/ 		return module.exports;
/******/ 	}
/******/ 	
/************************************************************************/
/******/ 	/* webpack/runtime/compat */
/******/ 	
/******/ 	if (typeof __nccwpck_require__ !== 'undefined') __nccwpck_require__.ab = __dirname + "/";
/******/ 	
/************************************************************************/
var __webpack_exports__ = {};
// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

const childProcess = __nccwpck_require__(317);
const fs = __nccwpck_require__(896);
const os = __nccwpck_require__(857);
const path = __nccwpck_require__(928);

// The action input uses spaces (e.g., "schema plan approve") instead of slashes
// due to limitations in Azure DevOps task.json's visibleRule field,
// which does not handle '/' or quoted strings well.
//
// We convert the space-separated action string to the slash-separated
// format expected by the atlas-action binary (e.g., "schema/plan/approve").
const action = (process.env.INPUT_ACTION || "").trim().replaceAll(" ", "/").toLowerCase();
if (!action) {
  throw new Error("Missing required input: action.");
}

if (action === "setup") {
  const token = process.env.INPUT_CLOUD_TOKEN;
  const baseVersion = process.env.INPUT_ATLAS_VERSION || "latest";
  const flavor = (process.env.INPUT_FLAVOR || "").trim();
  // Mirror setup-atlas behavior: prepend "extended-" when a flavor is specified.
  const version = flavor ? `${flavor}-${baseVersion}` : baseVersion;

  // Azure Pipelines Cache@2 can only cache paths inside Pipeline.Workspace.
  // ~/.atlas lives outside it, so we mirror it into a workspace-relative
  // directory that Cache@2 manages, and copy back here on every run.
  const pipelineWorkspace = process.env.PIPELINE_WORKSPACE || process.env.AGENT_BUILDDIRECTORY;
  if (!pipelineWorkspace) {
    console.error("##[error]PIPELINE_WORKSPACE is not set. Is this running on an Azure Pipelines agent?");
    process.exit(1);
  }
  const cacheDir = path.join(pipelineWorkspace, ".atlas");
  const homeAtlas = path.join(os.homedir(), ".atlas");

  // Restore cached grant from workspace into ~/.atlas (populated by Cache@2 before this step)
  fs.mkdirSync(homeAtlas, { recursive: true });
  if (fs.existsSync(cacheDir)) {
    childProcess.spawnSync("cp", ["-a", cacheDir + "/.", homeAtlas + "/"], { stdio: "inherit" });
  }

  // Install Atlas CLI into a workspace directory, so a Cache@2 step
  // with path: $(Pipeline.Workspace)/.atlas-bin can persist the binary.
  const binDir = path.join(pipelineWorkspace, ".atlas-bin");
  fs.mkdirSync(binDir, { recursive: true });
  console.log(`##[section]Installing Atlas CLI (version: ${version})`);
  const install = childProcess.spawnSync(
    "sh",
    [
      "-c",
      `curl -sSf https://atlasgo.sh | ATLAS_VERSION="${version}" CI=true sh -s -- -o "${path.join(binDir, "atlas")}"`
    ],
    { stdio: "inherit" }
  );
  if (install.status !== 0) {
    console.error("##[error]Failed to install Atlas CLI.");
    process.exit(install.status || 1);
  }
  process.env.PATH = `${binDir}${path.delimiter}${process.env.PATH}`;
  process.stdout.write(`##vso[task.prependpath]${binDir}\n`);

  // Fetch/refresh the offline grant
  if (token) {
    console.log("##[section]Authenticating to Atlas Cloud (grant-only)");
    const login = childProcess.spawnSync("atlas", ["login", "--token", token, "--grant-only"], { stdio: "inherit" });
    if (login.status !== 0) {
      console.error("##[error]Atlas login failed.");
      process.exit(login.status || 1);
    }
    // Expose the token for subsequent AtlasAction steps in the same job
    process.stdout.write(`##vso[task.setvariable variable=ATLAS_TOKEN;issecret=true;]${token}\n`);
  }
  process.exit(0);
}

const bin = path.join(__dirname, "atlas-action");
try {
  // Only change permission if execute is not set
  const stat = fs.statSync(bin);
  if ((stat.mode & 0o111) === 0) {
    fs.chmodSync(bin, stat.mode | 0o111);
  }
} catch (err) {
  console.error("##[error]OS currently is not supported.");
  process.exit(1);
}
const child = childProcess.spawn(bin, ["--action", action], {
  stdio: "inherit"
});
// On cancellation, the agent signals only this process. Pass the signal on,
// so atlas-action can stop atlas and report before it exits. Listening also
// keeps node from exiting on the signal before atlas-action does.
process.on("SIGINT", () => child.kill("SIGINT"));
process.on("SIGTERM", () => child.kill("SIGTERM"));
const done = (status, error) => {
  if (status !== 0 || error) {
    if (error) {
      console.log("##[error]" + error);
    }
    // Always exit with an error code to fail the action
    process.exit(status || 1);
  }
};
child.on("error", error => done(null, error));
child.on("close", status => done(status));

module.exports = __webpack_exports__;
/******/ })()
;