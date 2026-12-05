// Package search defines the provider-independent torrent search interface.
// Each provider lives in its own sub-package.
package search

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"
)

// Provider searches one torrent index.
type Provider interface {
	// ID is the stable identifier of the provider.
	ID() string
	// Name is the human-readable provider name.
	Name() string
	Capabilities() Capabilities
	Search(ctx context.Context, query Query) (Page, error)
	// MagnetURI resolves the magnet link of a result returned by Search.
	MagnetURI(ctx context.Context, result Result) (string, error)
}

// FileBrowser is implemented by providers that can list a result's files.
type FileBrowser interface {
	// ListDir lists one directory of a result. An empty dirPath is the root;
	// other values come from FileEntry.Path.
	ListDir(ctx context.Context, resultID string, dirPath string) (DirListing, error)
}

// Query describes one page of a search.
type Query struct {
	Text string
	// Sort is a SortField key; empty means the provider's own default order.
	Sort       string
	Descending bool
	// Cursor is Page.NextCursor of the previous page of the same search.
	Cursor string
	// Limit is the page size; 0 means the provider's default.
	Limit int
}

// Page is one page of search results.
type Page struct {
	Results []Result
	// NextCursor is empty on the last page.
	NextCursor string
}

// Result is one found torrent.
type Result struct {
	// ID is the provider's own identifier of the torrent.
	ID         string
	InfoHash   string
	Name       string
	Size       int64
	FileCount  int
	Discovered time.Time
}

// Capabilities describes what a provider supports.
type Capabilities struct {
	SortFields []SortField
	// DefaultSort is the key of the field results are sorted by initially.
	DefaultSort string
	// MinQueryWord is the shortest query word, in characters, the provider
	// searches for; shorter ones are ignored. 0 means every word counts.
	MinQueryWord int
}

// IgnoredWords returns the words of a query the provider leaves out of the
// search; searchable reports that at least one word remains.
func (c Capabilities) IgnoredWords(text string) (ignored []string, searchable bool) {
	for _, word := range strings.Fields(text) {
		if utf8.RuneCountInString(word) < c.MinQueryWord {
			ignored = append(ignored, word)

			continue
		}
		searchable = true
	}

	return ignored, searchable
}

// Field returns the sort field with the given key.
func (c Capabilities) Field(key string) (SortField, bool) {
	for _, field := range c.SortFields {
		if field.Key == key {
			return field, true
		}
	}

	return SortField{}, false
}

// Sort keys shared by providers, so the UI can match them to result columns.
const (
	SortName       = "name"
	SortSize       = "size"
	SortFiles      = "files"
	SortDiscovered = "discovered"
)

// SortField is a field results can be ordered by.
type SortField struct {
	Key   string
	Label string
	// DefaultDescending is the direction used when the field is first picked.
	DefaultDescending bool
	// MinQueryWord is the shortest query word, in characters, the provider
	// needs to sort by this field; 0 means no requirement.
	MinQueryWord int
}

// UsableWith reports whether the field can sort the results of the query text.
func (f SortField) UsableWith(text string) bool {
	if f.MinQueryWord <= 0 {
		return true
	}
	for _, word := range strings.Fields(text) {
		if utf8.RuneCountInString(word) >= f.MinQueryWord {
			return true
		}
	}

	return false
}

// DirListing is the content of one directory of a torrent.
type DirListing struct {
	Entries []FileEntry
	// Omitted counts the entries left out because the directory is too large.
	Omitted int
}

// FileEntry is a file or a directory inside a torrent.
type FileEntry struct {
	Name  string
	IsDir bool
	// Path addresses a directory in FileBrowser.ListDir; empty for files.
	Path string
	Size int64
	// FileCount is the recursive number of files of a directory.
	FileCount int
}
