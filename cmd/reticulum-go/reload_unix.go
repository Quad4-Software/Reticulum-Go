// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !windows && !tinygo

package main

import (
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"git.quad4.io/reticulum/Reticulum-Go/internal/config"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
)

func watchReloadSignal(r *Reticulum, opts daemonOptions) {
	go func() {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		for range hup {
			if runtime.GOOS == "freebsd" && r.config != nil && r.config.EnableSandbox {
				debug.Log(debug.DebugInfo, "SIGHUP reload: re-exec under CapEnter sandbox")
				if err := r.StopDaemon(); err != nil {
					debug.Log(debug.DebugError, "SIGHUP re-exec: stop", "error", err)
					continue
				}
				if err := reexecDaemon(); err != nil {
					debug.Log(debug.DebugError, "SIGHUP re-exec failed", "error", err)
				}
				continue
			}
			path := r.config.ConfigPath
			if path == "" {
				p, err := config.GetConfigPath()
				if err != nil {
					debug.Log(debug.DebugError, "SIGHUP reload: config path", "error", err)
					continue
				}
				path = p
			}
			newCfg, err := config.LoadConfig(path)
			if err != nil {
				debug.Log(debug.DebugError, "SIGHUP reload: load config", "error", err)
				continue
			}
			if err := r.ReloadInterfaces(newCfg); err != nil {
				debug.Log(debug.DebugError, "ReloadInterfaces", "error", err)
			} else {
				r.config = newCfg
				applyDaemonLogging(newCfg, daemonOptions{DebugLevel: -1, JSONLogs: opts.JSONLogs})
				debug.Log(debug.DebugInfo, "Reloaded interfaces from config", "path", path)
			}
		}
	}()
}

// reexecDaemon replaces the current process with a fresh reticulum-go instance.
// Used on FreeBSD when CapEnter blocks in-process SIGHUP reload.
func reexecDaemon() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	argv := make([]string, len(os.Args))
	copy(argv, os.Args)
	argv[0] = exe
	// #nosec G204,G702 -- same binary and argv as this daemon, env unchanged, operator-initiated SIGHUP reload only
	return syscall.Exec(exe, argv, os.Environ())
}
