package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/skobkin/qbtremotego/internal/qbt"
)

func TestSubmitEntryCtrlEnterAndEscape(t *testing.T) {
	test.NewTempApp(t)
	submitted, cancelled := 0, 0
	entry := newSubmitEntry(true, func() { submitted++ }, func() { cancelled++ })

	entry.TypedShortcut(&desktop.CustomShortcut{KeyName: fyne.KeyReturn, Modifier: fyne.KeyModifierShortcutDefault})
	entry.TypedShortcut(&desktop.CustomShortcut{KeyName: fyne.KeyEnter, Modifier: fyne.KeyModifierShortcutDefault})
	entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyEscape})

	if submitted != 2 {
		t.Fatalf("submitted %d times, want 2", submitted)
	}
	if cancelled != 1 {
		t.Fatalf("cancelled %d times, want 1", cancelled)
	}

	// Plain Enter still inserts a newline in the multi-line entry.
	entry.SetText("a")
	entry.CursorColumn = 1
	entry.TypedKey(&fyne.KeyEvent{Name: fyne.KeyReturn})
	if entry.Text != "a\n" {
		t.Fatalf("text %q after Enter, want a newline", entry.Text)
	}
}

func TestAddSourceReady(t *testing.T) {
	tests := []struct {
		name     string
		magnet   bool
		magnets  string
		filePath string
		want     bool
	}{
		{"empty magnets", true, "  \n ", "", false},
		{"magnet text", true, "magnet:?xt=urn:btih:aaa", "", true},
		{"magnet mode ignores file path", true, "", "/tmp/a.torrent", false},
		{"empty file path", false, "magnet:?xt=urn:btih:aaa", " ", false},
		{"file path", false, "", "/tmp/a.torrent", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := addSourceReady(tt.magnet, tt.magnets, tt.filePath); got != tt.want {
				t.Fatalf("addSourceReady = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAddDialogButtonsAndSourceGate(t *testing.T) {
	app := newTorrentTableTestApp(t)
	d := app.openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)

	if d.submit.Importance != widget.HighImportance {
		t.Fatal("Add should be the primary button")
	}
	buttons := d.buttons.Objects
	if buttons[len(buttons)-2] != d.cancel || buttons[len(buttons)-1] != d.submit {
		t.Fatal("buttons should read Cancel, Add")
	}
	if !d.submit.Disabled() {
		t.Fatal("Add enabled with no source")
	}

	d.magnetEntry.SetText("magnet:?xt=urn:btih:aaa")
	if d.submit.Disabled() {
		t.Fatal("Add disabled with a magnet link")
	}

	d.sourceSelect.SetSelected(addSourceTorrentFile)
	if !d.submit.Disabled() {
		t.Fatal("Add enabled in file mode with no file")
	}
	d.fileEntry.SetText("/tmp/a.torrent")
	if d.submit.Disabled() {
		t.Fatal("Add disabled with a file path")
	}
}

func TestAddDialogEscapeClosesWindow(t *testing.T) {
	app := newTorrentTableTestApp(t)
	d := app.openAddWindowWith(nil, addWindowOptions{})
	closed := false
	d.win.SetOnClosed(func() { closed = true })

	d.win.Canvas().OnTypedKey()(&fyne.KeyEvent{Name: fyne.KeyEscape})

	if !closed {
		t.Fatal("Esc did not close the Add dialog")
	}
}

func TestClipboardMagnets(t *testing.T) {
	text := "see magnet:?xt=urn:btih:inline\nmagnet:?xt=urn:btih:aaa\r\n  MAGNET:?xt=urn:btih:bbb \n/tmp/a.torrent"
	got := clipboardMagnets(text)
	if len(got) != 2 || got[0] != "magnet:?xt=urn:btih:aaa" || got[1] != "MAGNET:?xt=urn:btih:bbb" {
		t.Fatalf("clipboardMagnets = %v, want the two magnet lines", got)
	}
}

func TestAddDialogPrefillsMagnetsFromClipboard(t *testing.T) {
	app := newTorrentTableTestApp(t)
	app.fyApp.Clipboard().SetContent("magnet:?xt=urn:btih:aaa")

	d := app.openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)

	if d.magnetEntry.Text != "magnet:?xt=urn:btih:aaa" {
		t.Fatalf("magnet text %q, want the clipboard link", d.magnetEntry.Text)
	}
	if !d.sourceSelect.Horizontal {
		t.Fatal("source options should sit on one row")
	}
	if d.magnetEntry.PlaceHolder == "" || d.fileEntry.PlaceHolder == "" {
		t.Fatal("source entries need placeholders")
	}
}

func TestAddDialogCategoryFillsSavePathUntilEdited(t *testing.T) {
	app := newTorrentTableTestApp(t)
	d := app.openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)
	d.categoryPaths = map[string]string{"movies": "/data/movies", "iso": "/data/iso", "plain": ""}

	d.categoryEntry.SetText("movies")
	if d.savePathEntry.Text != "/data/movies" {
		t.Fatalf("save path %q after picking movies, want /data/movies", d.savePathEntry.Text)
	}

	d.categoryEntry.SetText("plain")
	if d.savePathEntry.Text != "/data/movies" {
		t.Fatalf("save path %q after a category without a path, want it unchanged", d.savePathEntry.Text)
	}

	d.savePathEntry.SetText("/mine")
	d.categoryEntry.SetText("iso")
	if d.savePathEntry.Text != "/mine" {
		t.Fatalf("save path %q after the user edited it, want /mine kept", d.savePathEntry.Text)
	}
}

func TestAddDialogTagsEntrySuggestsKnownTags(t *testing.T) {
	app := newTorrentTableTestApp(t)
	d := app.openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)

	if d.tagsEntry.localSuggest == nil || d.tagsEntry.acceptOnSpace {
		t.Fatal("tags entry should be a tag autocomplete entry")
	}
}

func TestDisclosureSectionTogglesDetail(t *testing.T) {
	test.NewTempApp(t)
	var toggles []bool
	detail := widget.NewLabel("advanced")
	section := newDisclosureSection("Advanced", detail, false, func(open bool) { toggles = append(toggles, open) })

	if detail.Visible() || section.Open() {
		t.Fatal("section should start collapsed")
	}
	test.Tap(section.toggle)
	if !detail.Visible() || !section.Open() {
		t.Fatal("tapping should expand the section")
	}
	test.Tap(section.toggle)
	if detail.Visible() || section.Open() {
		t.Fatal("tapping again should collapse the section")
	}
	if len(toggles) != 2 || !toggles[0] || toggles[1] {
		t.Fatalf("toggle callbacks %v, want [true false]", toggles)
	}
}

// Status messages used to appear above the buttons as an unwrapped label,
// growing the window's minimum size: a long error pushed Add past the right
// edge, and any message pushed it below a window that did not resize in time.
func TestAddDialogStatusDoesNotMoveButtons(t *testing.T) {
	tests := []struct {
		name    string
		message string
	}{
		{"progress", "Submitting torrent..."},
		{"long error", `Add torrent failed: request torrents/add: Post "http://qbittorrent.example.invalid:8080/api/v2/torrents/add": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`},
		{"unbroken text", "Path suggestions unavailable: " + strings.Repeat("/very-long-directory", 40)},
		{"many lines", strings.Repeat("something went wrong\n", 20)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newTorrentTableTestApp(t)
			d := app.openAddWindowWith(nil, addWindowOptions{})
			t.Cleanup(d.win.Close)

			position := func() fyne.Position {
				return fyne.CurrentApp().Driver().AbsolutePositionForObject(d.submit)
			}
			// The test canvas never re-lays out by itself: grow the window to the
			// content's minimum size and lay it out, as a real one does.
			relayout := func() {
				padding := fyne.NewSquareSize(theme.Padding() * 2)
				d.win.Resize(d.win.Canvas().Size().Max(d.win.Content().MinSize().Add(padding)))
				d.win.Content().Refresh()
			}
			relayout()
			minSize, size, pos := d.win.Content().MinSize(), d.win.Canvas().Size(), position()

			d.setStatus(tt.message)
			relayout()

			if d.status.Text != tt.message {
				t.Errorf("shown status %q, want %q", d.status.Text, tt.message)
			}
			if got := d.win.Content().MinSize(); got != minSize {
				t.Errorf("content min size %v, want it unchanged at %v", got, minSize)
			}
			if got := d.win.Canvas().Size(); got != size {
				t.Errorf("window size %v, want it unchanged at %v", got, size)
			}
			if got := position(); got != pos {
				t.Errorf("Add button moved to %v from %v", got, pos)
			}
		})
	}
}

// answerPathLookup types a directory that does not exist yet and delivers the
// lookup's outcome the way the debounced fetch would. It returns the status
// message the entry reported.
func answerPathLookup(entry *pathAutocompleteEntry, lookupErr error) string {
	return answerPathRequests(entry, false, lookupErr, nil)
}

// answerPathCheck is answerPathLookup for the usual way a new directory is
// found out: the listing leaves it unconfirmed and the check finds it missing.
func answerPathCheck(entry *pathAutocompleteEntry) string {
	return answerPathRequests(entry, true, nil, qbt.ErrDirectoryNotExist)
}

func answerPathRequests(entry *pathAutocompleteEntry, unconfirmed bool, lookupErr, checkErr error) string {
	const path = "/downloads/a-directory-that-does-not-exist-yet/"

	var message string
	report := entry.status
	entry.status = func(m string) {
		message = m
		report(m)
	}
	entry.debounceDelay = time.Hour
	entry.fetcher = func(context.Context, string) ([]string, bool, error) {
		return nil, unconfirmed, lookupErr
	}
	entry.checkDirectory = func(context.Context, string) error { return checkErr }
	entry.SetText(path)
	entry.runRemoteFetch(entry.currentGeneration(), path)

	return message
}

// A new directory is the usual reason for a status message while adding: it
// must read as a notice, not a failure, and leave the dialog as it was.
func TestPathDialogsReportNewDirectoryInPlace(t *testing.T) {
	failure := errors.New("request GET http://qbittorrent.example.invalid:8080/api/v2/app/getDirectoryContent: context deadline exceeded")
	lookups := []struct {
		name      string
		lookupErr error
		want      string
	}{
		{"new directory", qbt.ErrDirectoryNotExist, newDirectoryNotice},
		{"lookup failure", failure, "Path suggestions unavailable: " + failure.Error()},
	}
	dialogs := []struct {
		name string
		open func(t *testing.T) (fyne.CanvasObject, *pathAutocompleteEntry, *widget.Label)
	}{
		{"add torrent", func(t *testing.T) (fyne.CanvasObject, *pathAutocompleteEntry, *widget.Label) {
			d := newTorrentTableTestApp(t).openAddWindowWith(nil, addWindowOptions{})
			t.Cleanup(d.win.Close)
			return d.win.Content(), d.savePathEntry, d.status
		}},
		{"set location", func(t *testing.T) (fyne.CanvasObject, *pathAutocompleteEntry, *widget.Label) {
			test.NewTempApp(t)
			content, entry := newSetLocationContent(nil, nil, nil)
			t.Cleanup(entry.Close)
			scroll := content.(*fyne.Container).Objects[1].(*container.Scroll)
			return content, entry, scroll.Content.(*widget.Label)
		}},
	}
	for _, dlg := range dialogs {
		for _, tt := range lookups {
			t.Run(dlg.name+"/"+tt.name, func(t *testing.T) {
				content, entry, status := dlg.open(t)
				minSize := content.MinSize()

				if got := answerPathLookup(entry, tt.lookupErr); got != tt.want {
					t.Errorf("status %q, want %q", got, tt.want)
				}
				if status.Text != tt.want {
					t.Errorf("shown status %q, want %q", status.Text, tt.want)
				}
				if got := content.MinSize(); got != minSize {
					t.Errorf("content min size %v, want it unchanged at %v", got, minSize)
				}
			})
		}
	}
}

// Both dialogs that show a status must be able to check a typed path.
func TestPathDialogsCheckNewDirectory(t *testing.T) {
	d := newTorrentTableTestApp(t).openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)
	if d.savePathEntry.checkDirectory == nil {
		t.Error("add torrent: no directory check")
	}

	check := func(context.Context, string) error { return nil }
	_, entry := newSetLocationContent(nil, nil, check)
	t.Cleanup(entry.Close)
	if entry.checkDirectory == nil {
		t.Error("set location: no directory check")
	}
	if got := answerPathCheck(entry); got != newDirectoryNotice {
		t.Errorf("set location: status %q, want the notice", got)
	}
	if got := answerPathCheck(d.savePathEntry); got != newDirectoryNotice {
		t.Errorf("add torrent: status %q, want the notice", got)
	}

	// Server settings show no status, so they must not pay for the check.
	field := pathField("save_path", "Save path", "Save path", nil)
	settings := field.control.newEditor(field).(*pathEditor).entry
	t.Cleanup(settings.Close)
	if settings.checkDirectory != nil || settings.status != nil {
		t.Error("server settings: want neither a directory check nor a status")
	}
}

// Automatic management ignores the typed save path, so the dialog must not
// promise there that qBittorrent will create it.
func TestAddDialogNewDirectoryNoticeFollowsManagementMode(t *testing.T) {
	d := newTorrentTableTestApp(t).openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)
	check := func(step string, want string) {
		t.Helper()
		if d.status.Text != want {
			t.Fatalf("%s: shown status %q, want %q", step, d.status.Text, want)
		}
	}

	answerPathCheck(d.savePathEntry)
	check("manual lookup", newDirectoryNotice)

	d.managementSelect.SetSelected("Auto")
	check("switched to auto", "")

	d.managementSelect.SetSelected("Manual")
	check("switched back to manual", newDirectoryNotice)

	d.managementSelect.SetSelected("Auto")
	answerPathCheck(d.savePathEntry)
	check("auto lookup", "")

	d.setStatus("Add torrent failed: boom")
	d.managementSelect.SetSelected("Manual")
	check("switched with another message up", "Add torrent failed: boom")
}

// Collapsing Advanced while scrolled down used to leave the scroll offset
// past the shorter form, drawing it entirely above the viewport (a blank
// dialog). The toggle must clamp the offset and refit the window both ways.
func TestAddDialogAdvancedToggleRefitsWindowAndScroll(t *testing.T) {
	app := newTorrentTableTestApp(t)
	d := app.openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)
	collapsed := d.win.Canvas().Size()

	test.Tap(d.advanced.toggle)
	expanded := d.win.Canvas().Size()
	if expanded.Height <= collapsed.Height {
		t.Fatalf("window height %.0f after expanding, want more than %.0f", expanded.Height, collapsed.Height)
	}

	d.bodyScroll.ScrollToOffset(fyne.NewPos(0, 300))
	test.Tap(d.advanced.toggle)

	if d.bodyScroll.Offset.Y != 0 {
		t.Fatalf("scroll offset %.0f after collapsing, want 0", d.bodyScroll.Offset.Y)
	}
	if got := d.win.Canvas().Size().Height; got != collapsed.Height {
		t.Fatalf("window height %.0f after collapsing, want %.0f", got, collapsed.Height)
	}
}
