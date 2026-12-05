package ui

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"
	"github.com/zalando/go-keyring"

	appcore "github.com/skobkin/qbtremotego/internal/app"
	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/logging"
)

// A window captured by the settings save must not keep the logger whose file
// the log manager has just closed.
func TestSavingLogSettingsMovesTheSearchWindowToTheNewLogger(t *testing.T) {
	isolateSettingsSave(t)
	keyring.MockInit()
	app := newTorrentTableTestApp(t)

	manager, err := logging.New(config.Default().Logging)
	if err != nil {
		t.Fatalf("new log manager: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	app.logManager = manager

	// The window only survives a save while a provider is configured.
	searchSettings := config.SearchConfig{Magnetico: config.MagneticoConfig{
		Enabled: true, BaseURL: "https://m.invalid", TokenStorage: config.CredentialStoragePlaintext,
	}}
	if err := app.controller.SaveSearchSettings(context.Background(), searchSettings, "mgt_test"); err != nil {
		t.Fatalf("configure search: %v", err)
	}
	provider := &fakeSearchProvider{err: errors.New("search probe failure")}
	harness := newSearchHarness(t, provider)
	harness.settings = app.controller.Config().Search
	app.searchWindow = harness.searchWindow

	app.openSettingsWindow()
	choosePasswordAuth(t, app.settingsWindow)
	checkIn(t, app.settingsWindow, "Log to file").SetChecked(true)
	test.Tap(buttonIn(t, app.settingsWindow.Content(), "Save"))
	if app.settingsWindow != nil {
		t.Fatal("the settings were not saved")
	}
	harness.search()

	paths, err := appcore.ResolvePaths()
	if err != nil {
		t.Fatalf("resolve paths: %v", err)
	}
	written, err := os.ReadFile(paths.LogFile)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(written), "search probe failure") {
		t.Fatalf("the search window did not log to the new file:\n%s", written)
	}
}

// The search settings are saved before the plain-text question is asked, so
// closing the window there would silently drop the rest.
func TestSettingsWindowStaysOpenWhileAskingAboutPlaintextStorage(t *testing.T) {
	isolateSettingsSave(t)
	keyring.MockInitWithError(errors.New("no keychain here"))
	// The provider is global: leave a working in-memory one behind.
	t.Cleanup(keyring.MockInit)
	app := newTorrentTableTestApp(t)
	windows := &interceptApp{App: app.fyApp}
	app.fyApp = windows

	app.openSettingsWindow()
	win := windows.last
	choosePasswordAuth(t, win)
	entryIn(t, win, "Password").SetText("typed")
	test.Tap(buttonIn(t, win.Content(), "Save"))

	question := win.Canvas().Overlays().Top()
	if question == nil {
		t.Fatal("expected the plain-text storage question")
	}
	win.userClose()
	if app.settingsWindow == nil {
		t.Fatal("the window closed with the question unanswered")
	}

	test.Tap(buttonIn(t, question, "No"))
	if win.intercept != nil {
		t.Fatal("closing should work again once the question is answered")
	}
}

// isolateSettingsSave keeps a real settings save, which writes the log file and
// syncs desktop integrations, away from the user's own files.
func isolateSettingsSave(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("desktop integration sync can only be redirected on Linux")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("PATH", "")

	previous, output, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(output)
		log.SetFlags(flags)
	})
}

// interceptApp hands out windows whose close button can be pressed: the test
// driver stores a close intercept but never calls it.
type interceptApp struct {
	fyne.App
	last *interceptWindow
}

func (a *interceptApp) NewWindow(title string) fyne.Window {
	a.last = &interceptWindow{Window: a.App.NewWindow(title)}

	return a.last
}

type interceptWindow struct {
	fyne.Window
	intercept func()
}

func (w *interceptWindow) SetCloseIntercept(callback func()) {
	w.intercept = callback
}

// userClose does what the desktop driver does for the window's close button.
func (w *interceptWindow) userClose() {
	if w.intercept != nil {
		w.intercept()

		return
	}
	w.Close()
}

// findObject returns the first object under root that match accepts, or nil.
func findObject(root fyne.CanvasObject, match func(fyne.CanvasObject) bool) fyne.CanvasObject {
	if match(root) {
		return root
	}
	var children []fyne.CanvasObject
	switch o := root.(type) {
	case *widget.Form:
		for _, item := range o.Items {
			children = append(children, item.Widget)
		}
	case *fyne.Container:
		children = o.Objects
	case *container.AppTabs:
		for _, item := range o.Items {
			children = append(children, item.Content)
		}
	case fyne.Widget:
		children = test.WidgetRenderer(o).Objects()
	}
	for _, child := range children {
		if found := findObject(child, match); found != nil {
			return found
		}
	}

	return nil
}

func buttonIn(t *testing.T, root fyne.CanvasObject, text string) *widget.Button {
	t.Helper()
	found := findObject(root, func(o fyne.CanvasObject) bool {
		button, ok := o.(*widget.Button)

		return ok && button.Text == text
	})
	if found == nil {
		t.Fatalf("no %q button", text)
	}

	return found.(*widget.Button)
}

// choosePasswordAuth avoids the default method, which refuses to save without
// an API key.
func choosePasswordAuth(t *testing.T, win fyne.Window) {
	t.Helper()
	selector, ok := formWidgetIn(t, win, "Authentication").(*widget.Select)
	if !ok {
		t.Fatal(`"Authentication" is not a select`)
	}
	selector.SetSelected(authMethodLabel(config.AuthMethodPassword))
}

func formWidgetIn(t *testing.T, win fyne.Window, label string) fyne.CanvasObject {
	t.Helper()
	var widgetFound fyne.CanvasObject
	findObject(win.Content(), func(o fyne.CanvasObject) bool {
		form, ok := o.(*widget.Form)
		if !ok {
			return false
		}
		for _, item := range form.Items {
			if item.Text == label {
				widgetFound = item.Widget

				return true
			}
		}

		return false
	})
	if widgetFound == nil {
		t.Fatalf("no %q form item", label)
	}

	return widgetFound
}

func entryIn(t *testing.T, win fyne.Window, label string) *widget.Entry {
	t.Helper()
	entry, ok := formWidgetIn(t, win, label).(*widget.Entry)
	if !ok {
		t.Fatalf("%q is not an entry", label)
	}

	return entry
}

func checkIn(t *testing.T, win fyne.Window, label string) *widget.Check {
	t.Helper()
	check, ok := formWidgetIn(t, win, label).(*widget.Check)
	if !ok {
		t.Fatalf("%q is not a check box", label)
	}

	return check
}
