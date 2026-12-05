//go:build !no_selfupdate

package ui

import (
	"path/filepath"
	"testing"

	"github.com/skobkin/go4updates/selfupdate"

	appcore "github.com/skobkin/qbtremotego/internal/app"
)

func TestSetupSelfUpdate(t *testing.T) {
	tests := []struct {
		name        string
		executable  string
		wantRestart bool
	}{
		{name: "known executable", executable: filepath.Join(t.TempDir(), "qbtremotego"), wantRestart: true},
		// Without the startup path there is nothing safe to relaunch.
		{name: "unknown executable", executable: "", wantRestart: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := &application{executable: tc.executable}

			app.setupSelfUpdate()

			if app.installGuard == nil || app.selfUpdate.Updater != app.installGuard {
				t.Fatal("expected the dialog to update through the install guard")
			}
			if app.selfUpdate.Disabled || app.selfUpdate.OnApplied == nil || app.cleanupSelfUpdate == nil {
				t.Fatalf("self-update = %+v, want it enabled with outcome logging and cleanup", app.selfUpdate)
			}
			if got := app.selfUpdate.Restart != nil; got != tc.wantRestart {
				t.Fatalf("restart offered = %v, want %v", got, tc.wantRestart)
			}
		})
	}
}

// The names goreleaser publishes must keep matching the name self-update
// looks for.
func TestReleaseAssetNamesMatch(t *testing.T) {
	tests := []struct{ name, goos string }{
		{name: "qbtremotego_0.12.0_linux_amd64.tar.gz", goos: "linux"},
		{name: "qbtremotego_0.12.0_windows_amd64.zip", goos: "windows"},
	}

	for _, tc := range tests {
		if !selfupdate.MatchAssetName(tc.name, appcore.ExecutableName, tc.goos, "amd64") {
			t.Errorf("asset %q does not match %s/amd64", tc.name, tc.goos)
		}
	}
}
