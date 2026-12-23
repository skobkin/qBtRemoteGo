package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/credentials"
	"github.com/skobkin/qbtremotego/internal/qbt"
	keyring "github.com/zalando/go-keyring"
)

// addServer answers torrents/info and torrents/add like a qBittorrent server.
type addServer struct {
	list       string
	listStatus int
	addStatus  int
	addBody    string
}

func newAddController(t *testing.T, fake addServer) *Controller {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			if fake.listStatus != 0 {
				w.WriteHeader(fake.listStatus)
				return
			}
			_, _ = io.WriteString(w, "["+fake.list+"]")
		case "/api/v2/torrents/add":
			if fake.addStatus != 0 {
				w.WriteHeader(fake.addStatus)
			}
			_, _ = io.WriteString(w, fake.addBody)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cfg := config.Default()
	cfg.Connection.URL = server.URL
	cfg.Connection.CredentialStorage = config.CredentialStoragePlaintext
	cfg.Connection.AuthMethod = config.AuthMethodAPIKey
	cfg.Connection.APIKey = testAPIKey

	return newTestController(t, cfg, credentials.NewStoreForTests(
		func(string, string) (string, error) { return "", keyring.ErrNotFound },
		func(string, string, string) error { return nil },
		func(string, string) error { return nil },
	))
}

func TestAddTorrentOutcome(t *testing.T) {
	var (
		oldHash = strings.Repeat("a", 40)
		newHash = strings.Repeat("b", 40)
		v2      = strings.Repeat("c", 64)
		oldLink = "magnet:?xt=urn:btih:" + oldHash
		newLink = "magnet:?xt=urn:btih:" + newHash
		hybrid  = "magnet:?xt=urn:btih:" + newHash + "&xt=urn:btmh:1220" + v2
		fileURL = "https://example.org/a.torrent"
		broken  = "magnet:?dn=broken"
		list    = `{"hash":"` + oldHash + `","name":"Debian","infohash_v1":"` + oldHash + `","infohash_v2":""}`
	)
	listed := func(failures int, ids ...string) string {
		quoted := ""
		if len(ids) > 0 {
			quoted = `"` + strings.Join(ids, `","`) + `"`
		}
		return `{"success_count":` + strconv.Itoa(len(ids)) + `,"failure_count":` + strconv.Itoa(failures) +
			`,"pending_count":0,"added_torrent_ids":[` + quoted + `]}`
	}
	duplicate := SkippedLink{Link: oldLink, Duplicate: true, Name: "Debian"}

	tests := []struct {
		name   string
		links  []string
		server addServer
		want   AddOutcome
	}{
		{
			name:   "duplicate, old server",
			links:  []string{oldLink},
			server: addServer{list: list, addBody: "Fails."},
			want:   AddOutcome{Skipped: []SkippedLink{duplicate}},
		},
		{
			name:   "duplicate, new server",
			links:  []string{oldLink},
			server: addServer{list: list, addStatus: http.StatusConflict},
			want:   AddOutcome{Skipped: []SkippedLink{duplicate}},
		},
		{
			name:   "mixed, old server",
			links:  []string{oldLink, newLink},
			server: addServer{list: list, addBody: "Ok."},
			want:   AddOutcome{Added: 1, Skipped: []SkippedLink{duplicate}},
		},
		{
			name:   "mixed, new server",
			links:  []string{oldLink, newLink},
			server: addServer{list: list, addBody: listed(1, newHash)},
			want:   AddOutcome{Added: 1, Skipped: []SkippedLink{duplicate}},
		},
		{
			name:   "bare hash of an existing torrent",
			links:  []string{oldHash, newLink},
			server: addServer{list: list, addBody: "Ok."},
			want:   AddOutcome{Added: 1, Skipped: []SkippedLink{{Link: oldHash, Duplicate: true, Name: "Debian"}}},
		},
		{
			name:   "new hybrid link is listed under its v2 hash",
			links:  []string{hybrid},
			server: addServer{list: list, addBody: listed(0, v2[:40])},
			want:   AddOutcome{Added: 1},
		},
		{
			name:   "removed between the list and the add",
			links:  []string{oldLink},
			server: addServer{list: list, addBody: listed(0, oldHash)},
			want:   AddOutcome{Added: 1},
		},
		{
			name:   "rejected by the server",
			links:  []string{newLink, oldLink},
			server: addServer{list: list, addBody: listed(2)},
			want:   AddOutcome{Skipped: []SkippedLink{{Link: newLink}, duplicate}},
		},
		{
			name:   "URL is always accepted",
			links:  []string{fileURL, oldLink},
			server: addServer{list: list, addBody: listed(1)},
			want:   AddOutcome{Added: 1, Skipped: []SkippedLink{duplicate}},
		},
		{
			name:   "malformed line",
			links:  []string{broken, newLink},
			server: addServer{list: list, addBody: listed(1, newHash)},
			want:   AddOutcome{Added: 1, Skipped: []SkippedLink{{Link: broken}}},
		},
		{
			name:   "unknown line without failures",
			links:  []string{broken, newLink},
			server: addServer{list: list, addBody: listed(0, newHash)},
			want:   AddOutcome{Added: 2},
		},
		{
			name:   "only unknown line, old server",
			links:  []string{broken},
			server: addServer{list: list, addBody: "Ok."},
			want:   AddOutcome{Added: 1},
		},
		{
			name:   "same new link twice",
			links:  []string{newLink, newLink},
			server: addServer{list: list, addBody: listed(0, newHash, newHash)},
			want:   AddOutcome{Added: 2},
		},
		{
			name:   "list request fails",
			links:  []string{oldLink},
			server: addServer{listStatus: http.StatusInternalServerError, addStatus: http.StatusConflict},
			want:   AddOutcome{Skipped: []SkippedLink{{Link: oldLink}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller := newAddController(t, tt.server)

			got, err := controller.AddTorrent(context.Background(), AddDialogData{
				SourceType: qbt.SourceMagnet,
				MagnetText: strings.Join(tt.links, "\n"),
				SavePath:   "/data/new",
			})
			if err != nil {
				t.Fatalf("add: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("outcome = %+v, want %+v", got, tt.want)
			}

			remembered := slices.Contains(controller.Config().UI.RecentSavePaths, "/data/new")
			if remembered != (tt.want.Added > 0) {
				t.Fatalf("save path remembered = %v with %d added", remembered, tt.want.Added)
			}
		})
	}
}

func TestAddTorrentFileOutcome(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.torrent")
	if err := os.WriteFile(path, []byte("torrent"), 0o600); err != nil {
		t.Fatalf("write torrent: %v", err)
	}

	tests := []struct {
		name string
		body string
		want AddOutcome
	}{
		{"added", "Ok.", AddOutcome{Added: 1}},
		{"nothing added", "Fails.", AddOutcome{Skipped: []SkippedLink{{Link: path}}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller := newAddController(t, addServer{addBody: tt.body})

			got, err := controller.AddTorrent(context.Background(), AddDialogData{
				SourceType:      qbt.SourceTorrentFile,
				TorrentFilePath: path,
			})
			if err != nil {
				t.Fatalf("add: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("outcome = %+v, want %+v", got, tt.want)
			}
		})
	}
}
