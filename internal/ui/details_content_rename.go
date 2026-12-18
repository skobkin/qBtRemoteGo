package ui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"fyne.io/fyne/v2"
)

// contentRenameRefetchDelay is how long after a successful rename the content
// is fetched once more: qBittorrent queues the rename in libtorrent and applies
// it asynchronously, so an immediate fetch usually still returns the old name.
const contentRenameRefetchDelay = time.Second

// contentRenameTarget holds plain values captured when the context menu opens.
// A *contentNode must not be kept: rows and nodes are rebuilt on every poll.
type contentRenameTarget struct {
	hash string
	// oldPath is the path exactly as the server knows it, relative to the
	// torrent root.
	oldPath string
	// name is the current last path segment, used to prefill the dialog.
	name  string
	isDir bool
}

// newContentRenameTarget captures the rename target for a content node. A file
// uses the server's exact name (node.path is cleaned by buildContentTree); a
// folder uses node.path, without a trailing slash.
func newContentRenameTarget(hash string, node *contentNode) contentRenameTarget {
	oldPath := node.path
	if !node.isDir && node.file != nil {
		oldPath = node.file.Name
	}

	return contentRenameTarget{
		hash:    hash,
		oldPath: oldPath,
		name:    node.name,
		isDir:   node.isDir,
	}
}

func (t contentRenameTarget) kind() string {
	if t.isDir {
		return "folder"
	}

	return "file"
}

// contentRenamePath validates newName and builds the new full path: the item
// keeps its parent folder and only the last segment changes. Other
// OS-specific name rules are left to the server.
func contentRenamePath(oldPath, newName string) (string, error) {
	newName = strings.TrimSpace(newName)
	switch {
	case newName == "":
		return "", errors.New("name is required")
	case newName == "." || newName == "..":
		return "", fmt.Errorf("invalid name %q", newName)
	// Backslash separates path segments on Windows servers and the client
	// cannot tell which OS the server runs on.
	case strings.ContainsAny(newName, `/\`):
		return "", errors.New(`name must not contain "/" or "\"`)
	case newName == path.Base(oldPath):
		return "", errors.New("name is unchanged")
	}
	dir := path.Dir(oldPath)
	if dir == "." || dir == "/" {
		return newName, nil
	}

	return path.Join(dir, newName), nil
}

// remapContentExpanded copies the expansion state of a renamed folder and of
// its descendants to the new path. The old keys are kept: the next fetch may
// still show old paths, and stale keys are harmless.
func remapContentExpanded(expanded map[string]bool, oldPath, newPath string) {
	if expanded == nil || oldPath == newPath {
		return
	}
	prefix := oldPath + "/"
	moved := make(map[string]bool)
	for key, open := range expanded {
		switch {
		case key == oldPath:
			moved[newPath] = open
		case strings.HasPrefix(key, prefix):
			moved[newPath+"/"+strings.TrimPrefix(key, prefix)] = open
		}
	}
	for key, open := range moved {
		expanded[key] = open
	}
}

// openRenameContentDialog asks for a new name and renames the content item.
// The dialog stays open with the server's error when the rename is rejected.
func (a *application) openRenameContentDialog(target contentRenameTarget) {
	if target.hash == "" || a.activeDetailsHash() != target.hash {
		return
	}

	// No focus check on confirm: the request goes to target.hash, the torrent the
	// user opened the dialog for, and finishRenameContent skips the view updates
	// when another torrent is focused by then.
	newRenameDialog(a.window, renameDialogSpec{
		title:   "Rename " + target.kind(),
		initial: target.name,
		failure: "rename " + target.kind(),
		validate: func(name string) error {
			_, err := contentRenamePath(target.oldPath, name)

			return err
		},
		submit: func(name string) error {
			newPath, err := contentRenamePath(target.oldPath, name)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), detailsLoadTimeout)
			defer cancel()

			return a.controller.RenameTorrentContent(ctx, target.hash, target.oldPath, newPath, target.isDir)
		},
		done: func(name string, err error) {
			// The name was validated before submit, so the error cannot happen here.
			newPath, _ := contentRenamePath(target.oldPath, name)
			a.finishRenameContent(target, newPath, err)
		},
	}).show()
}

// finishRenameContent runs on the UI thread once the rename request returned.
// A failure is shown by the rename dialog, which stays open.
func (a *application) finishRenameContent(target contentRenameTarget, newPath string, err error) {
	if err != nil {
		slog.Warn("rename torrent content failed",
			"hash", target.hash,
			"old_path", target.oldPath,
			"new_path", newPath,
			"error", err,
		)
		// A timeout or a transport error does not prove the server ignored the
		// request, so show what it has now instead of a possibly stale tree.
		if a.activeDetailsHash() == target.hash {
			a.refreshActiveDetails()
		}

		return
	}
	if a.activeDetailsHash() != target.hash {
		return
	}
	if target.isDir && a.detailsState != nil {
		remapContentExpanded(a.detailsState.Content.Expanded, target.oldPath, newPath)
	}
	// Do not edit Content.Files optimistically: the next fetch would revert it.
	a.refreshActiveDetails()
	// The server applies the rename asynchronously, and refreshActiveDetails
	// does nothing while a poll fetch is in flight, so fetch once more shortly.
	time.AfterFunc(contentRenameRefetchDelay, func() {
		fyne.Do(func() {
			if a.activeDetailsHash() == target.hash {
				a.refreshActiveDetails()
			}
		})
	})
}
