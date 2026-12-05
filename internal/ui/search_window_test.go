package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/search"
	"github.com/skobkin/qbtremotego/internal/search/magnetico"
)

// fakeSearchProvider records queries and answers them from its fields.
type fakeSearchProvider struct {
	queries []search.Query
	pages   map[string]search.Page // by cursor
	err     error
	dirs    map[string]search.DirListing // by dir path
	listed  []string
	magnets []string
}

func (p *fakeSearchProvider) ID() string                        { return "fake" }
func (p *fakeSearchProvider) Name() string                      { return "Fake" }
func (p *fakeSearchProvider) Capabilities() search.Capabilities { return magnetico.Capabilities() }

func (p *fakeSearchProvider) Search(_ context.Context, query search.Query) (search.Page, error) {
	p.queries = append(p.queries, query)

	return p.pages[query.Cursor], p.err
}

func (p *fakeSearchProvider) MagnetURI(_ context.Context, result search.Result) (string, error) {
	p.magnets = append(p.magnets, result.ID)

	return "magnet:?xt=urn:btih:" + result.ID, p.err
}

func (p *fakeSearchProvider) ListDir(_ context.Context, resultID string, dirPath string) (search.DirListing, error) {
	p.listed = append(p.listed, resultID+":"+dirPath)

	return p.dirs[dirPath], p.err
}

// plainSearchProvider cannot list files.
type plainSearchProvider struct{ search.Provider }

type fakeSearchBackend []search.Provider

func (b fakeSearchBackend) SearchProviders() []search.Provider { return b }

type searchHarness struct {
	*searchWindow
	added  []string
	errors []error
	// queued holds work not yet run when deferred is set.
	queued   []func()
	deferred bool
}

func newSearchHarness(t *testing.T, providers ...search.Provider) *searchHarness {
	t.Helper()
	h := &searchHarness{}
	h.searchWindow = newSearchWindow(test.NewTempApp(t), fakeSearchBackend(providers))
	h.run = func(work func(), done func()) {
		step := func() { work(); done() }
		if h.deferred {
			h.queued = append(h.queued, step)

			return
		}
		step()
	}
	h.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	h.addTorrent = func(magnet string) { h.added = append(h.added, magnet) }
	h.showError = func(err error) { h.errors = append(h.errors, err) }
	t.Cleanup(h.win.Close)

	return h
}

func resultsNamed(names ...string) []search.Result {
	out := make([]search.Result, 0, len(names))
	for _, name := range names {
		out = append(out, search.Result{
			ID: name, Name: name, Size: 2048, FileCount: 2,
			Discovered: time.Date(2026, 1, 2, 3, 4, 0, 0, time.Local),
		})
	}

	return out
}

func resultNames(w *searchWindow) string {
	names := make([]string, 0, len(w.results))
	for _, result := range w.results {
		names = append(names, result.Name)
	}

	return strings.Join(names, ",")
}

func TestSearchWindowSearchesAndLoadsMore(t *testing.T) {
	provider := &fakeSearchProvider{pages: map[string]search.Page{
		"":   {Results: resultsNamed("a", "b"), NextCursor: "p2"},
		"p2": {Results: resultsNamed("c")},
	}}
	h := newSearchHarness(t, provider)
	if h.providerSelect.Visible() {
		t.Fatal("a single provider needs no selector")
	}
	if h.moreButton.Visible() {
		t.Fatal("nothing to load before a search")
	}

	h.queryEntry.SetText(" linux ")
	h.queryEntry.OnSubmitted(h.queryEntry.Text)

	want := search.Query{Text: "linux", Sort: search.SortDiscovered, Descending: true}
	if len(provider.queries) != 1 || provider.queries[0] != want {
		t.Fatalf("queries = %#v", provider.queries)
	}
	if resultNames(h.searchWindow) != "a,b" || !h.moreButton.Visible() {
		t.Fatalf("results = %s", resultNames(h.searchWindow))
	}

	// The cursor belongs to the search that produced it, not to the entry.
	h.queryEntry.SetText("edited")
	test.Tap(h.moreButton)

	want.Cursor = "p2"
	if provider.queries[1] != want {
		t.Fatalf("load more query = %#v", provider.queries[1])
	}
	if resultNames(h.searchWindow) != "a,b,c" || h.moreButton.Visible() {
		t.Fatalf("results = %s", resultNames(h.searchWindow))
	}
	if h.status.Text != "3 results" {
		t.Fatalf("status = %q", h.status.Text)
	}
}

func TestSearchWindowReportsEmptyAndFailedSearches(t *testing.T) {
	provider := &fakeSearchProvider{}
	h := newSearchHarness(t, provider)

	h.search()
	if h.status.Text != "No results." {
		t.Fatalf("status = %q", h.status.Text)
	}

	provider.err = errors.New("magnetico-web: invalid or expired API token")
	h.search()
	if !strings.Contains(h.status.Text, "invalid or expired API token") {
		t.Fatalf("status = %q", h.status.Text)
	}
}

func TestSearchWindowSortsByHeader(t *testing.T) {
	provider := &fakeSearchProvider{}
	h := newSearchHarness(t, provider)

	steps := []struct {
		column string
		query  string
		sort   string
		desc   bool
		sent   bool
	}{
		{column: search.SortSize, sort: search.SortSize, desc: true, sent: true},
		{column: search.SortSize, sort: search.SortSize, desc: false, sent: true},
		{column: search.SortFiles, sort: search.SortSize, desc: false}, // not offered by the provider
		{column: search.SortName, sort: search.SortSize, desc: false},  // no usable word
		{column: search.SortName, query: "linux", sort: search.SortName, desc: false, sent: true},
		{column: search.SortDiscovered, query: "linux", sort: search.SortDiscovered, desc: true, sent: true},
	}
	for index, step := range steps {
		sent := len(provider.queries)
		h.queryEntry.SetText(step.query)
		h.sortBy(step.column)

		if h.sort != step.sort || h.descending != step.desc {
			t.Fatalf("step %d: sort = %s desc=%v", index, h.sort, h.descending)
		}
		if got := len(provider.queries) > sent; got != step.sent {
			t.Fatalf("step %d: request sent = %v, want %v", index, got, step.sent)
		}
	}
}

func TestSearchWindowNameSortNeedsAWord(t *testing.T) {
	provider := &fakeSearchProvider{}
	h := newSearchHarness(t, provider)
	h.queryEntry.SetText("linux")
	h.sortBy(search.SortName)

	h.queryEntry.SetText("ab")
	h.search()

	if len(provider.queries) != 1 {
		t.Fatalf("queries = %#v", provider.queries)
	}
	if !strings.Contains(h.status.Text, "at least 3 characters") {
		t.Fatalf("status = %q", h.status.Text)
	}
}

// A query of ignored words alone would list the newest torrents as if they
// matched.
func TestSearchWindowRefusesShortWordsOnly(t *testing.T) {
	provider := &fakeSearchProvider{}
	h := newSearchHarness(t, provider)

	h.queryEntry.SetText("4K")
	h.search()
	h.sortBy(search.SortSize)

	if len(provider.queries) != 0 || !strings.Contains(h.status.Text, "at least 3 characters") {
		t.Fatalf("queries = %#v, status = %q", provider.queries, h.status.Text)
	}

	h.queryEntry.SetText("ubuntu 24")
	h.search()

	if len(provider.queries) != 1 || h.status.Text != "No results; ignored short words: 24" {
		t.Fatalf("queries = %#v, status = %q", provider.queries, h.status.Text)
	}
}

func TestSearchWindowLongStatusKeepsTheHeight(t *testing.T) {
	provider := &fakeSearchProvider{}
	h := newSearchHarness(t, provider)
	h.win.Resize(fyne.NewSize(880, 620))
	h.search()
	before := h.win.Content().MinSize().Height

	provider.err = errors.New(strings.Repeat("the instance refused the request ", 100))
	h.search()

	if after := h.win.Content().MinSize().Height; after != before {
		t.Fatalf("minimum height %v became %v", before, after)
	}
}

// pressKey delivers a key as the desktop driver does: to the focused widget,
// and to the window only when nothing has focus.
func pressKey(c fyne.Canvas, name fyne.KeyName) {
	event := &fyne.KeyEvent{Name: name}
	if focused := c.Focused(); focused != nil {
		focused.TypedKey(event)

		return
	}
	if handler := c.OnTypedKey(); handler != nil {
		handler(event)
	}
}

// closeSpy records a close request; the harness closes the window itself.
type closeSpy struct {
	fyne.Window
	closed bool
}

func (s *closeSpy) Close() { s.closed = true }

func TestSearchWindowEscClosesFromTheQueryField(t *testing.T) {
	h := newSearchHarness(t, &fakeSearchProvider{})
	spy := &closeSpy{Window: h.win}
	h.win = spy
	h.win.Canvas().Focus(h.queryEntry)

	pressKey(h.win.Canvas(), fyne.KeyEscape)

	if !spy.closed {
		t.Fatal("Esc did not close the window")
	}
}

// Tapping the file tree focuses it, so Esc goes to the tree.
func TestSearchWindowEscClosesFromTheFileTree(t *testing.T) {
	provider := &fakeSearchProvider{
		pages: map[string]search.Page{"": {Results: resultsNamed("a")}},
		dirs:  map[string]search.DirListing{"": {Entries: []search.FileEntry{{Name: "f"}}}},
	}
	h := newSearchHarness(t, provider)
	spy := &closeSpy{Window: h.win}
	h.win = spy
	h.win.Resize(fyne.NewSize(880, 620))
	h.search()
	h.showFiles(0)
	position := fyne.CurrentApp().Driver().AbsolutePositionForObject(h.files.view)
	test.TapCanvas(h.win.Canvas(), position.AddXY(40, 12))
	if h.win.Canvas().Focused() != fyne.Focusable(h.files.view) {
		t.Fatalf("focused = %#v", h.win.Canvas().Focused())
	}

	pressKey(h.win.Canvas(), fyne.KeyEscape)

	if !spy.closed {
		t.Fatal("Esc did not close the window")
	}
}

func TestSearchWindowReportsFailedFileListings(t *testing.T) {
	provider := &fakeSearchProvider{
		pages: map[string]search.Page{"": {Results: resultsNamed("a")}},
		dirs:  map[string]search.DirListing{"": {Entries: []search.FileEntry{{Name: "f"}}}},
	}
	h := newSearchHarness(t, provider)
	var logged strings.Builder
	h.logger = slog.New(slog.NewTextHandler(&logged, nil))
	h.search()

	provider.err = errors.New("temporarily unavailable")
	h.showFiles(0)

	if h.status.Text != "Could not list files: temporarily unavailable" {
		t.Fatalf("status = %q", h.status.Text)
	}
	if !strings.Contains(logged.String(), "list torrent files") {
		t.Fatalf("log = %q", logged.String())
	}

	provider.err = nil
	h.showFiles(0)

	if h.status.Text != "1 result" {
		t.Fatalf("status after a retry = %q", h.status.Text)
	}
}

// Result IDs belong to one instance, so another one's result must not look busy.
func TestSearchWindowForgetsPendingAddsWithTheProvider(t *testing.T) {
	provider := &fakeSearchProvider{pages: map[string]search.Page{"": {Results: resultsNamed("a")}}}
	h := newSearchHarness(t, provider)
	h.search()
	h.deferred = true
	h.add(0)

	h.useProvider(provider) // as after a settings change
	h.deferred = false
	h.search()
	h.deferred = true
	h.add(0)

	if len(h.queued) != 2 {
		t.Fatalf("queued = %d, want 2", len(h.queued))
	}
	// The first request, finishing late, does not release the second.
	h.queued[0]()
	h.add(0)
	if len(h.queued) != 2 {
		t.Fatalf("queued = %d, want 2", len(h.queued))
	}
}

func TestSearchWindowDropsStaleResponses(t *testing.T) {
	provider := &fakeSearchProvider{pages: map[string]search.Page{"": {Results: resultsNamed("a")}}}
	h := newSearchHarness(t, provider)
	h.deferred = true

	h.queryEntry.SetText("old")
	h.search()
	h.queryEntry.SetText("new")
	h.search()

	provider.pages[""] = search.Page{Results: resultsNamed("new")}
	h.queued[1]()
	provider.pages[""] = search.Page{Results: resultsNamed("old")}
	h.queued[0]()

	if resultNames(h.searchWindow) != "new" {
		t.Fatalf("results = %s", resultNames(h.searchWindow))
	}
}

func TestSearchWindowAddsResult(t *testing.T) {
	provider := &fakeSearchProvider{pages: map[string]search.Page{"": {Results: resultsNamed("a", "b")}}}
	h := newSearchHarness(t, provider)
	h.search()

	h.deferred = true
	h.add(1)
	h.add(1) // already being resolved
	if len(h.queued) != 1 {
		t.Fatalf("queued = %d, want 1", len(h.queued))
	}
	h.queued[0]()
	if !slices.Equal(h.added, []string{"magnet:?xt=urn:btih:b"}) {
		t.Fatalf("added = %v", h.added)
	}

	h.deferred = false
	provider.err = errors.New("rate limit reached")
	h.add(0)
	if len(h.added) != 1 || len(h.errors) != 1 {
		t.Fatalf("added = %v, errors = %v", h.added, h.errors)
	}
}

func TestSearchWindowDoubleTapAdds(t *testing.T) {
	provider := &fakeSearchProvider{pages: map[string]search.Page{"": {Results: resultsNamed("a", "b")}}}
	h := newSearchHarness(t, provider)
	h.search()

	h.rowTapped(0)
	h.rowTapped(1)
	if len(h.added) != 0 {
		t.Fatalf("single taps added %v", h.added)
	}
	h.rowTapped(1)
	if !slices.Equal(h.added, []string{"magnet:?xt=urn:btih:b"}) {
		t.Fatalf("added = %v", h.added)
	}
}

func TestSearchWindowCellContents(t *testing.T) {
	provider := &fakeSearchProvider{pages: map[string]search.Page{"": {Results: resultsNamed("a")}}}
	h := newSearchHarness(t, provider)
	h.search()

	var got []string
	for column := 1; column < len(searchColumns); column++ {
		got = append(got, h.cellText(0, column))
	}
	want := []string{"a", "2.0 KiB", "2", "2026-01-02 03:04"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cells = %q, want %q", got, want)
	}
	if got := h.headerText(searchColumns[4]); got != "Discovered"+sortDescendingMarker {
		t.Fatalf("header = %q", got)
	}
}

func TestSingleLine(t *testing.T) {
	if got := singleLine("a\nb\r\tc\u2028d é"); got != "a b  c d é" {
		t.Fatalf("singleLine = %q", got)
	}
}

func TestSearchWindowFileTree(t *testing.T) {
	provider := &fakeSearchProvider{
		pages: map[string]search.Page{"": {Results: resultsNamed("a", "b")}},
		dirs: map[string]search.DirListing{
			"": {Entries: []search.FileEntry{
				{Name: "docs", IsDir: true, Path: "0", Size: 10},
				{Name: "image.iso", Size: 2048},
			}},
			"0": {Entries: []search.FileEntry{{Name: "readme", Size: 10}}, Omitted: 3},
		},
	}
	h := newSearchHarness(t, provider)
	h.search()
	h.rowTapped(0)

	labels := func(uid string) []string {
		var out []string
		for _, child := range h.files.children(uid) {
			out = append(out, h.files.nodes[child].entry.Name)
		}

		return out
	}
	if got := labels(""); !slices.Equal(got, []string{"docs", "image.iso"}) {
		t.Fatalf("root = %v", got)
	}
	dir := h.files.children("")[0]
	if !h.files.isBranch(dir) || h.files.isBranch(h.files.children("")[1]) {
		t.Fatal("only directories are branches")
	}
	if len(provider.listed) != 1 {
		t.Fatalf("directories load only when opened: %v", provider.listed)
	}

	h.files.tree.OpenBranch(dir)
	h.files.tree.CloseBranch(dir)
	h.files.tree.OpenBranch(dir)

	if !slices.Equal(provider.listed, []string{"a:", "a:0"}) {
		t.Fatalf("listed = %v", provider.listed)
	}
	if got := labels(dir); !slices.Equal(got, []string{"readme", "… 3 more entries not shown"}) {
		t.Fatalf("directory = %v", got)
	}

	// A rendered node shows the name and the size.
	node := h.files.tree.CreateNode(false)
	h.files.tree.UpdateNode(h.files.children(dir)[0], false, node)
	var texts []string
	for _, object := range node.(*fyne.Container).Objects {
		if label, ok := object.(*widget.Label); ok {
			texts = append(texts, label.Text)
		}
	}
	if !slices.Equal(texts, []string{"readme", "10 B"}) {
		t.Fatalf("node texts = %q", texts)
	}

	h.rowTapped(1)
	if provider.listed[len(provider.listed)-1] != "b:" || h.files.tree.IsBranchOpen(dir) {
		t.Fatalf("another result should reset the tree: %v", provider.listed)
	}
}

func TestSearchWindowFileTreeRetriesAndDropsStale(t *testing.T) {
	provider := &fakeSearchProvider{
		pages: map[string]search.Page{"": {Results: resultsNamed("a", "b")}},
		dirs:  map[string]search.DirListing{"": {Entries: []search.FileEntry{{Name: "f"}}}},
	}
	h := newSearchHarness(t, provider)
	h.search()

	h.deferred = true
	h.rowTapped(0)
	h.rowTapped(1)
	h.queued[0]() // the first result's listing arrives late
	if node := h.files.nodes[""]; node.loaded {
		t.Fatal("a stale listing was applied")
	}

	provider.err = errors.New("temporarily unavailable")
	h.queued[1]()
	children := h.files.children("")
	if len(children) != 1 || !strings.Contains(h.files.nodes[children[0]].entry.Name, "temporarily unavailable") {
		t.Fatalf("expected the error in the tree, got %v", children)
	}

	provider.err = nil
	h.deferred = false
	h.rowTapped(0)
	if got := h.files.nodes[h.files.children("")[0]].entry.Name; got != "f" {
		t.Fatalf("root = %q", got)
	}
}

func TestSearchWindowHidesFilesWithoutBrowser(t *testing.T) {
	h := newSearchHarness(t, plainSearchProvider{&fakeSearchProvider{}})

	if h.filesPane.Visible() {
		t.Fatal("expected no file pane")
	}
}

func TestSearchButtonFollowsConfiguration(t *testing.T) {
	app := newTorrentTableTestApp(t)
	if app.searchButton.Visible() {
		t.Fatal("search is offered with no provider configured")
	}

	settings := config.SearchConfig{Magnetico: config.MagneticoConfig{
		Enabled: true, BaseURL: "https://m.example", TokenStorage: config.CredentialStorageNone,
	}}
	save := func() {
		if err := app.controller.SaveSearchSettings(context.Background(), settings, "mgt_a"); err != nil {
			t.Fatalf("save: %v", err)
		}
		app.syncSearchAvailability()
	}
	save()
	if !app.searchButton.Visible() {
		t.Fatal("search button hidden with a configured provider")
	}

	test.Tap(app.searchButton)
	if app.searchWindow == nil {
		t.Fatal("expected the search window to open")
	}
	opened := app.searchWindow
	test.Tap(app.searchButton)
	if app.searchWindow != opened {
		t.Fatal("the search window is single-instance")
	}

	settings.Magnetico.Enabled = false
	save()
	if app.searchButton.Visible() || app.searchWindow != nil {
		t.Fatal("disabling the integration should hide the button and close the window")
	}
}
