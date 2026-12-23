package app

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/skobkin/qbtremotego/internal/qbt"
)

// addListTimeout bounds the torrent list request made before adding: it only
// serves to name duplicates and must not hold the add back for long.
const addListTimeout = 10 * time.Second

// AddOutcome says what became of an add request the server answered.
type AddOutcome struct {
	// Added counts the links or files the server accepted.
	Added int
	// Skipped lists the others, in the order they were submitted.
	Skipped []SkippedLink
}

// SkippedLink is a link or file the server did not add.
type SkippedLink struct {
	// Link is the submitted line, or the path of the .torrent file.
	Link string
	// Duplicate reports that the server already had the torrent, listed as Name.
	Duplicate bool
	Name      string
}

// AddTorrent submits the Add dialog. Links the server declines are reported in
// the outcome; the error is for requests that failed as a whole.
func (c *Controller) AddTorrent(ctx context.Context, data AddDialogData) (AddOutcome, error) {
	req, err := ValidateAddDialogData(data)
	if err != nil {
		return AddOutcome{}, err
	}

	client, err := c.client()
	if err != nil {
		return AddOutcome{}, err
	}

	// The server doesn't say why it declined a link, and afterwards every link
	// is on it, so look for duplicates before adding. They are still sent:
	// qBittorrent may merge their trackers into the existing torrent.
	var existing []qbt.Torrent
	if req.SourceType == qbt.SourceMagnet {
		listCtx, cancel := context.WithTimeout(ctx, addListTimeout)
		existing, err = client.Torrents(listCtx)
		cancel()
		if err != nil {
			c.currentLogger().Warn("list torrents before adding", "error", err)
		}
	}

	result, err := client.AddTorrent(ctx, req)
	if err != nil {
		return AddOutcome{}, err
	}

	outcome := addOutcome(req, existing, result)
	if len(outcome.Skipped) > 0 {
		// Links are left out: they can carry private tracker keys.
		c.currentLogger().Info("torrents not added", "added", outcome.Added, "skipped", len(outcome.Skipped))
	}
	if outcome.Added > 0 {
		c.rememberSavePath(req.SavePath, "add")
	}

	return outcome, nil
}

func addOutcome(req qbt.AddRequest, existing []qbt.Torrent, result qbt.AddResult) AddOutcome {
	if req.SourceType == qbt.SourceTorrentFile {
		if result.NothingAdded || result.Failures > 0 {
			return AddOutcome{Skipped: []SkippedLink{{Link: req.TorrentFilePath}}}
		}

		return AddOutcome{Added: 1}
	}

	var out AddOutcome
	for _, link := range req.MagnetLinks {
		hash := qbt.ParseInfoHash(link)
		// The server's own list of added torrents beats the earlier list, which
		// may name a torrent removed since.
		listed := hash.ListedIn(result.AddedIDs)
		match := slices.IndexFunc(existing, hash.Matches)

		switch {
		case listed:
			out.Added++
		case match >= 0:
			out.Skipped = append(out.Skipped, SkippedLink{Link: link, Duplicate: true, Name: existing[match].Name})
		case acceptedLink(link, hash, len(req.MagnetLinks), result):
			out.Added++
		default:
			out.Skipped = append(out.Skipped, SkippedLink{Link: link})
		}
	}

	return out
}

// acceptedLink judges a link that neither the server's list of added torrents
// nor the torrents it had before account for.
func acceptedLink(link string, hash qbt.InfoHash, total int, result qbt.AddResult) bool {
	switch {
	case result.NothingAdded:
		return false
	case isDownloadURL(link):
		// The server accepts these at once and downloads them later.
		return true
	case !hash.IsZero():
		// A server that lists what it added would have listed this one.
		return !result.Detailed
	default:
		return total == 1 || (result.Detailed && result.Failures == 0)
	}
}

func isDownloadURL(link string) bool {
	scheme, _, found := strings.Cut(link, ":")

	return found && slices.Contains([]string{"http", "https", "ftp"}, strings.ToLower(scheme))
}
