package ui

import (
	"context"
	"fmt"
	"strconv"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	appcore "github.com/skobkin/qbtremotego/internal/app"
	"github.com/skobkin/qbtremotego/internal/search"
)

// searchFileNode is one row of the file tree. Notes are the rows that are not
// files: loading, errors and the count of omitted entries.
type searchFileNode struct {
	entry    search.FileEntry
	note     bool
	loaded   bool
	loading  bool
	children []string
}

// escapeTree is a tree that handles Esc itself: a focused widget receives the
// keys instead of the window.
type escapeTree struct {
	widget.Tree
	onEscape func()
}

func (t *escapeTree) TypedKey(event *fyne.KeyEvent) {
	if event.Name == fyne.KeyEscape && t.onEscape != nil {
		t.onEscape()

		return
	}
	t.Tree.TypedKey(event)
}

// searchFileTree shows the files of one search result, loading a directory
// when it is first opened.
type searchFileTree struct {
	tree *widget.Tree
	// view is what goes into the layout: tree with its Esc handling.
	view *escapeTree
	// listed, when set, reports the outcome of each directory listing.
	listed func(resultID string, dirPath string, err error)
	// nodes is keyed by tree node ID; "" is the root.
	nodes    map[string]*searchFileNode
	browser  search.FileBrowser
	resultID string
	// generation tells listings of an earlier result apart.
	generation int
	ctx        context.Context
	cancel     context.CancelFunc
	run        func(work func(), done func())
}

func newSearchFileTree(run func(work func(), done func())) *searchFileTree {
	t := &searchFileTree{run: run}
	// Built by hand, not with widget.NewTree: the wrapper has to be the widget
	// Fyne knows, or the keys never reach it.
	t.view = &escapeTree{Tree: widget.Tree{
		ChildUIDs: t.children,
		IsBranch:  t.isBranch,
		CreateNode: func(bool) fyne.CanvasObject {
			name := widget.NewLabel("")
			name.Truncation = fyne.TextTruncateEllipsis

			return container.NewBorder(nil, nil, widget.NewIcon(theme.FileIcon()), widget.NewLabel(""), name)
		},
		UpdateNode: t.updateNode,
	}}
	t.view.ExtendBaseWidget(t.view)
	t.tree = &t.view.Tree
	t.tree.OnBranchOpened = t.load
	t.reset()

	return t
}

func (t *searchFileTree) children(uid string) []string {
	if node := t.nodes[uid]; node != nil {
		return node.children
	}

	return nil
}

func (t *searchFileTree) isBranch(uid string) bool {
	node := t.nodes[uid]

	return uid == "" || (node != nil && node.entry.IsDir)
}

func (t *searchFileTree) updateNode(uid string, _ bool, object fyne.CanvasObject) {
	node := t.nodes[uid]
	if node == nil {
		return
	}
	// Border containers keep the centre object first, then the sides.
	objects := object.(*fyne.Container).Objects
	name, icon, size := objects[0].(*widget.Label), objects[1].(*widget.Icon), objects[2].(*widget.Label)

	name.SetText(singleLine(node.entry.Name))
	switch {
	case node.note:
		icon.SetResource(theme.InfoIcon())
		size.SetText("")
	case node.entry.IsDir:
		icon.SetResource(theme.FolderIcon())
		size.SetText(appcore.HumanBytes(node.entry.Size))
	default:
		icon.SetResource(theme.FileIcon())
		size.SetText(appcore.HumanBytes(node.entry.Size))
	}
}

// reset empties the tree and abandons the listings in flight.
func (t *searchFileTree) reset() {
	if t.cancel != nil {
		t.cancel()
	}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	t.generation++
	t.browser, t.resultID = nil, ""
	t.nodes = map[string]*searchFileNode{"": {}}
	t.tree.CloseAllBranches()
	t.tree.UnselectAll()
	t.tree.ScrollToTop()
}

// show lists the root of a result. Showing the current result again only
// retries a failed listing.
func (t *searchFileTree) show(browser search.FileBrowser, resultID string) {
	if resultID != t.resultID {
		t.reset()
		t.browser, t.resultID = browser, resultID
		t.nodes[""] = &searchFileNode{entry: search.FileEntry{IsDir: true}}
	}
	t.load("")
}

// load fetches a directory unless it is already loaded or loading.
func (t *searchFileTree) load(uid string) {
	node := t.nodes[uid]
	if t.browser == nil || node == nil || !node.entry.IsDir || node.loaded || node.loading {
		return
	}
	node.loading = true
	t.setNote(uid, node, "Loading…")

	browser, resultID, dirPath := t.browser, t.resultID, node.entry.Path
	generation, ctx := t.generation, t.ctx
	var listing search.DirListing
	var err error
	t.run(func() {
		listing, err = browser.ListDir(ctx, resultID, dirPath)
	}, func() {
		if generation != t.generation {
			return
		}
		node.loading = false
		if t.listed != nil {
			t.listed(resultID, dirPath, err)
		}
		if err != nil {
			t.setNote(uid, node, searchListingFailed+err.Error())

			return
		}
		node.loaded = true
		node.children = make([]string, 0, len(listing.Entries)+1)
		for index, entry := range listing.Entries {
			child := uid + "/" + strconv.Itoa(index)
			t.nodes[child] = &searchFileNode{entry: entry}
			node.children = append(node.children, child)
		}
		if listing.Omitted > 0 {
			t.addNote(uid, node, "omitted", fmt.Sprintf("… %d more entries not shown", listing.Omitted))
		}
		t.tree.Refresh()
	})
}

// setNote replaces a directory's rows with a single note.
func (t *searchFileTree) setNote(uid string, node *searchFileNode, text string) {
	node.children = nil
	t.addNote(uid, node, "note", text)
	t.tree.Refresh()
}

func (t *searchFileTree) addNote(uid string, node *searchFileNode, suffix string, text string) {
	child := uid + "/" + suffix
	t.nodes[child] = &searchFileNode{entry: search.FileEntry{Name: text}, note: true}
	node.children = append(node.children, child)
}
