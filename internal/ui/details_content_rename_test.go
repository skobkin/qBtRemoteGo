package ui

import (
	"reflect"
	"strings"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"github.com/skobkin/qbtremotego/internal/qbt"
)

func TestContentRenamePath(t *testing.T) {
	tests := []struct {
		name    string
		oldPath string
		newName string
		want    string
		wantErr string
	}{
		{name: "root file", oldPath: "a.mkv", newName: "b.mkv", want: "b.mkv"},
		{name: "nested file", oldPath: "Show/S01/a.mkv", newName: "b.mkv", want: "Show/S01/b.mkv"},
		{name: "folder", oldPath: "Show/S01", newName: "Season 1", want: "Show/Season 1"},
		{name: "root folder", oldPath: "Show", newName: "Series", want: "Series"},
		{name: "trimmed name", oldPath: "dir/a.mkv", newName: "  b.mkv\t", want: "dir/b.mkv"},
		{name: "empty", oldPath: "dir/a.mkv", newName: "", wantErr: "name is required"},
		{name: "blank", oldPath: "dir/a.mkv", newName: "   ", wantErr: "name is required"},
		{name: "unchanged", oldPath: "dir/a.mkv", newName: "a.mkv", wantErr: "unchanged"},
		{name: "unchanged after trim", oldPath: "dir/a.mkv", newName: " a.mkv ", wantErr: "unchanged"},
		{name: "slash", oldPath: "dir/a.mkv", newName: "x/b.mkv", wantErr: "must not contain"},
		{name: "backslash", oldPath: "dir/a.mkv", newName: `x\b.mkv`, wantErr: "must not contain"},
		{name: "dot", oldPath: "dir/a.mkv", newName: ".", wantErr: "invalid name"},
		{name: "dot dot", oldPath: "dir/a.mkv", newName: "..", wantErr: "invalid name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := contentRenamePath(tc.oldPath, tc.newName)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v (path %q)", tc.wantErr, err, got)
				}

				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("expected %q, got %q", tc.want, got)
			}
		})
	}
}

func TestRemapContentExpanded(t *testing.T) {
	t.Run("folder and descendants", func(t *testing.T) {
		expanded := map[string]bool{
			"foo":       true,
			"foo/bar":   true,
			"foo/baz":   false,
			"foobar":    true,
			"foobar/x":  true,
			"other":     true,
			"other/foo": true,
		}
		remapContentExpanded(expanded, "foo", "renamed")
		want := map[string]bool{
			// old keys are kept
			"foo":       true,
			"foo/bar":   true,
			"foo/baz":   false,
			"foobar":    true,
			"foobar/x":  true,
			"other":     true,
			"other/foo": true,
			// new keys
			"renamed":     true,
			"renamed/bar": true,
			"renamed/baz": false,
		}
		if !reflect.DeepEqual(expanded, want) {
			t.Fatalf("unexpected state:\n got %v\nwant %v", expanded, want)
		}
	})

	t.Run("nested folder", func(t *testing.T) {
		expanded := map[string]bool{"a": true, "a/b": true, "a/b/c": true}
		remapContentExpanded(expanded, "a/b", "a/z")
		if !expanded["a/z"] || !expanded["a/z/c"] || !expanded["a/b"] || !expanded["a/b/c"] {
			t.Fatalf("unexpected state: %v", expanded)
		}
		if len(expanded) != 5 {
			t.Fatalf("unexpected state: %v", expanded)
		}
	})

	t.Run("nil map", func(t *testing.T) {
		remapContentExpanded(nil, "a", "b")
	})
}

func TestNewContentRenameTarget(t *testing.T) {
	tree := buildContentTree([]qbt.TorrentFile{
		{Name: "Show/S01/a.mkv", Size: 1},
		{Name: "single.bin", Size: 1},
	})
	var folder, nested, root *contentNode
	for _, child := range tree.root.children {
		switch child.name {
		case "Show":
			folder = child.children[0]
			nested = folder.children[0]
		case "single.bin":
			root = child
		}
	}
	if folder == nil || nested == nil || root == nil {
		t.Fatalf("tree not built as expected")
	}

	tests := []struct {
		name string
		node *contentNode
		want contentRenameTarget
	}{
		{
			name: "folder uses node path",
			node: folder,
			want: contentRenameTarget{hash: "h", oldPath: "Show/S01", name: "S01", isDir: true},
		},
		{
			name: "file uses file name",
			node: nested,
			want: contentRenameTarget{hash: "h", oldPath: "Show/S01/a.mkv", name: "a.mkv"},
		},
		{
			name: "root file",
			node: root,
			want: contentRenameTarget{hash: "h", oldPath: "single.bin", name: "single.bin"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := newContentRenameTarget("h", tc.node); got != tc.want {
				t.Fatalf("expected %+v, got %+v", tc.want, got)
			}
		})
	}

	// A file keeps the server's exact string even when the tree path is cleaned:
	// buildContentTree trims the leading slash, so node.path differs from it.
	const serverName = "/dir/ a.bin "
	odd := buildContentTree([]qbt.TorrentFile{{Name: serverName, Size: 1}}).root.children[0].children[0]
	if odd.path == serverName {
		t.Fatalf("test needs a name the tree cleans, got path %q", odd.path)
	}
	if got := newContentRenameTarget("h", odd); got.oldPath != serverName {
		t.Fatalf("expected exact server name %q, got %q", serverName, got.oldPath)
	}
}

func TestDetailsContentRowTappedSecondaryWithoutRowDoesNotPanic(t *testing.T) {
	test.NewTempApp(t)

	app := newTestApplication(t)
	row := newDetailsContentRow(app)
	row.TappedSecondary(&fyne.PointEvent{})
	row.current = &contentVisibleRow{}
	row.TappedSecondary(&fyne.PointEvent{})
}

func TestDetailsContentRowTappedSelectsRow(t *testing.T) {
	test.NewTempApp(t)

	app := newTestApplication(t)
	row := newDetailsContentRow(app)
	row.Tapped(&fyne.PointEvent{}) // no selectRow: must not panic

	var selected []int
	row.selectRow = func(id int) { selected = append(selected, id) }
	row.id = 3
	row.Tapped(&fyne.PointEvent{})
	if !reflect.DeepEqual(selected, []int{3}) {
		t.Fatalf("expected row 3 selected, got %v", selected)
	}
}

// TestDetailsContentListWiresRowSelection drives the real list callbacks: a
// tap on a bound row must select that row's list item, which only works if the
// create callback injects selectRow and the update callback sets the index.
func TestDetailsContentListWiresRowSelection(t *testing.T) {
	test.NewTempApp(t)

	app := newTestApplication(t)
	view := newDetailsContentTabView(app)
	view.rows = []*contentVisibleRow{{node: &contentNode{name: "a"}}, {node: &contentNode{name: "b"}}}
	view.list.Refresh()

	row := view.list.CreateItem().(*detailsContentRow)
	view.list.UpdateItem(1, row)

	var selected []widget.ListItemID
	view.list.OnSelected = func(id widget.ListItemID) { selected = append(selected, id) }
	row.Tapped(&fyne.PointEvent{})
	if !reflect.DeepEqual(selected, []widget.ListItemID{1}) {
		t.Fatalf("expected list item 1 selected, got %v", selected)
	}
}

// TestDetailsContentListArrowKeysStartAtTappedRow checks that keyboard
// navigation continues from the clicked row, not from an earlier highlight.
func TestDetailsContentListArrowKeysStartAtTappedRow(t *testing.T) {
	test.NewTempApp(t)

	app := newTestApplication(t)
	view := newDetailsContentTabView(app)
	for _, name := range []string{"a", "b", "c", "d"} {
		view.rows = append(view.rows, &contentVisibleRow{node: &contentNode{name: name}})
	}
	window := test.NewWindow(view.list)
	defer window.Close()
	window.Resize(fyne.NewSize(700, 400))

	row := view.list.CreateItem().(*detailsContentRow)
	view.list.UpdateItem(2, row)
	row.Tapped(&fyne.PointEvent{})
	if window.Canvas().Focused() != view.list {
		t.Fatal("tapping a row did not focus the list")
	}

	var highlighted []widget.ListItemID
	view.list.OnHighlighted = func(id widget.ListItemID) { highlighted = append(highlighted, id) }
	view.list.TypedKey(&fyne.KeyEvent{Name: fyne.KeyDown})
	if !reflect.DeepEqual(highlighted, []widget.ListItemID{3}) {
		t.Fatalf("Down after tapping row 2 highlighted %v, want [3]", highlighted)
	}
}
