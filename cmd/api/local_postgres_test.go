package main

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"clubpay/internal/config"
)

func TestInitializedDatabaseStartsWithoutReplacingRuntime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test control executable uses a POSIX shell")
	}
	root := t.TempDir()
	cfg := config.Config{
		LocalDatabaseDataDir:    filepath.Join(root, "data"),
		LocalDatabaseRuntimeDir: filepath.Join(root, "runtime"),
	}
	for _, dir := range []string{filepath.Join(cfg.LocalDatabaseDataDir, "global"), filepath.Join(cfg.LocalDatabaseRuntimeDir, "bin")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(cfg.LocalDatabaseDataDir, "PG_VERSION"):            "16\n",
		filepath.Join(cfg.LocalDatabaseDataDir, "global", "pg_control"):  "control-sentinel",
		filepath.Join(cfg.LocalDatabaseRuntimeDir, "installed-sentinel"): "keep-installed-runtime",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	argsFile := filepath.Join(root, "control-arguments")
	t.Setenv("CPB_PG_TEST_ARGS", argsFile)
	control := filepath.Join(cfg.LocalDatabaseRuntimeDir, "bin", "pg_ctl")
	if err := os.WriteFile(control, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$CPB_PG_TEST_ARGS\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	cfg.DatabaseURL = "postgres://test:test@" + address + "/clubpay"
	process, err := startEmbeddedDatabase(cfg)
	if err != nil || process == nil {
		t.Fatalf("start initialized database: process=%v err=%v", process, err)
	}
	if err := process.Stop(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(cfg.LocalDatabaseRuntimeDir, "installed-sentinel")); err != nil || string(got) != "keep-installed-runtime" {
		t.Fatalf("installed runtime was replaced: %q, %v", got, err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(args), "start\n-w\n-t\n90\n-D\n"+cfg.LocalDatabaseDataDir+"\n-l\n") || !strings.Contains(string(args), "\n-o\n-p ") || !strings.Contains(string(args), "\nstop\n-w\n-t\n90\n-D\n"+cfg.LocalDatabaseDataDir+"\n") {
		t.Fatalf("unexpected database lifecycle commands: %s", args)
	}
}

func TestInstalledDatabaseRejectsDifferentMajorVersion(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "PG_VERSION"), []byte("15\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, installed, err := installedPostgresRuntime(config.Config{LocalDatabaseDataDir: root})
	if err == nil || installed {
		t.Fatal("an existing database of another major version must be preserved")
	}
}

func TestPostgresControlDoesNotHoldControllerOutputPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test control executable uses a POSIX shell")
	}
	if os.Getenv("CPB_PG_PIPE_CHILD") == "1" {
		if _, err := startInstalledPostgres(os.Getenv("CPB_PG_TEST_CONTROL"), os.Getenv("CPB_PG_TEST_DATA"), 5432); err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	control := filepath.Join(root, "pg_ctl")
	// Model pg_ctl returning while postgres remains alive and inherits handles.
	if err := os.WriteFile(control, []byte("#!/bin/sh\nsleep 3 &\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPostgresControlDoesNotHoldControllerOutputPipe$")
	cmd.Env = append(os.Environ(), "CPB_PG_PIPE_CHILD=1", "CPB_PG_TEST_CONTROL="+control, "CPB_PG_TEST_DATA="+filepath.Join(root, "data"))
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Run(); err != nil {
		t.Fatalf("database child retained the Controller output pipe: %v\n%s", err, output.String())
	}
}
