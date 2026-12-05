package ui

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	appcore "github.com/skobkin/qbtremotego/internal/app"
	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/qbt"
	"github.com/skobkin/qbtremotego/internal/search"
)

const (
	searchIdleStatus    = "Press Enter to search. An empty query lists the newest torrents."
	searchListingFailed = "Could not list files: "
	searchMinNameSize   = 240
)

// searchBackend is the slice of the controller the search window needs.
type searchBackend interface {
	SearchProviders() []search.Provider
}

// searchColumn is one results column; key is the sort key it stands for and a
// zero width marks the column that takes the spare space.
type searchColumn struct {
	key   string
	label string
	width float32
}

var searchColumns = []searchColumn{
	{width: 48}, // the Add button
	{key: search.SortName, label: "Name"},
	{key: search.SortSize, label: "Size", width: 100},
	{key: search.SortFiles, label: "Files", width: 70},
	{key: search.SortDiscovered, label: "Discovered", width: 150},
}

// searchWindow searches the configured providers and sends results to the
// Add Torrent window.
type searchWindow struct {
	win       fyne.Window
	providers []search.Provider
	provider  search.Provider
	// settings are the search settings the results belong to.
	settings config.SearchConfig
	logger   *slog.Logger

	providerSelect *widget.Select
	queryEntry     *submitEntry
	table          *widget.Table
	files          *searchFileTree
	filesPane      fyne.CanvasObject
	status         *widget.Label
	statusScroll   *container.Scroll
	moreButton     *widget.Button
	tooltips       *hoverTooltipManager

	results []search.Result
	// query is the search the results came from; cursors only fit it.
	query      search.Query
	sort       string
	descending bool
	nextCursor string
	// generation tells responses of an earlier search apart.
	generation  int
	loadingMore bool
	// adding holds the results whose magnet link is being resolved.
	adding map[string]bool
	taps   rowTapSequencer

	// lifetime ends with the window, searchCtx with the current search.
	lifetime     context.Context
	endLifetime  context.CancelFunc
	searchCtx    context.Context
	cancelSearch context.CancelFunc

	// Seams so tests can drive the flow synchronously.
	run        func(work func(), done func())
	addTorrent func(magnet string)
	showError  func(err error)
}

// syncSearchAvailability shows the search button only while a provider is
// configured, and keeps an open search window in step with the settings.
func (a *application) syncSearchAvailability() {
	providers := a.controller.SearchProviders()
	if a.searchButton != nil {
		if len(providers) > 0 {
			a.searchButton.Show()
		} else {
			a.searchButton.Hide()
		}
	}

	w := a.searchWindow
	if w == nil {
		return
	}
	if len(providers) == 0 {
		w.win.Close()

		return
	}
	// Result IDs belong to one instance, so changed settings drop the results.
	if settings := a.controller.Config().Search; settings != w.settings {
		w.settings = settings
		w.setProviders(providers)
	}
}

func (a *application) openSearchWindow() {
	if a.searchWindow != nil {
		a.searchWindow.win.Show()
		a.searchWindow.win.RequestFocus()

		return
	}
	if len(a.controller.SearchProviders()) == 0 {
		return
	}

	w := newSearchWindow(a.fyApp, a.controller)
	w.settings = a.controller.Config().Search
	w.logger = a.logger
	w.addTorrent = func(magnet string) {
		a.openAddWindow(&appcore.AddDialogPrefill{
			SourceType:  qbt.SourceMagnet,
			MagnetLinks: []string{magnet},
		})
	}
	a.searchWindow = w
	w.win.SetOnClosed(func() {
		w.dispose()
		if a.searchWindow == w {
			a.searchWindow = nil
		}
	})
	w.win.Show()
	w.win.Canvas().Focus(w.queryEntry)
}

func newSearchWindow(fyApp fyne.App, backend searchBackend) *searchWindow {
	w := &searchWindow{adding: map[string]bool{}, logger: slog.Default()}
	w.lifetime, w.endLifetime = context.WithCancel(context.Background())
	w.run = func(work func(), done func()) {
		go func() {
			work()
			fyne.Do(done)
		}()
	}
	w.addTorrent = func(string) {}
	w.win = fyApp.NewWindow("Search torrents")
	w.win.Resize(fyne.NewSize(880, 620))
	w.showError = func(err error) { dialog.ShowError(err, w.win) }

	tooltipLayer := newTooltipOverlay()
	w.tooltips = newHoverTooltipManager(tooltipLayer)

	w.providerSelect = widget.NewSelect(nil, nil)
	w.providerSelect.OnChanged = func(string) {
		if index := w.providerSelect.SelectedIndex(); index >= 0 && index < len(w.providers) {
			w.useProvider(w.providers[index])
		}
	}
	w.queryEntry = newSubmitEntry(false, w.search, w.escape)
	w.queryEntry.SetPlaceHolder("Search torrents")
	w.queryEntry.OnSubmitted = func(string) { w.search() }
	searchButton := widget.NewButtonWithIcon("Search", theme.SearchIcon(), w.search)
	searchButton.Importance = widget.HighImportance
	top := container.NewBorder(nil, nil, w.providerSelect, searchButton, w.queryEntry)

	w.files = newSearchFileTree(func(work func(), done func()) { w.run(work, done) })
	w.files.view.onEscape = w.escape
	w.files.listed = w.filesListed
	w.filesPane = container.NewBorder(
		widget.NewLabelWithStyle("Files", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		nil, nil, nil, w.files.view)
	split := container.NewVSplit(w.buildResultsTable(), w.filesPane)
	split.SetOffset(0.65)

	w.status, w.statusScroll = newPinnedStatus()
	w.moreButton = widget.NewButton("Load more", w.loadMore)
	// The status is two rows tall; the button beside it keeps its own height.
	more := container.NewVBox(layout.NewSpacer(), w.moreButton)
	bottom := container.NewBorder(nil, nil, nil, more, w.statusScroll)

	content := container.NewBorder(top, bottom, nil, nil, split)
	w.win.SetContent(container.NewStack(content, tooltipLayer))
	// Focused widgets get the key instead, so they call escape themselves.
	w.win.Canvas().SetOnTypedKey(func(event *fyne.KeyEvent) {
		if event.Name == fyne.KeyEscape {
			w.escape()
		}
	})

	w.setProviders(backend.SearchProviders())

	return w
}

// escape closes the dialog or popup on top, or else the window.
func (w *searchWindow) escape() {
	if overlay := w.win.Canvas().Overlays().Top(); overlay != nil {
		w.win.Canvas().Overlays().Remove(overlay)

		return
	}
	w.win.Close()
}

// setStatus replaces the status text and shows it from its first line.
func (w *searchWindow) setStatus(text string) {
	w.status.SetText(text)
	w.statusScroll.ScrollToTop()
}

func (w *searchWindow) setProviders(providers []search.Provider) {
	w.providers = providers
	names := make([]string, 0, len(providers))
	selected := 0
	for index, provider := range providers {
		names = append(names, provider.Name())
		if w.provider != nil && provider.ID() == w.provider.ID() {
			selected = index
		}
	}
	w.providerSelect.Options = names
	if len(providers) > 1 {
		w.providerSelect.Show()
	} else {
		w.providerSelect.Hide()
	}
	if len(providers) == 0 {
		return
	}
	w.provider = nil
	w.providerSelect.Selected = names[selected]
	w.providerSelect.Refresh()
	w.useProvider(providers[selected])
}

// useProvider switches to a provider and forgets the previous results.
func (w *searchWindow) useProvider(provider search.Provider) {
	w.provider = provider
	caps := provider.Capabilities()
	w.sort, w.descending = caps.DefaultSort, false
	if field, ok := caps.Field(caps.DefaultSort); ok {
		w.descending = field.DefaultDescending
	}
	if _, ok := provider.(search.FileBrowser); ok {
		w.filesPane.Show()
	} else {
		w.filesPane.Hide()
	}
	// Result IDs belong to one instance: pending adds mean nothing to the next.
	w.adding = map[string]bool{}
	w.abandonSearch()
	w.clearResults()
	w.setStatus(searchIdleStatus)
}

// abandonSearch cancels the requests of the current search.
func (w *searchWindow) abandonSearch() {
	if w.cancelSearch != nil {
		w.cancelSearch()
	}
	w.searchCtx, w.cancelSearch = context.WithCancel(w.lifetime)
	w.generation++
	w.loadingMore = false
}

func (w *searchWindow) clearResults() {
	w.results, w.nextCursor = nil, ""
	w.taps.reset()
	w.files.reset()
	w.table.UnselectAll()
	w.table.ScrollToTop()
	w.table.Refresh()
	w.moreButton.Hide()
}

// refusal explains why the text cannot be searched for in the given order, or
// is empty.
func (w *searchWindow) refusal(key string, text string) string {
	caps := w.provider.Capabilities()
	// A query of ignored words alone lists the newest torrents, which would pass
	// for matches. An empty query asks for exactly those.
	if ignored, searchable := caps.IgnoredWords(text); len(ignored) > 0 && !searchable {
		return fmt.Sprintf("Search words need at least %d characters.", caps.MinQueryWord)
	}
	field, ok := caps.Field(key)
	if !ok || field.UsableWith(text) {
		return ""
	}

	return fmt.Sprintf("Sorting by %s needs a query word of at least %d characters.", field.Label, field.MinQueryWord)
}

// sortBy handles a tap on a column header: it searches again in the new order.
func (w *searchWindow) sortBy(key string) {
	field, ok := w.provider.Capabilities().Field(key)
	if !ok {
		return
	}
	if refusal := w.refusal(key, w.queryEntry.Text); refusal != "" {
		w.setStatus(refusal)

		return
	}
	if w.sort == key {
		w.descending = !w.descending
	} else {
		w.sort, w.descending = key, field.DefaultDescending
	}
	w.search()
}

// search starts a new search with the entry text and the current order.
func (w *searchWindow) search() {
	if w.provider == nil {
		return
	}
	text := strings.TrimSpace(w.queryEntry.Text)
	if refusal := w.refusal(w.sort, text); refusal != "" {
		w.setStatus(refusal)

		return
	}
	w.abandonSearch()
	w.clearResults()
	w.query = search.Query{Text: text, Sort: w.sort, Descending: w.descending}
	w.table.Refresh()
	w.setStatus("Searching…")
	w.fetch(w.query)
}

func (w *searchWindow) loadMore() {
	if w.loadingMore || w.nextCursor == "" {
		return
	}
	w.loadingMore = true
	w.moreButton.Disable()
	w.setStatus("Loading more…")
	query := w.query
	query.Cursor = w.nextCursor
	w.fetch(query)
}

// fetch requests one page and appends it to the results.
func (w *searchWindow) fetch(query search.Query) {
	provider, generation, ctx := w.provider, w.generation, w.searchCtx
	var page search.Page
	var err error
	w.run(func() {
		page, err = provider.Search(ctx, query)
	}, func() {
		if generation != w.generation {
			return
		}
		w.loadingMore = false
		w.moreButton.Enable()
		if err != nil {
			w.logger.Warn("torrent search failed", "provider", provider.ID(), "error", err)
			w.setStatus("Search failed: " + err.Error())

			return
		}
		w.results = append(w.results, page.Results...)
		w.nextCursor = page.NextCursor
		if w.nextCursor != "" {
			w.moreButton.Show()
		} else {
			w.moreButton.Hide()
		}
		w.table.Refresh()
		w.setStatus(w.summary())
	})
}

// summary describes the results, naming the words the provider ignored.
func (w *searchWindow) summary() string {
	text := searchSummary(len(w.results), w.nextCursor != "")
	ignored, _ := w.provider.Capabilities().IgnoredWords(w.query.Text)
	if len(ignored) == 0 {
		return text
	}

	return strings.TrimSuffix(text, ".") + "; ignored short words: " + strings.Join(ignored, " ")
}

// filesListed follows the directory listings of the file tree. The tree cuts a
// long error short, so the status line shows it in full.
func (w *searchWindow) filesListed(resultID string, dirPath string, err error) {
	if err != nil {
		w.logger.Warn("list torrent files", "provider", w.provider.ID(), "id", resultID, "dir", dirPath, "error", err)
		w.setStatus(searchListingFailed + err.Error())

		return
	}
	if strings.HasPrefix(w.status.Text, searchListingFailed) {
		w.setStatus(w.summary())
	}
}

func searchSummary(count int, more bool) string {
	switch {
	case more:
		return fmt.Sprintf("%d results, more available", count)
	case count == 0:
		return "No results."
	case count == 1:
		return "1 result"
	default:
		return fmt.Sprintf("%d results", count)
	}
}

// add resolves a result's magnet link and opens the Add Torrent window.
func (w *searchWindow) add(row int) {
	if row < 0 || row >= len(w.results) {
		return
	}
	result := w.results[row]
	// The set is replaced with the provider; this request stays with its own.
	adding := w.adding
	if adding[result.ID] {
		return
	}
	adding[result.ID] = true
	w.table.Refresh()

	provider, ctx := w.provider, w.lifetime
	var magnet string
	var err error
	w.run(func() {
		magnet, err = provider.MagnetURI(ctx, result)
	}, func() {
		delete(adding, result.ID)
		if ctx.Err() != nil {
			return
		}
		w.table.Refresh()
		if err != nil {
			w.logger.Warn("resolve magnet link", "provider", provider.ID(), "id", result.ID, "error", err)
			w.showError(fmt.Errorf("get the magnet link of %q: %w", result.Name, err))

			return
		}
		w.addTorrent(magnet)
	})
}

// rowTapped selects a result; a second tap in quick succession adds it.
func (w *searchWindow) rowTapped(row int) {
	if row < 0 || row >= len(w.results) {
		return
	}
	double := w.taps.record(w.results[row].ID, time.Now(), 0)
	w.table.Select(widget.TableCellID{Row: row, Col: 1})
	w.showFiles(row)
	if double {
		w.add(row)
	}
}

func (w *searchWindow) showFiles(row int) {
	browser, ok := w.provider.(search.FileBrowser)
	if !ok || row < 0 || row >= len(w.results) {
		return
	}
	w.files.show(browser, w.results[row].ID)
}

func (w *searchWindow) cellText(row int, column int) string {
	result := w.results[row]
	switch searchColumns[column].key {
	case search.SortName:
		return singleLine(result.Name)
	case search.SortSize:
		return appcore.HumanBytes(result.Size)
	case search.SortFiles:
		return strconv.Itoa(result.FileCount)
	case search.SortDiscovered:
		return result.Discovered.Local().Format("2006-01-02 15:04")
	default:
		return ""
	}
}

func (w *searchWindow) headerText(column searchColumn) string {
	if column.key == "" || column.key != w.sort {
		return column.label
	}
	if w.descending {
		return column.label + sortDescendingMarker
	}

	return column.label + sortAscendingMarker
}

// singleLine keeps a name from a stranger's torrent on one row: line breaks
// and other control characters become spaces.
func singleLine(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}

		return r
	}, text)
}

// searchCell is a results cell: text, or the Add button in the first column.
type searchCell struct {
	widget.BaseWidget
	label    *hoverLabel
	button   *buttonWithTooltip
	onTapped func()
}

func newSearchCell(tooltips *hoverTooltipManager) *searchCell {
	c := &searchCell{
		label:  newHoverCellLabel(tooltips),
		button: newButtonWithTooltip(tooltips, theme.ContentAddIcon(), "Add torrent", nil),
	}
	c.ExtendBaseWidget(c)

	return c
}

func (c *searchCell) Tapped(*fyne.PointEvent) {
	if c.onTapped != nil {
		c.onTapped()
	}
}

func (c *searchCell) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(container.NewStack(c.label, c.button))
}

func (w *searchWindow) updateCell(id widget.TableCellID, object fyne.CanvasObject) {
	if id.Row < 0 || id.Row >= len(w.results) || id.Col < 0 || id.Col >= len(searchColumns) {
		return
	}
	cell := object.(*searchCell)
	row := id.Row
	if id.Col == 0 {
		cell.onTapped = nil
		cell.label.Hide()
		cell.button.OnTapped = func() { w.add(row) }
		setWidgetEnabled(cell.button, !w.adding[w.results[row].ID])
		cell.button.Show()

		return
	}
	cell.onTapped = func() { w.rowTapped(row) }
	cell.button.Hide()
	text := w.cellText(row, id.Col)
	cell.label.SetText(text, text)
	cell.label.Show()
}

func (w *searchWindow) updateHeader(id widget.TableCellID, object fyne.CanvasObject) {
	if id.Col < 0 || id.Col >= len(searchColumns) {
		return
	}
	column := searchColumns[id.Col]
	cell := object.(*sortableHeaderCell)
	cell.onTapped = nil
	if w.provider != nil {
		if _, ok := w.provider.Capabilities().Field(column.key); ok {
			cell.onTapped = func() { w.sortBy(column.key) }
		}
	}
	cell.setText(w.headerText(column))
}

func (w *searchWindow) buildResultsTable() fyne.CanvasObject {
	w.table = widget.NewTable(
		func() (int, int) { return len(w.results), len(searchColumns) },
		func() fyne.CanvasObject { return newSearchCell(w.tooltips) },
		w.updateCell,
	)
	w.table.ShowHeaderRow = true
	w.table.CreateHeader = func() fyne.CanvasObject { return newSortableHeaderCell("", nil) }
	w.table.UpdateHeader = w.updateHeader
	w.table.OnSelected = func(id widget.TableCellID) { w.showFiles(id.Row) }
	for index, column := range searchColumns {
		if column.width > 0 {
			w.table.SetColumnWidth(index, column.width)
		}
	}

	return container.New(&searchTableLayout{table: w.table}, w.table)
}

// searchTableLayout gives the Name column whatever the other columns leave.
type searchTableLayout struct {
	table *widget.Table
	name  float32
}

func (l *searchTableLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	for _, object := range objects {
		object.Resize(size)
		object.Move(fyne.NewPos(0, 0))
	}
	spare := size.Width
	flexible := -1
	for index, column := range searchColumns {
		if column.width == 0 {
			flexible = index

			continue
		}
		spare -= column.width + theme.Padding()
	}
	spare = max(spare-theme.Padding()-theme.ScrollBarSize(), searchMinNameSize)
	if flexible >= 0 && spare != l.name {
		l.name = spare
		l.table.SetColumnWidth(flexible, spare)
	}
}

func (l *searchTableLayout) MinSize(objects []fyne.CanvasObject) fyne.Size {
	var size fyne.Size
	for _, object := range objects {
		size = size.Max(object.MinSize())
	}

	return size
}

// dispose cancels everything the window still has in flight.
func (w *searchWindow) dispose() {
	w.endLifetime()
	w.generation++
	w.files.reset()
}
