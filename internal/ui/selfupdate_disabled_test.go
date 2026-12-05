//go:build no_selfupdate

package ui

import (
	"context"
	"testing"
)

func TestSetupSelfUpdateDisabledBuild(t *testing.T) {
	app := &application{executable: "/opt/qbtremotego"}

	app.setupSelfUpdate()

	if !app.selfUpdate.Disabled || app.selfUpdate.DisabledReason == "" {
		t.Fatalf("self-update = %+v, want it disabled with a reason", app.selfUpdate)
	}
	if app.selfUpdate.Updater != nil || app.selfUpdate.Restart != nil || app.installGuard != nil {
		t.Fatalf("self-update = %+v, want no updater wiring", app.selfUpdate)
	}
	if err := app.cleanupSelfUpdate(context.Background()); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}
