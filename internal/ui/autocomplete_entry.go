package ui

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/skobkin/qbtremotego/internal/qbt"
)

const (
	pathAutocompleteDelay      = 400 * time.Millisecond
	maxAutocompletePopupItems  = 6
	maxAutocompletePopupHeight = 220
	// newDirectoryNotice is the status for a path the server doesn't have.
	newDirectoryNotice = "Directory doesn't exist yet; qBittorrent will try to create it."
)

type autocompleteFetcher func(context.Context, string) ([]string, bool, error)

type pathAutocompleteEntry struct {
	widget.Entry

	recentPaths []string
	fetcher     autocompleteFetcher
	status      func(string)
	// checkDirectory settles a path the listing left unconfirmed.
	checkDirectory func(context.Context, string) error

	// localSuggest overrides the local suggestion source (default: recent
	// paths matching the text). applySuggestion turns an accepted suggestion
	// into the new text (default: the suggestion itself). acceptOnSpace lets
	// Space accept the highlighted suggestion, which suits paths but not
	// values that may contain spaces.
	localSuggest    func(text string) []string
	applySuggestion func(text string, suggestion string) string
	acceptOnSpace   bool

	debounceDelay time.Duration

	suggestions    []string
	popup          *widget.PopUp
	popupContent   *fyne.Container
	popupScroll    *container.Scroll
	buttons        []*widget.Button
	selected       int
	suppressChange bool
	focused        bool
	popupCanvas    fyne.Canvas
	onTypedKey     func(*fyne.KeyEvent)
	onTypedRune    func(rune)
	popupShortcuts []fyne.Shortcut

	mu            sync.Mutex
	generation    uint64
	requestGen    uint64
	requestCancel context.CancelFunc
	debounce      *time.Timer
	closed        bool
	// quiet marks the scheduled lookup as being for the status only.
	quiet bool
}

func newPathAutocompleteEntry(recentPaths []string, fetcher autocompleteFetcher, status func(string)) *pathAutocompleteEntry {
	return newPathAutocompleteEntryWithDelay(recentPaths, pathAutocompleteDelay, fetcher, status)
}

func newPathAutocompleteEntryWithDelay(recentPaths []string, delay time.Duration, fetcher autocompleteFetcher, status func(string)) *pathAutocompleteEntry {
	entry := &pathAutocompleteEntry{
		recentPaths:   append([]string(nil), recentPaths...),
		fetcher:       fetcher,
		status:        status,
		debounceDelay: delay,
		suggestions:   filterMatchingPaths(recentPaths, ""),
		selected:      -1,
		acceptOnSpace: true,
	}
	entry.ExtendBaseWidget(entry)
	entry.Wrapping = fyne.TextWrapOff
	entry.OnChanged = entry.handleChanged
	entry.popupContent = container.NewVBox()
	entry.popupScroll = container.NewVScroll(entry.popupContent)
	return entry
}

func (e *pathAutocompleteEntry) Close() {
	e.mu.Lock()
	e.closed = true
	if e.debounce != nil {
		e.debounce.Stop()
		e.debounce = nil
	}
	if e.requestCancel != nil {
		e.requestCancel()
		e.requestCancel = nil
		e.requestGen = 0
	}
	e.mu.Unlock()
	e.hidePopup()
	e.releaseCanvasHandlers()
}

func (e *pathAutocompleteEntry) FocusGained() {
	e.focused = true
	e.Entry.FocusGained()
}

func (e *pathAutocompleteEntry) FocusLost() {
	e.focused = false
	e.Entry.FocusLost()
	if e.popupVisible() {
		e.restoreFocus()
	}
}

func (e *pathAutocompleteEntry) Move(pos fyne.Position) {
	e.Entry.Move(pos)
	e.repositionPopup()
}

func (e *pathAutocompleteEntry) Resize(size fyne.Size) {
	e.Entry.Resize(size)
	e.resizePopup()
}

func (e *pathAutocompleteEntry) AcceptsTab() bool {
	return e.popupVisible() || e.Entry.AcceptsTab()
}

func (e *pathAutocompleteEntry) TypedKey(event *fyne.KeyEvent) {
	switch event.Name {
	case fyne.KeyDown:
		if e.popupVisible() {
			e.moveSelection(1)
			return
		}
		if len(e.suggestions) == 0 {
			e.setSuggestions(e.localSuggestions(e.Text))
		}
		e.showPopup()
		return
	case fyne.KeyUp:
		if e.popupVisible() {
			e.moveSelection(-1)
			return
		}
	case fyne.KeyReturn, fyne.KeyEnter:
		if e.popupVisible() && len(e.suggestions) > 0 {
			e.acceptSuggestion(e.highlightedIndex())
			return
		}
	case fyne.KeyEscape:
		if e.popupVisible() {
			e.hidePopup()
			return
		}
	case fyne.KeyTab:
		if e.popupVisible() && len(e.suggestions) > 0 {
			e.acceptSuggestion(e.highlightedIndex())
			return
		}
		e.hidePopup()
	case fyne.KeySpace:
		if e.acceptOnSpace && e.popupVisible() && len(e.suggestions) > 0 {
			e.acceptSuggestion(e.highlightedIndex())
			return
		}
	}

	e.Entry.TypedKey(event)
}

func (e *pathAutocompleteEntry) handleChanged(value string) {
	if e.suppressChange {
		return
	}

	if e.status != nil {
		e.status("")
	}

	local := e.localSuggestions(value)
	e.setSuggestions(local)
	e.scheduleRemoteFetch(value, false)
}

// cancelLookup drops the pending or in-flight lookup, so that its outcome can't
// replace a newer status. The next text change starts another.
func (e *pathAutocompleteEntry) cancelLookup() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancelLookupLocked()
}

func (e *pathAutocompleteEntry) cancelLookupLocked() {
	e.generation++
	if e.debounce != nil {
		e.debounce.Stop()
		e.debounce = nil
	}
	if e.requestCancel != nil {
		e.requestCancel()
		e.requestCancel = nil
		e.requestGen = 0
	}
}

// scheduleRemoteFetch looks query up after the debounce delay, in place of any
// earlier lookup. A quiet one reports the status and leaves the suggestions and
// the popup alone.
func (e *pathAutocompleteEntry) scheduleRemoteFetch(query string, quiet bool) {
	e.mu.Lock()
	e.cancelLookupLocked()
	generation := e.generation
	e.quiet = quiet

	closed := e.closed
	shouldFetch := e.fetcher != nil && strings.TrimSpace(query) != ""
	delay := e.debounceDelay
	e.mu.Unlock()

	if closed || !shouldFetch {
		return
	}

	e.mu.Lock()
	e.debounce = time.AfterFunc(delay, func() {
		e.runRemoteFetch(generation, query)
	})
	e.mu.Unlock()
}

func (e *pathAutocompleteEntry) runRemoteFetch(generation uint64, query string) {
	e.mu.Lock()
	if e.closed || generation != e.generation {
		e.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.requestCancel = cancel
	e.requestGen = generation
	e.debounce = nil
	quiet := e.quiet
	e.mu.Unlock()

	// The request stays cancellable until the check is over too.
	defer func() {
		e.mu.Lock()
		if e.requestGen == generation {
			e.requestCancel = nil
			e.requestGen = 0
		}
		e.mu.Unlock()
		cancel()
	}()

	remote, unconfirmed, err := e.fetcher(ctx, query)
	if !e.isCurrentGeneration(generation) {
		return
	}

	fyne.Do(func() {
		e.applyListing(generation, query, quiet, remote, unconfirmed, err)
	})

	// The matches are on their way, so now settle what the listing couldn't, if
	// there is somewhere to show the answer.
	if err != nil || !unconfirmed || e.status == nil || e.checkDirectory == nil || !e.isCurrentGeneration(generation) {
		return
	}
	switch err := e.checkDirectory(ctx, query); {
	case errors.Is(err, qbt.ErrDirectoryNotExist):
		fyne.Do(func() {
			if e.isCurrentGeneration(generation) && e.Text == query {
				e.status(newDirectoryNotice)
			}
		})
	// No answer is no proof that it is missing. A newer keystroke cancels the
	// request, which is not worth a log line.
	case err != nil && !errors.Is(err, context.Canceled):
		slog.With("component", "ui").Info("check typed remote path", "path", query, "error", err)
	}
}

// applyListing shows the outcome of a directory listing, unless the text has
// moved on. It runs on the UI thread.
func (e *pathAutocompleteEntry) applyListing(generation uint64, query string, quiet bool, remote []string, unconfirmed bool, err error) {
	if !e.isCurrentGeneration(generation) || e.Text != query {
		return
	}
	// A missing directory is no failure.
	missing := errors.Is(err, qbt.ErrDirectoryNotExist)
	if err != nil && !missing {
		if errors.Is(err, context.Canceled) {
			return
		}
		if e.status != nil {
			e.status("Path suggestions unavailable: " + err.Error())
		}
		return
	}
	if e.status != nil {
		if missing {
			e.status(newDirectoryNotice)
		} else {
			e.status("")
		}
	}
	// A directory that isn't known to exist, with nothing to list, brings no
	// news for the popup: keep its highlight, or keep it dismissed.
	if quiet || ((missing || unconfirmed) && len(remote) == 0) {
		return
	}
	// Keep the user's highlight across the refresh, so that Enter still accepts
	// the path they picked.
	highlighted := e.suggestionAt(e.selected)
	e.setSuggestions(mergeAutocompleteSuggestions(query, remote, e.recentPaths))
	e.selectSuggestion(slices.Index(e.suggestions, highlighted))
}

func (e *pathAutocompleteEntry) isCurrentGeneration(generation uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.closed && e.generation == generation
}

// currentGeneration reports the generation the next debounced fetch will run
// with; tests use it to drive runRemoteFetch instead of live timers.
func (e *pathAutocompleteEntry) currentGeneration() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.generation
}

func (e *pathAutocompleteEntry) setSuggestions(items []string) {
	e.suggestions = append([]string(nil), items...)
	e.selected = -1
	e.refreshButtons()
	if e.popupScroll != nil {
		e.popupScroll.ScrollToTop()
	}
	if len(e.suggestions) == 0 || !e.focused {
		e.hidePopup()
		return
	}
	e.showPopup()
}

func (e *pathAutocompleteEntry) suggestionAt(id int) string {
	if id < 0 || id >= len(e.suggestions) {
		return ""
	}
	return e.suggestions[id]
}

func (e *pathAutocompleteEntry) popupVisible() bool {
	return e.popup != nil && e.popup.Visible()
}

func (e *pathAutocompleteEntry) showPopup() {
	if len(e.suggestions) == 0 || !e.focused {
		return
	}
	canvas := fyne.CurrentApp().Driver().CanvasForObject(e)
	if canvas == nil {
		return
	}
	if e.popup == nil || e.popup.Canvas != canvas {
		if e.popup != nil {
			e.popup.Hide()
		}
		e.popup = widget.NewPopUp(e.popupScroll, canvas)
	}
	pos, size := e.popupLayout()
	e.popup.ShowAtPosition(pos)
	e.popup.Resize(size)
	e.installCanvasHandlers(canvas)
	canvas.Focus(e)
	e.restoreFocus()
}

func (e *pathAutocompleteEntry) hidePopup() {
	if e.popup != nil {
		e.popup.Hide()
	}
	e.releaseCanvasHandlers()
}

func (e *pathAutocompleteEntry) resizePopup() {
	if e.popup == nil || !e.popupVisible() {
		return
	}
	pos, size := e.popupLayout()
	e.popup.Move(pos)
	e.popup.Resize(size)
	e.ensureSelectionVisible(e.selected)
}

func (e *pathAutocompleteEntry) repositionPopup() {
	if e.popup != nil && e.popupVisible() {
		pos, size := e.popupLayout()
		e.popup.Move(pos)
		e.popup.Resize(size)
	}
}

func (e *pathAutocompleteEntry) popupPosition() fyne.Position {
	pos, _ := e.popupLayout()
	return pos
}

func (e *pathAutocompleteEntry) popupLayout() (fyne.Position, fyne.Size) {
	entryPos := fyne.CurrentApp().Driver().AbsolutePositionForObject(e)
	width := e.Size().Width
	height := e.popupHeight()

	canvas := fyne.CurrentApp().Driver().CanvasForObject(e)
	if canvas == nil {
		return entryPos.Add(fyne.NewPos(0, e.Size().Height-theme.Size(theme.SizeNameInputBorder))), fyne.NewSize(width, height)
	}

	areaPos, areaSize := canvas.InteractiveArea()
	anchorBelowY := entryPos.Y + e.Size().Height - theme.Size(theme.SizeNameInputBorder)
	availableBelow := areaPos.Y + areaSize.Height - anchorBelowY
	availableAbove := entryPos.Y - areaPos.Y
	if availableBelow < 0 {
		availableBelow = 0
	}
	if availableAbove < 0 {
		availableAbove = 0
	}

	showAbove := availableBelow < height && availableAbove > availableBelow
	availableHeight := availableBelow
	y := anchorBelowY
	if showAbove {
		availableHeight = availableAbove
		y = entryPos.Y - height + theme.Size(theme.SizeNameInputBorder)
	}
	if availableHeight > 0 && height > availableHeight {
		height = availableHeight
		if showAbove {
			y = entryPos.Y - height + theme.Size(theme.SizeNameInputBorder)
		}
	}
	if height < 0 {
		height = 0
	}
	if y < areaPos.Y {
		y = areaPos.Y
	}

	return fyne.NewPos(entryPos.X, y), fyne.NewSize(width, height)
}

func (e *pathAutocompleteEntry) popupHeight() float32 {
	visibleItems := minInt(len(e.suggestions), maxAutocompletePopupItems)
	if visibleItems <= 0 {
		return 0
	}
	rowHeight := e.rowHeight()
	height := float32(visibleItems)*rowHeight + theme.Size(theme.SizeNamePadding)*2
	if height > maxAutocompletePopupHeight {
		height = maxAutocompletePopupHeight
	}
	return height
}

func (e *pathAutocompleteEntry) installCanvasHandlers(canvas fyne.Canvas) {
	if canvas == nil {
		return
	}
	if e.popupCanvas == canvas {
		return
	}
	e.releaseCanvasHandlers()
	e.popupCanvas = canvas
	e.onTypedKey = canvas.OnTypedKey()
	e.onTypedRune = canvas.OnTypedRune()
	canvas.SetOnTypedKey(func(event *fyne.KeyEvent) {
		if !e.popupVisible() || canvas.Focused() == e {
			if e.onTypedKey != nil {
				e.onTypedKey(event)
			}
			return
		}
		e.TypedKey(event)
	})
	canvas.SetOnTypedRune(func(r rune) {
		if !e.popupVisible() || canvas.Focused() == e {
			if e.onTypedRune != nil {
				e.onTypedRune(r)
			}
			return
		}
		e.TypedRune(r)
	})
	e.installCanvasShortcuts(canvas)
}

func (e *pathAutocompleteEntry) releaseCanvasHandlers() {
	if e.popupCanvas == nil {
		return
	}
	e.releaseCanvasShortcuts()
	e.popupCanvas.SetOnTypedKey(e.onTypedKey)
	e.popupCanvas.SetOnTypedRune(e.onTypedRune)
	e.popupCanvas = nil
	e.onTypedKey = nil
	e.onTypedRune = nil
}

func (e *pathAutocompleteEntry) installCanvasShortcuts(canvas fyne.Canvas) {
	if canvas == nil {
		return
	}

	for _, shortcut := range e.canvasShortcuts() {
		handler := shortcut
		canvas.AddShortcut(handler, func(fyne.Shortcut) {
			e.TypedShortcut(handler)
		})
		e.popupShortcuts = append(e.popupShortcuts, handler)
	}
}

func (e *pathAutocompleteEntry) releaseCanvasShortcuts() {
	if e.popupCanvas == nil {
		e.popupShortcuts = nil
		return
	}
	for _, shortcut := range e.popupShortcuts {
		e.popupCanvas.RemoveShortcut(shortcut)
	}
	e.popupShortcuts = nil
}

func (e *pathAutocompleteEntry) canvasShortcuts() []fyne.Shortcut {
	moveWordModifier := fyne.KeyModifierShortcutDefault
	if runtime.GOOS == "darwin" {
		moveWordModifier = fyne.KeyModifierAlt
	}

	return []fyne.Shortcut{
		&desktop.CustomShortcut{KeyName: fyne.KeyLeft, Modifier: moveWordModifier},
		&desktop.CustomShortcut{KeyName: fyne.KeyLeft, Modifier: moveWordModifier | fyne.KeyModifierShift},
		&desktop.CustomShortcut{KeyName: fyne.KeyRight, Modifier: moveWordModifier},
		&desktop.CustomShortcut{KeyName: fyne.KeyRight, Modifier: moveWordModifier | fyne.KeyModifierShift},
		&desktop.CustomShortcut{KeyName: fyne.KeyBackspace, Modifier: moveWordModifier},
		&desktop.CustomShortcut{KeyName: fyne.KeyDelete, Modifier: moveWordModifier},
	}
}

func (e *pathAutocompleteEntry) moveSelection(delta int) {
	if len(e.suggestions) == 0 {
		return
	}

	index := e.selectedIndex()
	if index < 0 {
		if delta < 0 {
			index = len(e.suggestions) - 1
		} else {
			index = 0
		}
	} else {
		index += delta
		if index < 0 {
			index = 0
		}
		if index >= len(e.suggestions) {
			index = len(e.suggestions) - 1
		}
	}
	e.selectSuggestion(index)
}

func (e *pathAutocompleteEntry) selectSuggestion(index int) {
	if index < 0 || index >= len(e.suggestions) {
		return
	}
	e.selected = index
	e.refreshButtons()
	e.ensureSelectionVisible(index)
}

func (e *pathAutocompleteEntry) selectedIndex() int {
	return e.selected
}

func (e *pathAutocompleteEntry) highlightedIndex() int {
	if e.selected >= 0 {
		return e.selected
	}
	if len(e.suggestions) == 0 {
		return -1
	}
	return 0
}

// localSuggestions returns the suggestions available without a remote fetch.
func (e *pathAutocompleteEntry) localSuggestions(text string) []string {
	if e.localSuggest != nil {
		return e.localSuggest(text)
	}
	return filterMatchingPaths(e.recentPaths, text)
}

func (e *pathAutocompleteEntry) acceptSuggestion(index int) {
	value := e.suggestionAt(index)
	if value == "" {
		return
	}
	if e.applySuggestion != nil {
		value = e.applySuggestion(e.Text, value)
	}
	replaced := value != e.Text
	e.suppressChange = true
	e.SetText(value)
	e.suppressChange = false
	// A status about replaced text is stale. A recent path may not exist on the
	// server either, so look the new text up for its status.
	if replaced && e.status != nil {
		e.status("")
		e.scheduleRemoteFetch(value, true)
	}
	e.CursorRow = 0
	e.CursorColumn = utf8.RuneCountInString(value)
	e.Refresh()
	e.hidePopup()
}

func (e *pathAutocompleteEntry) refreshButtons() {
	if e.popupContent == nil {
		return
	}

	objects := make([]fyne.CanvasObject, 0, len(e.suggestions))
	e.buttons = make([]*widget.Button, 0, len(e.suggestions))
	for i, suggestion := range e.suggestions {
		index := i
		button := widget.NewButton(suggestion, func() {
			e.acceptSuggestion(index)
		})
		button.Alignment = widget.ButtonAlignLeading
		button.Importance = widget.LowImportance
		if i == e.selected {
			button.Importance = widget.HighImportance
		}
		e.buttons = append(e.buttons, button)
		objects = append(objects, button)
	}
	e.popupContent.Objects = objects
	e.popupContent.Refresh()
}

func (e *pathAutocompleteEntry) ensureSelectionVisible(index int) {
	if index < 0 || e.popupScroll == nil {
		return
	}

	rowHeight := e.rowHeight()
	top := float32(index) * rowHeight
	bottom := top + rowHeight
	visibleTop := e.popupScroll.Offset.Y
	visibleHeight := e.popupScroll.Size().Height
	if visibleHeight <= 0 {
		return
	}
	visibleBottom := visibleTop + visibleHeight

	switch {
	case top < visibleTop:
		e.popupScroll.ScrollToOffset(fyne.NewPos(0, top))
	case bottom > visibleBottom:
		e.popupScroll.ScrollToOffset(fyne.NewPos(0, bottom-visibleHeight))
	}
}

func (e *pathAutocompleteEntry) rowHeight() float32 {
	if len(e.buttons) > 0 {
		return e.buttons[0].MinSize().Height
	}
	return e.MinSize().Height
}

func (e *pathAutocompleteEntry) restoreFocus() {
	canvas := fyne.CurrentApp().Driver().CanvasForObject(e)
	if canvas == nil {
		return
	}
	fyne.Do(func() {
		if !e.popupVisible() {
			return
		}
		if canvas.Focused() != e {
			canvas.Focus(e)
		}
	})
}

func mergeAutocompleteSuggestions(query string, remote []string, recent []string) []string {
	return mergeUnique(remote, filterMatchingPaths(recent, query))
}

func filterMatchingPaths(paths []string, query string) []string {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return mergeUnique(paths, nil)
	}

	items := make([]string, 0, len(paths))
	for _, path := range paths {
		value := strings.TrimSpace(path)
		if value == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(value), query) {
			items = append(items, value)
		}
	}
	return mergeUnique(items, nil)
}

func minInt(a int, b int) int {
	if a < b {
		return a
	}
	return b
}
