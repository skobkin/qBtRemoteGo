package ui

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	appcore "github.com/skobkin/qbtremotego/internal/app"
	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/qbt"
)

// serverHold keeps a fake server's answer back until the test releases it. It
// gives up after a while so that a caller that wrongly waits for the answer
// fails the test instead of hanging it.
type serverHold struct {
	once     sync.Once
	released chan struct{}
}

func newServerHold() *serverHold { return &serverHold{released: make(chan struct{})} }

func (h *serverHold) release() { h.once.Do(func() { close(h.released) }) }

func (h *serverHold) wait() {
	select {
	case <-h.released:
	case <-time.After(5 * time.Second):
		h.release()
	}
}

func (h *serverHold) over() bool {
	select {
	case <-h.released:
		return true
	default:
		return false
	}
}

// newServerTestApp is the test application connected to a fake qBittorrent.
// Paths the handler leaves alone answer "not found".
func newServerTestApp(t *testing.T, handler func(w http.ResponseWriter, r *http.Request) bool) *application {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			_, _ = io.WriteString(w, "Ok.")
			return
		}
		if !handler(w, r) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	cfg := config.Default()
	cfg.Connection.URL = server.URL
	cfg.Connection.AuthMethod = config.AuthMethodPassword
	cfg.Connection.CredentialStorage = config.CredentialStorageNone
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	controller, err := appcore.NewController(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("new controller: %v", err)
	}

	app := newTorrentTableTestApp(t)
	app.controller = controller

	return app
}

func TestRefreshKeyDoesNotWaitForTheServerOnTheUIThread(t *testing.T) {
	hold := newServerHold()
	app := newServerTestApp(t, func(http.ResponseWriter, *http.Request) bool {
		hold.wait()
		return false
	})

	typeMainKey(app, fyne.KeyF5)
	if hold.over() {
		t.Fatal("F5 waited for the server")
	}

	hold.release()
	app.background.Wait()
}

// Holding F5 repeats the key; the repeats share one follow-up refresh.
func TestRepeatedRefreshKeyDoesNotFloodTheServer(t *testing.T) {
	hold := newServerHold()
	asked := make(chan struct{})
	var requests atomic.Int32
	app := newServerTestApp(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v2/torrents/info" {
			return false
		}
		if requests.Add(1) == 1 {
			close(asked)
			hold.wait()
		}
		_, _ = io.WriteString(w, `[]`)
		return true
	})

	typeMainKey(app, fyne.KeyF5)
	<-asked
	for range 20 {
		typeMainKey(app, fyne.KeyF5)
	}
	hold.release()
	app.background.Wait()

	if got := requests.Load(); got != 2 {
		t.Fatalf("server was asked %d times, want the first refresh and one follow-up", got)
	}
}

// A refresh that started earlier can finish later and must not bring back what
// it saw.
func TestOlderRefreshDoesNotReplaceNewerOne(t *testing.T) {
	hold := newServerHold()
	asked := make(chan struct{})
	var requests atomic.Int32
	app := newServerTestApp(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v2/torrents/info" {
			return false
		}
		if requests.Add(1) == 1 {
			close(asked)
			hold.wait()
			_, _ = io.WriteString(w, `[{"hash":"old","name":"old"}]`)
			return true
		}
		_, _ = io.WriteString(w, `[{"hash":"new","name":"new"}]`)
		return true
	})

	older := make(chan struct{})
	go func() {
		defer close(older)
		app.refreshNow()
	}()
	<-asked
	app.refreshNow()
	hold.release()
	<-older

	if len(app.allTorrents) != 1 || app.allTorrents[0].Name != "new" {
		t.Fatalf("torrents = %+v, want those of the newer refresh", app.allTorrents)
	}
}

func TestAddDialogShowsProgressWhileSubmitting(t *testing.T) {
	hold := newServerHold()
	app := newServerTestApp(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v2/torrents/add" {
			return false
		}
		hold.wait()
		_, _ = io.WriteString(w, "Fails.")
		return true
	})
	d := app.openAddWindowWith(&appcore.AddDialogPrefill{
		SourceType:  qbt.SourceMagnet,
		MagnetLinks: []string{linkA},
	}, addWindowOptions{})
	t.Cleanup(d.win.Close)

	found := findObject(d.win.Content(), func(o fyne.CanvasObject) bool {
		_, ok := o.(*widget.Activity)
		return ok
	})
	if found == nil {
		t.Fatal("no progress indicator")
	}
	activity := found.(*widget.Activity)
	if activity.Visible() {
		t.Fatal("progress shown before submitting")
	}

	test.Tap(d.submit)
	if !activity.Visible() || !d.submit.Disabled() {
		t.Fatalf("while submitting: progress visible = %v, Add disabled = %v", activity.Visible(), d.submit.Disabled())
	}
	d.magnetEntry.SetText(linkB)
	if !d.submit.Disabled() {
		t.Fatal("editing the source re-enabled Add during the submission")
	}

	hold.release()
	app.background.Wait()
	if activity.Visible() || d.submit.Disabled() {
		t.Fatalf("after submitting: progress visible = %v, Add disabled = %v", activity.Visible(), d.submit.Disabled())
	}
}

func TestAddDialogOpensBeforeCategoriesAndTagsLoad(t *testing.T) {
	hold := newServerHold()
	app := newServerTestApp(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/v2/torrents/categories":
			hold.wait()
			_, _ = io.WriteString(w, `{"movies":{"name":"movies","savePath":"/data/movies"}}`)
		case "/api/v2/torrents/tags":
			_, _ = io.WriteString(w, `["debian"]`)
		default:
			return false
		}
		return true
	})

	d := app.openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)
	if hold.over() {
		t.Fatal("the dialog waited for the server before opening")
	}
	// Typed before the categories are known.
	d.categoryEntry.SetText("movies")

	hold.release()
	app.background.Wait()

	if d.savePathEntry.Text != "/data/movies" {
		t.Fatalf("save path = %q, want the category's", d.savePathEntry.Text)
	}
	if got := d.categoryPaths["movies"]; got != "/data/movies" {
		t.Fatalf("category path = %q", got)
	}
	if !slices.Equal(d.tagsEntry.suggestions, []string{"debian"}) {
		t.Fatalf("tag suggestions = %v, want the server's", d.tagsEntry.suggestions)
	}
}

// Adding before the categories are known must still save to the category's path.
func TestAddBeforeCategoriesLoadUsesTheCategoryPath(t *testing.T) {
	savePath := make(chan string, 1)
	var known atomic.Bool
	app := newServerTestApp(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/v2/torrents/categories":
			if !known.Load() {
				return false
			}
			_, _ = io.WriteString(w, `{"movies":{"name":"movies","savePath":"/data/movies"}}`)
		case "/api/v2/torrents/add":
			savePath <- r.FormValue("savepath")
			_, _ = io.WriteString(w, "Fails.")
		default:
			return false
		}
		return true
	})
	d := app.openAddWindowWith(&appcore.AddDialogPrefill{
		SourceType:  qbt.SourceMagnet,
		MagnetLinks: []string{linkA},
	}, addWindowOptions{})
	t.Cleanup(d.win.Close)
	app.background.Wait()
	known.Store(true)

	d.categoryEntry.SetText("movies")
	test.Tap(d.submit)
	app.background.Wait()

	if got := <-savePath; got != "/data/movies" {
		t.Fatalf("submitted save path = %q, want the category's", got)
	}
}

func TestCategoriesLoadedDuringSubmissionKeepItsStatus(t *testing.T) {
	app := newServerTestApp(t, func(http.ResponseWriter, *http.Request) bool { return false })
	d := app.openAddWindowWith(nil, addWindowOptions{})
	t.Cleanup(d.win.Close)
	app.background.Wait()
	d.categoryEntry.SetText("movies")
	d.setStatus("Submitting torrent...")
	d.setSubmitting(true)

	d.setCategories([]qbt.Category{{Name: "movies", SavePath: "/data/movies"}})

	if d.savePathEntry.Text != "/data/movies" || d.status.Text != "Submitting torrent..." {
		t.Fatalf("save path = %q, status = %q", d.savePathEntry.Text, d.status.Text)
	}
	d.savePathEntry.mu.Lock()
	defer d.savePathEntry.mu.Unlock()
	if d.savePathEntry.debounce != nil {
		t.Fatal("a path lookup was left to replace the outcome of the submission")
	}
}
