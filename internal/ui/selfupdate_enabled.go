//go:build !no_selfupdate

package ui

import (
	"context"
	"fmt"

	"github.com/skobkin/go4updates/selfupdate"
	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"
	"github.com/skobkin/go4updates/ui/fyne/update/selfupdater"

	appcore "github.com/skobkin/qbtremotego/internal/app"
)

// newSelfUpdate wires self-update into release builds. executable is the path
// resolved at startup; empty lets the library resolve it. The returned function
// retires the version replaced by an earlier update.
func newSelfUpdate(executable string) (fyneupdate.SelfUpdate, func(context.Context) error, error) {
	options := []selfupdate.Option{selfupdate.WithAppName(appcore.ExecutableName)}
	if executable != "" {
		options = append(options, selfupdate.WithTargetPath(executable))
	}
	updater, err := selfupdate.New(options...)
	if err != nil {
		return fyneupdate.SelfUpdate{Disabled: true, DisabledReason: "Self-update could not be set up."},
			func(context.Context) error { return nil },
			fmt.Errorf("configure self-update: %w", err)
	}

	return fyneupdate.SelfUpdate{Updater: selfupdater.New(updater)}, updater.Cleanup, nil
}
