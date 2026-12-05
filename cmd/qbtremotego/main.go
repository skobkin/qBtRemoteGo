package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"fyne.io/fyne/v2"
	fyneapp "fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/dialog"

	appcore "github.com/skobkin/qbtremotego/internal/app"
	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/logging"
	"github.com/skobkin/qbtremotego/internal/platform"
	"github.com/skobkin/qbtremotego/internal/ui"
)

const alreadyRunningMessage = "qBtRemoteGo is already running for this user.\nClose the existing instance before starting another copy."

func main() {
	// Resolved before anything can replace the binary: after an update the
	// running file is no longer the one installed under its name.
	executable, resolveErr := resolveExecutable()

	restart, err := run(executable, resolveErr)
	if err != nil {
		slog.Error("run app", "error", err)
		os.Exit(1)
	}
	// run has released the single-instance lock, so the new process can take it.
	if restart {
		if err := relaunch(executable, (*exec.Cmd).Start); err != nil {
			reportRestartFailure(err)
			os.Exit(1)
		}
	}
}

// reportRestartFailure logs err after run has closed the log file, reopening
// it: a windowed build has no console to show the error on.
func reportRestartFailure(err error) {
	if log, logErr := initBootstrapLogger(); logErr == nil {
		defer func() {
			_ = log.Close()
		}()
	}
	slog.Error("restart after update", "error", err)
}

func resolveExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}

	return filepath.EvalSymlinks(path)
}

// relaunch starts executable without waiting for it. The startup arguments are
// not repeated: they would add the same torrents again.
func relaunch(executable string, start func(*exec.Cmd) error) error {
	cmd := exec.Command(executable) // #nosec G204 -- restarting this very program
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := start(cmd); err != nil {
		return fmt.Errorf("start %s: %w", executable, err)
	}

	return nil
}

func run(executable string, resolveErr error) (restart bool, err error) {
	bootstrapLog, err := initBootstrapLogger()
	if err != nil {
		return false, err
	}
	defer func() {
		_ = bootstrapLog.Close()
	}()
	// Reported only now, so that it reaches the log file.
	if resolveErr != nil {
		slog.Warn("resolve executable path; restart after an update is unavailable", "error", resolveErr)
	}

	initialInvocation := appcore.ParseInvocationArgs(os.Args[1:])
	if !initialInvocation.Empty() {
		slog.Info(
			"parsed startup invocation",
			"magnet_links", initialInvocation.MagnetLinks,
			"torrent_files", initialInvocation.TorrentFiles,
		)
	}

	slog.Info("acquiring single-instance lock", "app_id", appcore.ID)
	instanceLock, err := platform.AcquireInstanceLock(appcore.ID)
	if err != nil {
		if errors.Is(err, platform.ErrInstanceAlreadyRunning) {
			slog.Warn("single-instance lock contention: another app instance is already running", "app_id", appcore.ID)
			if !initialInvocation.Empty() {
				if err := platform.ForwardActivation(appcore.ID, os.Args[1:]); err != nil {
					showActivationFailureDialog(err)

					return false, fmt.Errorf("forward activation: %w", err)
				}

				return false, nil
			}
			showAlreadyRunningDialog(alreadyRunningMessage)

			return false, fmt.Errorf("acquire instance lock: %w", err)
		}
		if errors.Is(err, platform.ErrInstanceLockUnsupported) {
			slog.Warn("single-instance lock is not supported on this platform; continuing without lock", "error", err)
		} else {
			return false, fmt.Errorf("acquire instance lock: %w", err)
		}
	} else {
		slog.Info("single-instance lock acquired", "app_id", appcore.ID)
		defer func() {
			if err := instanceLock.Release(); err != nil {
				slog.Warn("release instance lock", "error", err)
			}
		}()
	}

	activations := make(chan appcore.InvocationBatch, 8)
	activationServer, err := platform.StartActivationServer(appcore.ID, slog.Default(), func(args []string) {
		batch := appcore.ParseInvocationArgs(args)
		if batch.Empty() {
			slog.Info("ignoring empty activation request", "args", args)
			return
		}
		slog.Info("queueing forwarded activation", "magnet_links", batch.MagnetLinks, "torrent_files", batch.TorrentFiles)
		activations <- batch
	})
	if err != nil {
		return false, fmt.Errorf("start activation server: %w", err)
	}
	defer func() {
		if err := activationServer.Close(); err != nil {
			slog.Warn("close activation server", "error", err)
		}
	}()

	restart, err = ui.Run(executable, initialInvocation, activations)
	if err != nil {
		return false, fmt.Errorf("run ui: %w", err)
	}

	return restart, nil
}

// initBootstrapLogger configures the global slog logger as early as possible
// so that pre-init logs (single-instance lock, activation server) flow through
// the user-configured handler. The returned manager is later re-configured in
// ui.Run for any settings saved during the session. See #13.
//
// If the log file cannot be opened (e.g. read-only config dir), the function
// falls back to stdout-only logging and does not abort startup.
func initBootstrapLogger() (*logging.Manager, error) {
	paths, err := appcore.ResolvePaths()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(paths.ConfigFile)
	if err != nil {
		return nil, err
	}

	manager, err := logging.New(cfg.Logging)
	if err != nil {
		return nil, err
	}
	if err := manager.Configure(cfg.Logging, paths.LogFile); err != nil {
		if _, lerr := logging.New(cfg.Logging); lerr != nil {
			return nil, fmt.Errorf("configure logger: %w (fallback: %w)", err, lerr)
		}
	}

	return manager, nil
}

func showActivationFailureDialog(err error) {
	message := fmt.Sprintf("qBtRemoteGo is already running, but the handler request could not be delivered.\n\n%v", err)
	_, _ = fmt.Fprintln(os.Stderr, message)

	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Warn("show activation failure dialog", "error", recovered)
		}
	}()

	fyApp := fyneapp.New()
	ui.DeclareFyneDoMigration(fyApp)
	window := fyApp.NewWindow(appcore.Name)
	window.Resize(fyne.NewSize(520, 200))

	var quitOnce sync.Once
	quit := func() {
		quitOnce.Do(func() {
			fyApp.Quit()
		})
	}

	info := dialog.NewError(err, window)
	info.SetOnClosed(quit)
	window.SetCloseIntercept(quit)
	window.Show()
	info.Show()
	fyApp.Run()
}

func showAlreadyRunningDialog(message string) {
	_, _ = fmt.Fprintln(os.Stderr, message)

	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Warn("show already-running dialog", "error", recovered)
		}
	}()

	fyApp := fyneapp.New()
	ui.DeclareFyneDoMigration(fyApp)
	window := fyApp.NewWindow(appcore.Name)
	window.Resize(fyne.NewSize(500, 160))

	var quitOnce sync.Once
	quit := func() {
		quitOnce.Do(func() {
			fyApp.Quit()
		})
	}

	info := dialog.NewInformation(appcore.Name+" is already running", message, window)
	info.SetOnClosed(quit)
	window.SetCloseIntercept(quit)
	window.Show()
	info.Show()
	fyApp.Run()
}
