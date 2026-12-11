// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"ariga.io/atlas-action/internal/cmdapi"
)

var (
	// version holds atlas-action version. When built with cloud packages should be set by build flag, e.g.
	// "-X 'main.version=v0.1.2'"
	version string = "v0.0.0"
	// commit holds the git commit hash. When built with cloud packages should be set by build flag, e.g.
	// "-X 'main.commit=abcdef1234'"
	commit string = "dev"
)

func main() {
	// Cancel the context on the first SIGINT or SIGTERM: atlasexec then asks the running
	// atlas command to stop, and the action reports what it did. Further signals are
	// ignored; stopping a process that does not exit is left to the platform.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cmdapi.Main(ctx, version, commit)
	stop()
	os.Exit(code)
}
