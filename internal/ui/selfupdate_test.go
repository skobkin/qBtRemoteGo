package ui

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"

	updates "github.com/skobkin/go4updates"
	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"

	appcore "github.com/skobkin/qbtremotego/internal/app"
)

// stubUpdater scripts Apply for the install guard and quit guard tests.
type stubUpdater struct {
	apply func(onProgress func(fyneupdate.Progress)) (fyneupdate.Applied, error)
}

func (s stubUpdater) Check(context.Context, updates.Result) (string, error) {
	return "asset", nil
}

func (s stubUpdater) Apply(
	_ context.Context, _ updates.Result, onProgress func(fyneupdate.Progress),
) (fyneupdate.Applied, error) {
	return s.apply(onProgress)
}

// contextUpdater exposes the context Apply runs with.
type contextUpdater struct {
	stubUpdater
	apply func(ctx context.Context, onProgress func(fyneupdate.Progress))
}

func (c contextUpdater) Apply(
	ctx context.Context, _ updates.Result, onProgress func(fyneupdate.Progress),
) (fyneupdate.Applied, error) {
	c.apply(ctx, onProgress)
	return fyneupdate.Applied{}, ctx.Err()
}

// quitRecorder counts Quit calls instead of ending the application.
type quitRecorder struct {
	fyne.App
	quits int
}

func (q *quitRecorder) Quit() { q.quits++ }

func TestInstallGuardTracksInstalling(t *testing.T) {
	guard := &installGuard{}
	var seen []bool
	guard.Updater = stubUpdater{apply: func(onProgress func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		for _, stage := range []fyneupdate.Stage{
			fyneupdate.StageDownloading,
			fyneupdate.StageInstalling,
			fyneupdate.StageCompleted,
		} {
			onProgress(fyneupdate.Progress{Stage: stage})
			seen = append(seen, guard.installing.Load())
		}
		return fyneupdate.Applied{Version: "2.0.0"}, nil
	}}

	var forwarded int
	applied, err := guard.Apply(context.Background(), updates.Result{}, func(fyneupdate.Progress) { forwarded++ })
	if err != nil || applied.Version != "2.0.0" {
		t.Fatalf("Apply = %+v, %v; want the stub's outcome", applied, err)
	}
	if forwarded != 3 {
		t.Fatalf("forwarded progress reports = %d, want 3", forwarded)
	}
	want := []bool{false, true, true}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("installing after report %d = %v, want %v", i, seen[i], want[i])
		}
	}
	if guard.installing.Load() {
		t.Fatal("installing must clear once Apply returns")
	}
}

func TestInstallGuardAllowsOneApplyAtATime(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	guard := &installGuard{Updater: stubUpdater{apply: func(func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return fyneupdate.Applied{}, errors.New("download failed")
		}
		return fyneupdate.Applied{}, nil
	}}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = guard.Apply(context.Background(), updates.Result{}, nil)
	}()
	<-entered

	_, err := guard.Apply(context.Background(), updates.Result{}, nil)
	var updateErr *fyneupdate.Error
	if !errors.As(err, &updateErr) || !updateErr.Retryable {
		t.Fatalf("concurrent Apply error = %v, want a retryable update error", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("inner Apply calls = %d, want 1", got)
	}

	close(release)
	<-done
	if _, err := guard.Apply(context.Background(), updates.Result{}, nil); err != nil {
		t.Fatalf("Apply after the first finished: %v", err)
	}
}

// The library would answer a second attempt with advice to recover from the
// backup the first one left behind.
func TestInstallGuardOffersNothingAfterInstall(t *testing.T) {
	var calls int
	guard := &installGuard{Updater: stubUpdater{apply: func(func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		calls++
		return fyneupdate.Applied{Version: "2.0.0"}, nil
	}}}
	if _, err := guard.Apply(context.Background(), updates.Result{}, nil); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	_, checkErr := guard.Check(context.Background(), updates.Result{})
	_, applyErr := guard.Apply(context.Background(), updates.Result{}, nil)

	for name, err := range map[string]error{"Check": checkErr, "Apply": applyErr} {
		var updateErr *fyneupdate.Error
		if !errors.As(err, &updateErr) || updateErr.Retryable || !strings.Contains(updateErr.Summary, "restart") {
			t.Fatalf("%s error = %v, want a final advice to restart", name, err)
		}
	}
	if calls != 1 {
		t.Fatalf("inner Apply calls = %d, want 1", calls)
	}
}

func TestInstallGuardShutdown(t *testing.T) {
	tests := []struct {
		name         string
		installing   bool
		wantCanceled bool
	}{
		{name: "cancels a download", wantCanceled: true},
		{name: "waits for an installation", installing: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan context.Context)
			release := make(chan struct{})
			guard := &installGuard{}
			guard.Updater = contextUpdater{apply: func(ctx context.Context, onProgress func(fyneupdate.Progress)) {
				if tc.installing {
					onProgress(fyneupdate.Progress{Stage: fyneupdate.StageInstalling})
				}
				entered <- ctx
				<-release
			}}
			go func() {
				_, _ = guard.Apply(context.Background(), updates.Result{}, nil)
			}()
			ctx := <-entered

			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				guard.shutdown()
			}()

			select {
			case <-stopped:
				t.Fatal("shutdown returned while Apply was still running")
			case <-time.After(50 * time.Millisecond):
			}
			if got := ctx.Err() != nil; got != tc.wantCanceled {
				t.Fatalf("canceled = %v, want %v", got, tc.wantCanceled)
			}

			close(release)
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown did not return after Apply finished")
			}
			if _, err := guard.Apply(context.Background(), updates.Result{}, nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("Apply after shutdown = %v, want it refused", err)
			}
		})
	}
}

func TestRetryCleanup(t *testing.T) {
	errBusy := errors.New("busy")
	tests := []struct {
		name      string
		failures  int
		wantCalls int
		wantErr   error
	}{
		{name: "succeeds at once", failures: 0, wantCalls: 1},
		{name: "succeeds after retries", failures: 2, wantCalls: 3},
		{name: "gives up", failures: 10, wantCalls: 3, wantErr: errBusy},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			err := retryCleanup(context.Background(), func(context.Context) error {
				calls++
				if calls <= tc.failures {
					return errBusy
				}
				return nil
			}, 3, time.Millisecond)

			if calls != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", calls, tc.wantCalls)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestRetryCleanupStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	err := retryCleanup(ctx, func(context.Context) error {
		calls++
		cancel()
		return errors.New("busy")
	}, 3, time.Hour)

	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancellation", err)
	}
}

// Update checks start only once the startup cleanup is over, whether or not it
// succeeded: it would retire the backup of an update installed before it ends.
func TestFinishStartupStartsChecksAfterCleanup(t *testing.T) {
	tests := []struct {
		name       string
		cleanupErr error
	}{
		{name: "cleanup succeeded"},
		{name: "cleanup failed", cleanupErr: errors.New("locked")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			original := appcore.Version
			appcore.Version = "0.8.0"
			t.Cleanup(func() { appcore.Version = original })

			test.NewTempApp(t)
			stub := &stubUpdateChecker{}
			app := &application{
				logger:          slog.New(slog.DiscardHandler),
				window:          fyne.CurrentApp().NewWindow("startup"),
				updateChecker:   stub,
				selfUpdateReady: make(chan struct{}),
			}
			app.controller = newUpdateChecksTestController(t, true)
			var startedDuringCleanup int
			app.cleanupSelfUpdate = func(context.Context) error {
				// A settings save during the cleanup must not start checks.
				app.applyUpdateCheckSetting(true)
				stub.mu.Lock()
				startedDuringCleanup = stub.started
				stub.mu.Unlock()
				return tc.cleanupErr
			}

			app.finishStartup(context.Background(), time.Millisecond)

			select {
			case <-app.selfUpdateReady:
			default:
				t.Fatal("expected the ready channel to be closed")
			}
			if startedDuringCleanup != 0 {
				t.Fatalf("starts during cleanup = %d, want 0", startedDuringCleanup)
			}
			stub.mu.Lock()
			defer stub.mu.Unlock()
			if stub.started != 1 {
				t.Fatalf("starts = %d, want 1", stub.started)
			}
		})
	}
}

func TestManualCheckWaitsForStartupCleanup(t *testing.T) {
	test.NewTempApp(t)
	checked := make(chan struct{})
	stub := &stubUpdateChecker{checkNow: func(context.Context) (updates.Result, error) {
		close(checked)
		return updates.Result{}, nil
	}}
	app := &application{
		logger:          slog.New(slog.DiscardHandler),
		window:          fyne.CurrentApp().NewWindow("wait"),
		updateChecker:   stub,
		selfUpdateReady: make(chan struct{}),
	}
	app.windowVisible.Store(true)

	app.checkForUpdates()

	select {
	case <-checked:
		t.Fatal("the check ran before the startup cleanup finished")
	case <-time.After(50 * time.Millisecond):
	}

	close(app.selfUpdateReady)
	select {
	case <-checked:
	case <-time.After(5 * time.Second):
		t.Fatal("the check did not run after the cleanup finished")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && app.checkingUpdates.Load() {
		time.Sleep(5 * time.Millisecond)
	}
}

func TestQuitIsBlockedWhileInstalling(t *testing.T) {
	actions := map[string]func(*application){
		"tray quit":         (*application).requestQuit,
		"main window close": (*application).closeMainWindow,
	}

	for name, action := range actions {
		t.Run(name, func(t *testing.T) {
			recorder := &quitRecorder{App: test.NewTempApp(t)}
			window := recorder.NewWindow("quit")
			var closed bool
			window.SetOnClosed(func() { closed = true })
			guard := &installGuard{}
			guard.installing.Store(true)
			app := &application{fyApp: recorder, window: window, installGuard: guard}
			app.windowVisible.Store(false)

			action(app)

			if recorder.quits != 0 || closed {
				t.Fatalf("quits = %d, closed = %v; want neither during an install", recorder.quits, closed)
			}
			if !app.windowVisible.Load() || window.Canvas().Overlays().Top() == nil {
				t.Fatal("expected the window to be revealed with an explanation")
			}
		})
	}
}

func TestQuitAsksWhileSavingSettings(t *testing.T) {
	recorder := &quitRecorder{App: test.NewTempApp(t)}
	window := recorder.NewWindow("quit")
	var closed bool
	window.SetOnClosed(func() { closed = true })
	app := &application{fyApp: recorder, window: window, savingSettings: true}

	if err := app.requestRestart(); err == nil || app.restartRequested.Load() || recorder.quits != 0 {
		t.Fatalf("restart: error = %v, quits = %d; want it refused", err, recorder.quits)
	}

	app.requestQuit()
	question := window.Canvas().Overlays().Top()
	if recorder.quits != 0 || question == nil {
		t.Fatalf("quits = %d, asked = %v; want a question first", recorder.quits, question != nil)
	}
	test.Tap(buttonIn(t, question, "No"))
	if recorder.quits != 0 {
		t.Fatal("quit although the user declined")
	}

	app.closeMainWindow()
	question = window.Canvas().Overlays().Top()
	if closed || question == nil {
		t.Fatalf("closed = %v, asked = %v; want a question first", closed, question != nil)
	}
	test.Tap(buttonIn(t, question, "Yes"))
	if !closed {
		t.Fatal("the user could not quit during the save")
	}
}

func TestQuitProceedsWhenNotInstalling(t *testing.T) {
	recorder := &quitRecorder{App: test.NewTempApp(t)}
	window := recorder.NewWindow("quit")
	var closed bool
	window.SetOnClosed(func() { closed = true })
	app := &application{fyApp: recorder, window: window, installGuard: &installGuard{}}

	app.requestQuit()
	if recorder.quits != 1 {
		t.Fatalf("quits = %d, want 1", recorder.quits)
	}

	app.closeMainWindow()
	if !closed {
		t.Fatal("expected the main window to close")
	}
}

// Fyne appends its own "Quit" entry, bypassing the guard, unless the menu's
// last item is marked as the quit item.
func TestTrayQuitItemReplacesFyneQuit(t *testing.T) {
	item := (&application{}).newTrayQuitItem()
	if !item.IsQuit || item.Action == nil {
		t.Fatalf("IsQuit = %v, action set = %v; want a guarded quit item", item.IsQuit, item.Action != nil)
	}
}

func TestRequestRestart(t *testing.T) {
	recorder := &quitRecorder{App: test.NewTempApp(t)}
	app := &application{fyApp: recorder}

	if err := app.requestRestart(); err != nil {
		t.Fatalf("requestRestart: %v", err)
	}
	if !app.restartRequested.Load() {
		t.Fatal("expected the restart to be recorded")
	}
	if recorder.quits != 1 {
		t.Fatalf("quits = %d, want 1", recorder.quits)
	}
}

func TestLogUpdateOutcome(t *testing.T) {
	applied := fyneupdate.Applied{Version: "2.0.0", Path: "/opt/app", Backup: "/opt/app.old"}
	tests := []struct {
		name string
		err  error
		want []string
	}{
		{name: "installed", want: []string{"update installed", "version=2.0.0", "path=/opt/app", "backup=/opt/app.old"}},
		{name: "failed", err: errors.New("boom"), want: []string{"self-update failed", "error=boom", "path=/opt/app"}},
		// With paths set the executable may have changed, canceled or not.
		{name: "canceled after a change", err: context.Canceled, want: []string{"self-update failed", "path=/opt/app"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logUpdateOutcome(slog.New(slog.NewTextHandler(&buf, nil)), applied, tc.err)
			for _, want := range tc.want {
				if !strings.Contains(buf.String(), want) {
					t.Fatalf("log = %q, want %q", buf.String(), want)
				}
			}
		})
	}
}

func TestLogUpdateOutcomeCanceled(t *testing.T) {
	var buf bytes.Buffer

	logUpdateOutcome(slog.New(slog.NewTextHandler(&buf, nil)), fyneupdate.Applied{},
		&fyneupdate.Error{Summary: "Update canceled", Err: context.Canceled})

	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "self-update canceled") {
		t.Fatalf("log = %q, want an informational cancellation", got)
	}
}
