package ui

import (
	"fmt"
	"slices"
	"strings"

	"fyne.io/fyne/v2/dialog"

	appcore "github.com/skobkin/qbtremotego/internal/app"
	"github.com/skobkin/qbtremotego/internal/qbt"
)

const (
	// The status area is two rows high: name a couple of torrents, shortened.
	addStatusMaxNames   = 2
	addStatusNameLength = 40
	// Limits for the report shown once the Add dialog is gone.
	addReportMaxLinks   = 5
	addReportLinkLength = 60
)

// addResultView is what the Add dialog does with the outcome of a submission.
type addResultView struct {
	close  bool
	status string
	// links is the new text of the magnet field.
	links string
}

// describeAddOutcome keeps the dialog open while something wasn't added,
// leaving only those links in the field unless the user has edited it since
// submitting.
func describeAddOutcome(outcome appcore.AddOutcome, source qbt.SourceType, submitted, current string) addResultView {
	if len(outcome.Skipped) == 0 {
		return addResultView{close: true}
	}
	if source == qbt.SourceTorrentFile {
		return addResultView{status: "Not added: this torrent is probably already on the server.", links: current}
	}

	var links, names []string
	rejected := 0
	for _, skipped := range outcome.Skipped {
		links = append(links, skipped.Link)
		if !skipped.Duplicate {
			rejected++
			continue
		}
		if name := shortenText(skipped.Name, addStatusNameLength); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	var sentences []string
	if outcome.Added > 0 {
		sentences = append(sentences, fmt.Sprintf("Added %d.", outcome.Added))
	}
	if len(names) > 0 {
		sentences = append(sentences, "Already on the server: "+joinLimited(names, addStatusMaxNames, ", ")+".")
	}
	switch {
	case rejected == 1:
		sentences = append(sentences, "Not added: qBittorrent rejected 1 link.")
	case rejected > 1:
		sentences = append(sentences, fmt.Sprintf("Not added: qBittorrent rejected %d links.", rejected))
	}

	view := addResultView{status: strings.Join(sentences, " "), links: current}
	if current == submitted {
		view.links = strings.Join(links, "\n")
	}

	return view
}

// joinLimited joins the first limit items and counts the rest.
func joinLimited(items []string, limit int, separator string) string {
	if len(items) <= limit {
		return strings.Join(items, separator)
	}

	return fmt.Sprintf("%s and %d more", strings.Join(items[:limit], separator), len(items)-limit)
}

func shortenText(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}

	return string(runes[:limit-1]) + "…"
}

// finishAdd shows what became of a submission. It runs on the UI thread.
func (a *application) finishAdd(d *addTorrentDialog, request appcore.AddDialogData, outcome appcore.AddOutcome, err error) {
	if d.closed.Load() {
		a.reportAddAfterClose(request, outcome, err)
		return
	}

	d.setSubmitting(false)
	if err != nil {
		d.setStatus("Add torrent failed: " + err.Error())
		return
	}

	view := describeAddOutcome(outcome, request.SourceType, request.MagnetText, d.magnetEntry.Text)
	if view.close {
		d.setStatus("Torrent submitted.")
		d.win.Close()
		return
	}
	if view.links != d.magnetEntry.Text {
		d.magnetEntry.SetText(view.links)
	}
	d.setStatus(view.status)
}

// reportAddAfterClose tells the user on the main window that a submission
// failed, in whole or in part, after its dialog was closed.
func (a *application) reportAddAfterClose(request appcore.AddDialogData, outcome appcore.AddOutcome, err error) {
	if err != nil {
		dialog.ShowError(fmt.Errorf("add torrent failed: %w", err), a.window)
		return
	}

	view := describeAddOutcome(outcome, request.SourceType, request.MagnetText, request.MagnetText)
	if view.close {
		return
	}

	links := make([]string, 0, len(outcome.Skipped))
	for _, skipped := range outcome.Skipped {
		links = append(links, shortenText(skipped.Link, addReportLinkLength))
	}
	dialog.ShowInformation("Add Torrent", view.status+"\n\n"+joinLimited(links, addReportMaxLinks, "\n"), a.window)
}
