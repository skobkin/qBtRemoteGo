package ui

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"

	"github.com/skobkin/qbtremotego/internal/qbt"
)

func TestFilterMatchingPaths(t *testing.T) {
	paths := []string{"", "/data/Alpha", "/data/alpine", "/other/path", "/data/alpha"}

	items := filterMatchingPaths(paths, "/data/al")

	if len(items) != 2 {
		t.Fatalf("unexpected match count: %#v", items)
	}
	if items[0] != "/data/Alpha" || items[1] != "/data/alpine" {
		t.Fatalf("unexpected matches: %#v", items)
	}
}

func TestPathAutocompleteEntryKeyboardSelection(t *testing.T) {
	test.NewTempApp(t)

	entry := newPathAutocompleteEntryWithDelay([]string{"/data/alpha", "/data/alpine"}, 0, nil, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/al")
	})

	if !entry.popupVisible() {
		t.Fatalf("expected popup to be visible")
	}
	if entry.selectedIndex() != -1 {
		t.Fatalf("expected no preselected suggestion, got %d", entry.selectedIndex())
	}

	fyne.DoAndWait(func() {
		entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyDown})
		entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyDown})
		entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyEnter})
	})

	if entry.Text != "/data/alpine" {
		t.Fatalf("unexpected accepted suggestion: %q", entry.Text)
	}
	if entry.CursorColumn != len([]rune("/data/alpine")) {
		t.Fatalf("expected cursor at end of accepted suggestion, got %d", entry.CursorColumn)
	}
	if entry.popupVisible() {
		t.Fatalf("expected popup to hide after accepting suggestion")
	}
}

func TestPathAutocompleteEntryMouseSelection(t *testing.T) {
	test.NewTempApp(t)

	entry := newPathAutocompleteEntryWithDelay([]string{"/data/alpha", "/data/alpine"}, 0, nil, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/al")
	})

	if !entry.popupVisible() {
		t.Fatalf("expected popup to be visible")
	}

	test.TapCanvas(
		win.Canvas(),
		entry.popupPosition().Add(fyne.NewPos(24, entry.MinSize().Height/2)),
	)

	if entry.Text != "/data/alpha" {
		t.Fatalf("unexpected accepted suggestion from mouse click: %q", entry.Text)
	}
}

func TestPathAutocompleteEntryIgnoresStaleRemoteResults(t *testing.T) {
	test.NewTempApp(t)

	// The debounce timer is parked for the whole test so fetches only run when
	// the test drives them; every state mutation stays on the test goroutine.
	fetcher := func(_ context.Context, query string) ([]string, bool, error) {
		if query == "/data/a" {
			return []string{"/data/alpha"}, false, nil
		}
		return []string{"/data/alpine"}, false, nil
	}

	entry := newPathAutocompleteEntryWithDelay(nil, time.Hour, fetcher, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/a")
	})
	staleGen := entry.currentGeneration()
	staleQuery := "/data/a"

	fyne.DoAndWait(func() {
		entry.SetText("/data/al")
	})
	currentGen := entry.currentGeneration()

	// The superseded fetch is discarded before it even calls the fetcher.
	fyne.DoAndWait(func() {
		entry.runRemoteFetch(staleGen, staleQuery)
	})
	if len(entry.suggestions) != 0 {
		t.Fatalf("stale suggestions overwrote current state: %#v", entry.suggestions)
	}

	fyne.DoAndWait(func() {
		entry.runRemoteFetch(currentGen, "/data/al")
	})
	if len(entry.suggestions) != 1 || entry.suggestions[0] != "/data/alpine" {
		t.Fatalf("unexpected suggestions: %#v", entry.suggestions)
	}
}

func TestPathAutocompleteEntryDropsResultOlderThanCurrentText(t *testing.T) {
	test.NewTempApp(t)

	var entry *pathAutocompleteEntry
	fetcher := func(_ context.Context, query string) ([]string, bool, error) {
		if query != "/data/al" {
			t.Errorf("unexpected fetch query: %q", query)
		}
		// The user keeps typing while the request is in flight; the result now
		// answers an older text and must not land when it completes.
		entry.SetText("/data/alp")
		return []string{"/data/alpine"}, false, nil
	}
	entry = newPathAutocompleteEntryWithDelay(nil, time.Hour, fetcher, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/al")
	})
	fetchGen := entry.currentGeneration()

	fyne.DoAndWait(func() {
		entry.runRemoteFetch(fetchGen, "/data/al")
	})

	if len(entry.suggestions) != 0 {
		t.Fatalf("result older than the current text landed: %#v", entry.suggestions)
	}
}

func TestPathAutocompleteEntryNewDirectoryNotice(t *testing.T) {
	test.NewTempApp(t)
	var status string
	var entry *pathAutocompleteEntry
	checked := 0
	fetcher := func(context.Context, string) ([]string, bool, error) {
		return []string{"/data/alpine"}, true, nil
	}
	entry = newPathAutocompleteEntryWithDelay(nil, time.Hour, fetcher, func(m string) { status = m })
	defer entry.Close()
	// The matches are dispatched before the check starts. The test driver runs
	// fyne.Do inline, so this shows their order, not their timing.
	entry.checkDirectory = func(_ context.Context, path string) error {
		checked++
		if path != "/data/al" {
			t.Errorf("checked %q, want the typed path", path)
		}
		if len(entry.suggestions) != 1 || status != "" {
			t.Errorf("suggestions %#v and status %q during the check, want the match and no notice", entry.suggestions, status)
		}
		return qbt.ErrDirectoryNotExist
	}

	entry.SetText("/data/al")
	entry.runRemoteFetch(entry.currentGeneration(), "/data/al")

	if checked != 1 || status != newDirectoryNotice {
		t.Fatalf("%d checks, status %q, want one and the new directory notice", checked, status)
	}
	if len(entry.suggestions) != 1 || entry.suggestions[0] != "/data/alpine" {
		t.Fatalf("suggestions %#v, want the partial match kept", entry.suggestions)
	}

	// The notice goes with the replaced text.
	entry.acceptSuggestion(0)
	if status != "" {
		t.Fatalf("status %q after accepting a suggestion, want it cleared", status)
	}
}

// An accepted suggestion starts no change event, yet a recent path may be gone
// from the server: it is looked up for its status, without reopening the popup.
func TestPathAutocompleteEntryStatusAfterAccept(t *testing.T) {
	test.NewTempApp(t)
	fetcher := func(_ context.Context, query string) ([]string, bool, error) {
		if query == "/data/gone" {
			return nil, true, nil
		}
		return []string{"/data/alpha"}, false, nil
	}
	var status string
	entry := newPathAutocompleteEntryWithDelay([]string{"/data/gone"}, time.Hour, fetcher, func(m string) { status = m })
	defer entry.Close()
	entry.checkDirectory = func(context.Context, string) error { return qbt.ErrDirectoryNotExist }

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	entry.SetText("/data/")
	entry.runRemoteFetch(entry.currentGeneration(), "/data/")

	entry.acceptSuggestion(1)
	entry.runRemoteFetch(entry.currentGeneration(), "/data/gone")
	if status != newDirectoryNotice {
		t.Fatalf("status %q after accepting a missing recent path, want the notice", status)
	}
	if entry.popupVisible() {
		t.Fatal("the lookup after accepting must not reopen the popup")
	}

	// Accepting the text already there replaces nothing, so the status stays.
	generation := entry.currentGeneration()
	entry.acceptSuggestion(1)
	if status != newDirectoryNotice || entry.currentGeneration() != generation {
		t.Fatalf("status %q, generation %d after accepting the same text, want both unchanged", status, entry.currentGeneration())
	}

	entry.acceptSuggestion(0)
	entry.runRemoteFetch(entry.currentGeneration(), "/data/alpha")
	if status != "" {
		t.Fatalf("status %q for an existing directory, want none", status)
	}
	if entry.popupVisible() {
		t.Fatal("matches found after accepting must not reopen the popup")
	}
}

func TestPathAutocompleteEntryCancelLookup(t *testing.T) {
	test.NewTempApp(t)
	fetcher := func(context.Context, string) ([]string, bool, error) {
		return nil, false, qbt.ErrDirectoryNotExist
	}
	var status string
	entry := newPathAutocompleteEntryWithDelay(nil, time.Hour, fetcher, func(m string) { status = m })
	defer entry.Close()

	entry.SetText("/data/new")
	generation := entry.currentGeneration()
	entry.cancelLookup()
	status = "Add torrent failed: boom"
	entry.runRemoteFetch(generation, "/data/new")
	if status != "Add torrent failed: boom" {
		t.Fatalf("status %q, want the cancelled lookup to leave it alone", status)
	}

	entry.SetText("/data/newer")
	entry.runRemoteFetch(entry.currentGeneration(), "/data/newer")
	if status != newDirectoryNotice {
		t.Fatalf("status %q, want lookups to work again after cancelling", status)
	}
}

// A directory that isn't known to exist, with nothing to list, must not disturb
// the popup of recent paths: neither its highlight nor the fact that it was
// dismissed.
func TestPathAutocompleteEntryMissingDirectoryKeepsPopup(t *testing.T) {
	for name, fetcher := range map[string]autocompleteFetcher{
		"missing parent": func(context.Context, string) ([]string, bool, error) {
			return nil, false, qbt.ErrDirectoryNotExist
		},
		"unconfirmed": func(context.Context, string) ([]string, bool, error) {
			return []string{}, true, nil
		},
	} {
		t.Run(name, func(t *testing.T) { testEmptyListingKeepsPopup(t, fetcher) })
	}
}

func testEmptyListingKeepsPopup(t *testing.T, fetcher autocompleteFetcher) {
	t.Helper()
	test.NewTempApp(t)
	entry := newPathAutocompleteEntryWithDelay([]string{"/data/new/a", "/data/new/b"}, time.Hour, fetcher, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	entry.SetText("/data/new/")
	entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyDown})
	entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyDown})
	entry.runRemoteFetch(entry.currentGeneration(), "/data/new/")
	if !entry.popupVisible() || entry.selectedIndex() != 1 {
		t.Fatalf("popup visible %v, selected %d, want the second row still highlighted", entry.popupVisible(), entry.selectedIndex())
	}

	entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyEscape})
	entry.runRemoteFetch(entry.currentGeneration(), "/data/new/")
	if entry.popupVisible() {
		t.Fatal("a dismissed popup reopened")
	}
}

func TestPathAutocompleteEntryPopupRespectsAvailableHeight(t *testing.T) {
	test.NewTempApp(t)

	entry := newPathAutocompleteEntryWithDelay(manyAutocompletePaths(), 0, nil, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 150))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/item")
	})

	if !entry.popupVisible() {
		t.Fatalf("expected popup to be visible")
	}

	entryPos := fyne.CurrentApp().Driver().AbsolutePositionForObject(entry)
	_, size := entry.popupLayout()
	canvasPos, canvasSize := win.Canvas().InteractiveArea()
	maxBelow := canvasPos.Y + canvasSize.Height - (entryPos.Y + entry.Size().Height - theme.Size(theme.SizeNameInputBorder))
	if size.Height > maxBelow {
		t.Fatalf("expected popup height %v to fit below available space %v", size.Height, maxBelow)
	}
	if size.Height >= entry.popupHeight() {
		t.Fatalf("expected popup height %v to shrink below desired height %v", size.Height, entry.popupHeight())
	}
}

func TestPathAutocompleteEntryPopupOpensAboveNearBottom(t *testing.T) {
	test.NewTempApp(t)

	entry := newPathAutocompleteEntryWithDelay(manyAutocompletePaths(), 0, nil, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 260))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 210))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/item")
	})

	if !entry.popupVisible() {
		t.Fatalf("expected popup to be visible")
	}

	entryPos := fyne.CurrentApp().Driver().AbsolutePositionForObject(entry)
	if entry.popupPosition().Y >= entryPos.Y {
		t.Fatalf("expected popup to open above entry, popup y=%v entry y=%v", entry.popupPosition().Y, entryPos.Y)
	}
}

func TestPathAutocompleteEntryKeyboardSelectionScrollsPopup(t *testing.T) {
	test.NewTempApp(t)

	entry := newPathAutocompleteEntryWithDelay(manyAutocompletePaths(), 0, nil, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/item")
	})

	for range 8 {
		fyne.DoAndWait(func() {
			entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyDown})
		})
	}

	if entry.selectedIndex() != 7 {
		t.Fatalf("expected seventh suggestion to be selected, got %d", entry.selectedIndex())
	}
	if entry.popupScroll.Offset.Y <= 0 {
		t.Fatalf("expected keyboard navigation to scroll popup, got offset %v", entry.popupScroll.Offset.Y)
	}
}

func TestPathAutocompleteEntryMouseWheelScrollsPopup(t *testing.T) {
	test.NewTempApp(t)

	entry := newPathAutocompleteEntryWithDelay(manyAutocompletePaths(), 0, nil, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/item")
	})

	scrollPos := fyne.CurrentApp().Driver().AbsolutePositionForObject(entry.popupScroll)
	test.Scroll(win.Canvas(), scrollPos.Add(fyne.NewPos(12, 12)), 0, -entry.rowHeight()*3)

	if entry.popupScroll.Offset.Y <= 0 {
		t.Fatalf("expected mouse wheel scrolling to move popup, got offset %v", entry.popupScroll.Offset.Y)
	}
}

func TestPathAutocompleteEntryCtrlBackspaceWorksWithPopup(t *testing.T) {
	test.NewTempApp(t)

	entry := newPathAutocompleteEntryWithDelay(manyAutocompletePaths(), 0, nil, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/item-03")
		entry.CursorColumn = len([]rune(entry.Text))
	})

	if !entry.popupVisible() {
		t.Fatalf("expected popup to be visible")
	}

	fyne.DoAndWait(func() {
		win.Canvas().Unfocus()
	})

	modifier := fyne.KeyModifierShortcutDefault
	if runtime.GOOS == "darwin" {
		modifier = fyne.KeyModifierAlt
	}

	// The v2.8 test canvas no longer exposes TypedShortcut for canvas-registered
	// handlers, so dispatch the same call the popup's registered handler makes.
	fyne.DoAndWait(func() {
		entry.TypedShortcut(&desktop.CustomShortcut{KeyName: fyne.KeyBackspace, Modifier: modifier})
	})

	if entry.Text != "/data/item-" {
		t.Fatalf("expected ctrl+backspace to delete last path segment, got %q", entry.Text)
	}
}

// TestPathAutocompleteEntryCanvasShortcutRegistration covers the shortcut
// plumbing the ctrl+backspace test can no longer reach: since Fyne v2.8 the
// test canvas does not deliver canvas-registered shortcuts, so that test
// dispatches through the entry directly. This asserts the bookkeeping that
// stays observable: shortcuts are installed on show, released on hide, and
// re-installed when the popup reopens.
func TestPathAutocompleteEntryCanvasShortcutRegistration(t *testing.T) {
	test.NewTempApp(t)

	entry := newPathAutocompleteEntryWithDelay(manyAutocompletePaths(), 0, nil, nil)
	defer entry.Close()

	win := test.NewWindow(entry)
	defer win.Close()
	win.Resize(fyne.NewSize(420, 300))
	entry.Resize(fyne.NewSize(320, entry.MinSize().Height))
	entry.Move(fyne.NewPos(20, 20))
	entry.FocusGained()

	fyne.DoAndWait(func() {
		entry.SetText("/data/item")
	})

	if !entry.popupVisible() {
		t.Fatalf("expected popup to be visible")
	}
	if entry.popupCanvas == nil {
		t.Fatalf("expected canvas handlers to be installed while the popup is open")
	}
	want := len(entry.canvasShortcuts())
	if got := len(entry.popupShortcuts); got != want {
		t.Fatalf("expected %d canvas shortcuts registered while the popup is open, got %d", want, got)
	}

	fyne.DoAndWait(func() {
		entry.hidePopup()
	})
	if entry.popupCanvas != nil || len(entry.popupShortcuts) != 0 {
		t.Fatalf("expected shortcut registration released after hide, canvas=%v shortcuts=%d", entry.popupCanvas != nil, len(entry.popupShortcuts))
	}

	fyne.DoAndWait(func() {
		entry.showPopup()
	})
	if got := len(entry.popupShortcuts); got != want {
		t.Fatalf("expected %d canvas shortcuts re-registered after reopen, got %d", want, got)
	}
}

// Matches arriving from the server must not move the highlight to another path.
func TestPathAutocompleteEntryListingKeepsHighlight(t *testing.T) {
	test.NewTempApp(t)
	fetcher := func(context.Context, string) ([]string, bool, error) {
		return []string{"/data/alpha"}, false, nil
	}
	entry := newPathAutocompleteEntryWithDelay([]string{"/data/recent/a", "/data/recent/b"}, time.Hour, fetcher, nil)
	defer entry.Close()

	entry.SetText("/data/")
	entry.selectSuggestion(1)
	entry.runRemoteFetch(entry.currentGeneration(), "/data/")

	if got := entry.suggestionAt(entry.selected); got != "/data/recent/b" {
		t.Fatalf("highlighted %q in %#v, want the picked path", got, entry.suggestions)
	}
}

// The check costs a request, so it runs only for a path the listing left
// unconfirmed, in a field that has somewhere to show the outcome.
func TestPathAutocompleteEntrySkipsDirectoryCheck(t *testing.T) {
	tests := []struct {
		name        string
		unconfirmed bool
		err         error
		noStatus    bool
	}{
		{name: "path was listed"},
		{name: "listing failed", unconfirmed: true, err: errors.New("boom")},
		{name: "missing parent", err: qbt.ErrDirectoryNotExist},
		{name: "no status to show it", unconfirmed: true, noStatus: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test.NewTempApp(t)
			fetcher := func(context.Context, string) ([]string, bool, error) {
				return nil, tt.unconfirmed, tt.err
			}
			status := func(string) {}
			if tt.noStatus {
				status = nil
			}
			entry := newPathAutocompleteEntryWithDelay(nil, time.Hour, fetcher, status)
			defer entry.Close()
			entry.checkDirectory = func(context.Context, string) error {
				t.Error("unexpected directory check")
				return nil
			}

			entry.SetText("/data/new")
			entry.runRemoteFetch(entry.currentGeneration(), "/data/new")
		})
	}
}

// An existing directory and a check that got no answer both leave no notice.
func TestPathAutocompleteEntryDirectoryCheckWithoutNotice(t *testing.T) {
	for name, checkErr := range map[string]error{"exists": nil, "check failed": errors.New("boom")} {
		t.Run(name, func(t *testing.T) {
			test.NewTempApp(t)
			fetcher := func(context.Context, string) ([]string, bool, error) {
				return nil, true, nil
			}
			var status string
			entry := newPathAutocompleteEntryWithDelay(nil, time.Hour, fetcher, func(m string) { status = m })
			defer entry.Close()
			checked := false
			entry.checkDirectory = func(context.Context, string) error {
				checked = true
				return checkErr
			}

			entry.SetText("/data/new")
			entry.runRemoteFetch(entry.currentGeneration(), "/data/new")
			if !checked || status != "" {
				t.Fatalf("checked %v, status %q, want a check and no notice", checked, status)
			}
		})
	}
}

// The server may answer a check just as the user moves on: the request is
// cancelled and the late outcome must not replace the newer status.
func TestPathAutocompleteEntrySupersededDirectoryCheck(t *testing.T) {
	tests := map[string]func(*pathAutocompleteEntry){
		"newer text":       func(e *pathAutocompleteEntry) { e.SetText("/data/newer") },
		"cancelled lookup": (*pathAutocompleteEntry).cancelLookup,
		"closed":           (*pathAutocompleteEntry).Close,
	}
	for name, supersede := range tests {
		t.Run(name, func(t *testing.T) {
			test.NewTempApp(t)
			fetcher := func(context.Context, string) ([]string, bool, error) {
				return nil, true, nil
			}
			var status string
			entry := newPathAutocompleteEntryWithDelay(nil, time.Hour, fetcher, func(m string) { status = m })
			defer entry.Close()
			var checkCtx context.Context
			entry.checkDirectory = func(ctx context.Context, _ string) error {
				checkCtx = ctx
				supersede(entry)
				if ctx.Err() == nil {
					t.Error("the superseded check was not cancelled")
				}
				status = "newer status"
				return qbt.ErrDirectoryNotExist
			}

			entry.SetText("/data/new")
			entry.runRemoteFetch(entry.currentGeneration(), "/data/new")
			if checkCtx == nil {
				t.Fatal("no directory check")
			}
			if status != "newer status" {
				t.Fatalf("status %q, want the late outcome dropped", status)
			}
		})
	}
}

func manyAutocompletePaths() []string {
	const count = 12
	paths := make([]string, 0, count)
	for i := range count {
		paths = append(paths, fmt.Sprintf("/data/item-%02d", i))
	}
	return paths
}
