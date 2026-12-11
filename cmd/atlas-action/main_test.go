// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// envSignalTest makes the test binary act as atlas-action (when started with
// --action) or as a fake atlas CLI (otherwise), so the test runs the real main.
const envSignalTest = "ATLAS_ACTION_TEST_SIGNAL_LOG"

func TestMain(m *testing.M) {
	if log := os.Getenv(envSignalTest); log != "" {
		if len(os.Args) > 1 && os.Args[1] == "--action" {
			main()
			return
		}
		fakeAtlas(log)
		return
	}
	os.Exit(m.Run())
}

// fakeAtlas logs its pid and every signal it gets. Like atlas, it stops on the
// first signal; without one, it runs longer than the test waits.
func fakeAtlas(log string) {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("atlas version v1.4.2-test")
		return
	}
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(3)
	}
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	fmt.Fprintf(f, "start %d\n", os.Getpid())
	select {
	case s := <-sigs:
		fmt.Fprintf(f, "signal %s\n", s)
	case <-time.After(time.Minute):
		fmt.Fprintln(f, "done")
		os.Exit(0)
	}
	// Clean up, and record any duplicate signal that arrives meanwhile.
	for end := time.After(300 * time.Millisecond); ; {
		select {
		case s := <-sigs:
			fmt.Fprintf(f, "signal %s\n", s)
		case <-end:
			os.Exit(1)
		}
	}
}

// TestSignalForwarding checks that atlas-action, asked to stop with SIGINT (sent
// by the GitHub Actions shim) or SIGTERM, asks atlas to stop with SIGTERM, waits
// for it to exit, and exits by itself. When the request is not forwarded, atlas
// is left running without its parent.
func TestSignalForwarding(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			testSignalForwarding(t, sig)
		})
	}
}

func testSignalForwarding(t *testing.T, sig syscall.Signal) {
	exe, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	logFile := filepath.Join(dir, "atlas.log")
	out, err := os.Create(filepath.Join(dir, "out.txt"))
	require.NoError(t, err)
	defer out.Close()
	cmd := exec.Command(exe, "--action", "migrate/apply")
	cmd.Dir = dir
	// Files, not pipes: an orphaned atlas would hold a pipe open and block Wait.
	cmd.Stdout, cmd.Stderr = out, out
	// Do not inherit the environment, as it may be a real GitHub Actions job.
	cmd.Env = []string{
		envSignalTest + "=" + logFile,
		"PATH=/usr/bin:/bin",
		"HOME=" + dir,
		"TMPDIR=" + dir,
		"ATLAS_PATH=" + exe,
		"ATLAS_NO_UPDATE_NOTIFIER=1",
		"GITHUB_ACTIONS=true",
		"GITHUB_API_URL=http://127.0.0.1:9",
		"GITHUB_EVENT_NAME=push",
		"GITHUB_OUTPUT=" + filepath.Join(dir, "output.txt"),
		"GITHUB_STEP_SUMMARY=" + filepath.Join(dir, "summary.md"),
		"GITHUB_REPOSITORY=acme/app",
		"GITHUB_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"GITHUB_REF=refs/heads/main",
		"INPUT_URL=sqlite://" + filepath.Join(dir, "db.sqlite"),
		"INPUT_DIR=file://migrations",
	}
	require.NoError(t, cmd.Start())
	var atlasPid int
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		if atlasPid > 0 {
			_ = syscall.Kill(atlasPid, syscall.SIGKILL)
		}
	})
	readLog := func() []string {
		b, _ := os.ReadFile(logFile)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	require.Eventually(t, func() bool {
		pid, ok := strings.CutPrefix(readLog()[0], "start ")
		atlasPid, _ = strconv.Atoi(pid)
		return ok
	}, 30*time.Second, 50*time.Millisecond, "atlas was not started")
	require.NoError(t, cmd.Process.Signal(sig))
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("atlas-action did not exit after %s", sig)
	}
	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr), "unexpected error: %v", err)
	require.Equal(t, 1, exitErr.ExitCode(), "atlas-action should exit by itself, not die of the signal: %v", err)
	require.Equal(t, []string{fmt.Sprintf("start %d", atlasPid), "signal terminated"}, readLog(), "atlas should get exactly one SIGTERM")
	require.ErrorIs(t, syscall.Kill(atlasPid, 0), syscall.ESRCH, "atlas is still running")
}
