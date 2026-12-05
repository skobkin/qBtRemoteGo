package ui

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/dialog"

	updates "github.com/skobkin/go4updates"
	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"
)

const (
	// cleanupAttempts and cleanupRetryDelay cover a just-restarted
	// application: on Windows the previous process keeps the old executable
	// locked until it has exited.
	cleanupAttempts   = 5
	cleanupRetryDelay = 2 * time.Second
)

// installGuard lets one update run at a time, as several update dialogs can be
// open, and remembers that it is installing so the application does not quit
// halfway through replacing its executable.
type installGuard struct {
	fyneupdate.Updater

	running    atomic.Bool
	installing atomic.Bool
}

// Apply implements fyneupdate.Updater.
func (g *installGuard) Apply(
	ctx context.Context, result updates.Result, onProgress func(fyneupdate.Progress),
) (fyneupdate.Applied, error) {
	if !g.running.CompareAndSwap(false, true) {
		return fyneupdate.Applied{}, &fyneupdate.Error{
			Summary:   "Another update attempt is still running; try again in a moment",
			Retryable: true,
		}
	}
	defer g.running.Store(false)
	defer g.installing.Store(false)

	return g.Updater.Apply(ctx, result, func(p fyneupdate.Progress) {
		if p.Stage == fyneupdate.StageInstalling {
			g.installing.Store(true)
		}
		if onProgress != nil {
			onProgress(p)
		}
	})
}

// setupSelfUpdate builds the dialog's self-update options for this build.
// Failures leave the update action disabled and never stop startup.
func (a *application) setupSelfUpdate() {
	selfUpdate, cleanup, err := newSelfUpdate(a.executable)
	if err != nil {
		a.updatesLogger().Warn("set up self-update", "error", err)
	}
	if selfUpdate.Updater != nil {
		a.installGuard = &installGuard{Updater: selfUpdate.Updater}
		selfUpdate.Updater = a.installGuard
		selfUpdate.OnApplied = func(applied fyneupdate.Applied, err error) {
			logUpdateOutcome(a.updatesLogger(), applied, err)
		}
		if a.executable != "" {
			selfUpdate.Restart = a.requestRestart
		}
	}
	a.selfUpdate = selfUpdate
	a.cleanupSelfUpdate = cleanup
}

// updatesLogger is safe to call from any goroutine, unlike a.logger, which a
// settings save replaces on the UI thread.
func (a *application) updatesLogger() *slog.Logger {
	return a.logManager.Logger("updates")
}

// finishStartup retires the version replaced by an earlier update and then
// starts periodic checks. No update may be offered before the cleanup is over,
// as it retires whatever backup it finds. Runs outside the UI thread.
func (a *application) finishStartup(ctx context.Context, retryDelay time.Duration) {
	if a.cleanupSelfUpdate != nil {
		err := retryCleanup(ctx, a.cleanupSelfUpdate, cleanupAttempts, retryDelay)
		if err != nil && ctx.Err() == nil {
			a.updatesLogger().Warn("clean up after an earlier update", "error", err)
		}
	}
	close(a.selfUpdateReady)
	if ctx.Err() != nil {
		return
	}
	fyne.Do(a.startUpdateChecks)
}

// retryCleanup runs cleanup until it succeeds, attempts run out, or ctx ends.
func retryCleanup(
	ctx context.Context, cleanup func(context.Context) error, attempts int, delay time.Duration,
) error {
	var err error
	for attempt := 1; ; attempt++ {
		if err = cleanup(ctx); err == nil || attempt >= attempts {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(delay):
		}
	}
}

// selfUpdateSettled reports whether the startup cleanup is over.
func (a *application) selfUpdateSettled() bool {
	if a.selfUpdateReady == nil {
		return true
	}
	select {
	case <-a.selfUpdateReady:
		return true
	default:
		return false
	}
}

// waitSelfUpdate blocks until the startup cleanup is over.
func (a *application) waitSelfUpdate() {
	if a.selfUpdateReady != nil {
		<-a.selfUpdateReady
	}
}

func logUpdateOutcome(logger *slog.Logger, applied fyneupdate.Applied, err error) {
	if err != nil {
		// The paths are set only when the executable may have changed.
		logger.Warn("self-update failed", "error", err, "path", applied.Path, "backup", applied.Backup)
		return
	}
	logger.Info("update installed", "version", applied.Version, "path", applied.Path, "backup", applied.Backup)
}

// requestRestart quits and has the caller of Run start the new version once
// the single-instance lock is released; starting it here would only find this
// instance still running. Runs on the UI thread.
func (a *application) requestRestart() error {
	a.restartRequested.Store(true)
	a.fyApp.Quit()
	return nil
}

func (a *application) installing() bool {
	return a.installGuard != nil && a.installGuard.installing.Load()
}

// refuseWhileInstalling reports whether an update is being installed, telling
// the user why the application stays open.
func (a *application) refuseWhileInstalling() bool {
	if !a.installing() {
		return false
	}
	a.showMainWindow()
	dialog.ShowInformation("Update in progress",
		"An update is being installed. Quit once it has finished.", a.window)
	return true
}

// requestQuit quits unless an update is being installed.
func (a *application) requestQuit() {
	if !a.refuseWhileInstalling() {
		a.fyApp.Quit()
	}
}

// closeMainWindow closes the main window, which without a tray ends the
// application, unless an update is being installed.
func (a *application) closeMainWindow() {
	if !a.refuseWhileInstalling() {
		a.window.Close()
	}
}

func (a *application) newTrayQuitItem() *fyne.MenuItem {
	item := fyne.NewMenuItem("Quit application", func() {
		fyne.Do(a.requestQuit)
	})
	// Without this Fyne appends its own "Quit", which skips the install check.
	item.IsQuit = true
	return item
}
