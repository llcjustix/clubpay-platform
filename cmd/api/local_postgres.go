package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"clubpay/internal/config"
)

type localDatabaseProcess interface {
	Stop() error
}

// embedded-postgres removes RuntimePath before extracting its archive on every
// Start. Reuse an initialized installation directly so ordinary boots preserve
// the installed binaries and only start the database process.
func installedPostgresRuntime(cfg config.Config) (string, bool, error) {
	version, err := os.ReadFile(filepath.Join(cfg.LocalDatabaseDataDir, "PG_VERSION"))
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read local PostgreSQL version: %w", err)
	}
	if strings.TrimSpace(string(version)) != "16" {
		return "", false, fmt.Errorf("existing local PostgreSQL data is not version 16; preserve it and migrate before starting")
	}
	if info, err := os.Stat(filepath.Join(cfg.LocalDatabaseDataDir, "global", "pg_control")); err != nil || !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("existing local PostgreSQL data has no readable control file; refusing to reinitialize it")
	}
	name := "pg_ctl"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(cfg.LocalDatabaseRuntimeDir, "bin", name)
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("installed local PostgreSQL control executable is unavailable")
	}
	return path, true, nil
}

type installedPostgresProcess struct {
	controlPath string
	dataPath    string
}

func startInstalledPostgres(controlPath, dataPath string, port int) (localDatabaseProcess, error) {
	p := &installedPostgresProcess{controlPath: controlPath, dataPath: dataPath}
	// PostgreSQL must keep its own log handle rather than inheriting the
	// Controller's redirected output pipe. Retain the current and previous run.
	logPath := filepath.Join(filepath.Dir(dataPath), "postgres-startup.log")
	if _, err := os.Stat(logPath); err == nil {
		if err := os.Remove(logPath + ".previous"); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("rotate local PostgreSQL startup log: %w", err)
		}
		if err := os.Rename(logPath, logPath+".previous"); err != nil {
			return nil, fmt.Errorf("preserve local PostgreSQL startup log: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect local PostgreSQL startup log: %w", err)
	}
	if err := p.run("start", "-l", logPath, "-o", "-p "+strconv.Itoa(port)); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *installedPostgresProcess) Stop() error {
	return p.run("stop")
}

func (p *installedPostgresProcess) run(action string, extra ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	args := append([]string{action, "-w", "-t", "90", "-D", p.dataPath}, extra...)
	cmd := exec.CommandContext(ctx, p.controlPath, args...)
	cmd.Dir = filepath.Dir(p.controlPath)
	// pg_ctl can pass inherited handles to the long-lived postgres process.
	// Keep its output on the default null handles so it cannot hold open the
	// Controller launcher's stdout/stderr pipes after the Controller exits.
	// The server's diagnostic output is preserved by the explicit -l argument.
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s installed local PostgreSQL: %w", action, err)
	}
	return nil
}
