package ui

import (
	"errors"
	"strings"
	"testing"

	appcore "github.com/skobkin/qbtremotego/internal/app"
	"github.com/skobkin/qbtremotego/internal/qbt"
)

const (
	linkA = "magnet:?xt=urn:btih:aaa"
	linkB = "magnet:?xt=urn:btih:bbb"
	linkC = "magnet:?xt=urn:btih:ccc"
)

func duplicateLink(link, name string) appcore.SkippedLink {
	return appcore.SkippedLink{Link: link, Duplicate: true, Name: name}
}

func TestDescribeAddOutcome(t *testing.T) {
	long := strings.Repeat("я", 60)

	tests := []struct {
		name    string
		outcome appcore.AddOutcome
		source  qbt.SourceType
		current string
		want    addResultView
	}{
		{
			name:    "everything added",
			outcome: appcore.AddOutcome{Added: 2},
			want:    addResultView{close: true},
		},
		{
			name:    "duplicate",
			outcome: appcore.AddOutcome{Skipped: []appcore.SkippedLink{duplicateLink(linkA, "Debian 13")}},
			want:    addResultView{status: "Already on the server: Debian 13.", links: linkA},
		},
		{
			name: "mixed keeps only the skipped links, in order",
			outcome: appcore.AddOutcome{Added: 2, Skipped: []appcore.SkippedLink{
				{Link: linkB},
				duplicateLink(linkA, "Debian 13"),
			}},
			want: addResultView{
				status: "Added 2. Already on the server: Debian 13. Not added: qBittorrent rejected 1 link.",
				links:  linkB + "\n" + linkA,
			},
		},
		{
			name:    "rejected",
			outcome: appcore.AddOutcome{Skipped: []appcore.SkippedLink{{Link: linkA}, {Link: linkB}}},
			want:    addResultView{status: "Not added: qBittorrent rejected 2 links.", links: linkA + "\n" + linkB},
		},
		{
			name: "many and repeated names",
			outcome: appcore.AddOutcome{Skipped: []appcore.SkippedLink{
				duplicateLink(linkA, "One"), duplicateLink(linkA, "One"), duplicateLink(linkB, "Two"),
				duplicateLink(linkC, "Three"), duplicateLink(linkC, "Four"),
			}},
			want: addResultView{
				status: "Already on the server: One, Two and 2 more.",
				links:  strings.Join([]string{linkA, linkA, linkB, linkC, linkC}, "\n"),
			},
		},
		{
			name:    "long name is shortened",
			outcome: appcore.AddOutcome{Skipped: []appcore.SkippedLink{duplicateLink(linkA, long)}},
			want:    addResultView{status: "Already on the server: " + strings.Repeat("я", 39) + "….", links: linkA},
		},
		{
			name:    "field edited meanwhile is left alone",
			outcome: appcore.AddOutcome{Skipped: []appcore.SkippedLink{duplicateLink(linkA, "One")}},
			current: linkC,
			want:    addResultView{status: "Already on the server: One.", links: linkC},
		},
		{
			name:    "torrent file",
			source:  qbt.SourceTorrentFile,
			outcome: appcore.AddOutcome{Skipped: []appcore.SkippedLink{{Link: "/tmp/a.torrent"}}},
			want:    addResultView{status: "Not added: this torrent is probably already on the server.", links: "submitted"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := tt.source
			if source == "" {
				source = qbt.SourceMagnet
			}
			current := tt.current
			if current == "" {
				current = "submitted"
			}

			got := describeAddOutcome(tt.outcome, source, "submitted", current)
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func openAddDialogForOutcome(t *testing.T) (*application, *addTorrentDialog, appcore.AddDialogData) {
	t.Helper()

	app := newTorrentTableTestApp(t)
	d := app.openAddWindowWith(&appcore.AddDialogPrefill{
		SourceType:  qbt.SourceMagnet,
		MagnetLinks: []string{linkA, linkB},
	}, addWindowOptions{})
	// The test driver panics when a window is closed twice.
	t.Cleanup(func() {
		if !d.closed.Load() {
			d.win.Close()
		}
	})

	return app, d, appcore.AddDialogData{SourceType: qbt.SourceMagnet, MagnetText: d.magnetEntry.Text}
}

func TestFinishAddKeepsDialogForSkippedLinks(t *testing.T) {
	app, d, request := openAddDialogForOutcome(t)
	d.submit.Disable()

	app.finishAdd(d, request, appcore.AddOutcome{
		Added:   1,
		Skipped: []appcore.SkippedLink{duplicateLink(linkA, "Debian 13")},
	}, nil)

	if d.closed.Load() {
		t.Fatal("dialog closed, want it open")
	}
	if d.magnetEntry.Text != linkA {
		t.Fatalf("links = %q, want only the skipped one", d.magnetEntry.Text)
	}
	if want := "Added 1. Already on the server: Debian 13."; d.status.Text != want {
		t.Fatalf("status = %q, want %q", d.status.Text, want)
	}
	if d.submit.Disabled() {
		t.Fatal("Add button still disabled")
	}
}

func TestFinishAddClosesAndReportsErrors(t *testing.T) {
	app, d, request := openAddDialogForOutcome(t)

	app.finishAdd(d, request, appcore.AddOutcome{}, errors.New("boom"))
	if d.closed.Load() || d.status.Text != "Add torrent failed: boom" {
		t.Fatalf("closed = %v, status = %q", d.closed.Load(), d.status.Text)
	}

	app.finishAdd(d, request, appcore.AddOutcome{Added: 2}, nil)
	if !d.closed.Load() {
		t.Fatal("dialog still open after everything was added")
	}
}

func TestFinishAddReportsOnMainWindowOnceClosed(t *testing.T) {
	tests := []struct {
		name    string
		outcome appcore.AddOutcome
		err     error
		dialogs int
	}{
		{name: "added", outcome: appcore.AddOutcome{Added: 2}},
		{name: "skipped", outcome: appcore.AddOutcome{Skipped: []appcore.SkippedLink{{Link: linkA}}}, dialogs: 1},
		{name: "failed", err: errors.New("boom"), dialogs: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, d, request := openAddDialogForOutcome(t)
			d.win.Close()

			app.finishAdd(d, request, tt.outcome, tt.err)

			if got := len(app.window.Canvas().Overlays().List()); got != tt.dialogs {
				t.Fatalf("dialogs on the main window = %d, want %d", got, tt.dialogs)
			}
		})
	}
}
