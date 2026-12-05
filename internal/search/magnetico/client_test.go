package magnetico

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/qbtremotego/internal/search"
)

const testToken = "mgt_test-token" //nolint:gosec // fake token of the test server

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	client, err := NewClient(Config{BaseURL: server.URL, Token: testToken}, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	return client
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

func TestNewClientNormalizesBaseURL(t *testing.T) {
	tests := []struct {
		raw     string
		want    string
		wantErr string
	}{
		{raw: "https://example.org", want: "https://example.org"},
		{raw: "  https://example.org/  ", want: "https://example.org"},
		{raw: "https://example.org/magnetico/", want: "https://example.org/magnetico"},
		{raw: "https://example.org/magnetico/api/v2/", want: "https://example.org/magnetico"},
		{raw: "http://example.org:8080/api/v2?x=1#y", want: "http://example.org:8080"},
		{raw: "", wantErr: "scheme and host"},
		{raw: "example.org", wantErr: "scheme and host"},
		{raw: "ftp://example.org", wantErr: "http or https"},
		{raw: "https://user:pass@example.org", wantErr: "embedded credentials"}, //nolint:gosec // rejected on purpose
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			client, err := NewClient(Config{BaseURL: tc.raw, Token: testToken}, nil)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}

				return
			}
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			if got := client.baseURL.String(); got != tc.want {
				t.Fatalf("base URL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNewClientRejectsBadToken(t *testing.T) {
	for _, token := range []string{"", "   ", "mgt_a\nb"} {
		if _, err := NewClient(Config{BaseURL: "https://example.org", Token: token}, nil); err == nil {
			t.Fatalf("expected token %q to be rejected", token)
		}
	}
}

func TestSearchEncodesQueryAndDecodesPage(t *testing.T) {
	tests := []struct {
		name      string
		query     search.Query
		wantQuery string
	}{
		{name: "defaults", query: search.Query{}, wantQuery: ""},
		{
			name:      "everything",
			query:     search.Query{Text: " debian netinst ", Sort: "size", Descending: true, Cursor: "abc", Limit: 20},
			wantQuery: "cursor=abc&limit=20&order=desc&q=debian+netinst&sort=size",
		},
		{name: "ascending", query: search.Query{Sort: "discovered"}, wantQuery: "order=asc&sort=discovered"},
		{name: "limit is clamped", query: search.Query{Limit: 500}, wantQuery: "limit=100"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/torrents" {
					t.Errorf("path = %q", r.URL.Path)
				}
				if r.URL.RawQuery != tc.wantQuery {
					t.Errorf("query = %q, want %q", r.URL.RawQuery, tc.wantQuery)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
					t.Errorf("Authorization = %q", got)
				}
				writeJSON(w, `{"items":[{"id":7,"info_hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"name":"Debian","total_size":1234,"file_count":3,"discovered_at":"2026-01-02T03:04:05Z"}],
					"next_cursor":"next"}`)
			})

			page, err := client.Search(context.Background(), tc.query)
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			want := search.Result{
				ID:         "7",
				InfoHash:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Name:       "Debian",
				Size:       1234,
				FileCount:  3,
				Discovered: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			}
			if len(page.Results) != 1 || page.Results[0] != want {
				t.Fatalf("results = %#v", page.Results)
			}
			if page.NextCursor != "next" {
				t.Fatalf("next cursor = %q", page.NextCursor)
			}
		})
	}
}

func TestSearchLastPageHasNoCursor(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, `{"items":[],"next_cursor":null}`)
	})

	page, err := client.Search(context.Background(), search.Query{})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if page.NextCursor != "" || len(page.Results) != 0 {
		t.Fatalf("page = %#v", page)
	}
}

func TestProblemResponses(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		want       []string
		wantRetry  time.Duration
	}{
		{
			name:   "unauthenticated",
			status: http.StatusUnauthorized,
			body:   `{"type":"urn:magnetico:problem:unauthenticated","title":"Unauthenticated","status":401}`,
			want:   []string{"invalid or expired API token"},
		},
		{
			name:   "index too complex",
			status: http.StatusUnprocessableEntity,
			body: `{"type":"urn:magnetico:problem:index-too-complex","title":"Index too complex","status":422,
				"detail":"Too many files."}`,
			want: []string{"Index too complex", "Too many files.", "422"},
		},
		{
			name:       "rate limited",
			status:     http.StatusTooManyRequests,
			retryAfter: "30",
			body:       `{"type":"urn:magnetico:problem:rate-limited","title":"Too many requests","status":429}`,
			want:       []string{"rate limit", "30s"},
			wantRetry:  30 * time.Second,
		},
		{
			name:       "unavailable",
			status:     http.StatusServiceUnavailable,
			retryAfter: "5",
			body:       `{"type":"urn:magnetico:problem:temporarily-unavailable","title":"Unavailable","status":503}`,
			want:       []string{"temporarily unavailable", "5s"},
			wantRetry:  5 * time.Second,
		},
		{
			name:   "not a problem document",
			status: http.StatusBadGateway,
			body:   "<html>bad gateway</html>",
			want:   []string{"Bad Gateway", "502"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})

			_, err := client.Search(context.Background(), search.Query{})
			var problem *ProblemError
			if !errors.As(err, &problem) {
				t.Fatalf("expected ProblemError, got %v", err)
			}
			if problem.Status != tc.status || problem.RetryAfter != tc.wantRetry {
				t.Fatalf("problem = %#v", problem)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestUnexpectedSuccessBodyPointsAtBaseURL(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>login</html>"))
	})

	_, err := client.Search(context.Background(), search.Query{})
	if err == nil || !strings.Contains(err.Error(), "base URL") {
		t.Fatalf("expected a base URL hint, got %v", err)
	}
}

func TestRedirectToAnotherHostIsRefused(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		leaked = true
	}))
	t.Cleanup(other.Close)
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/v2/torrents", http.StatusFound)
	})

	if _, err := client.Search(context.Background(), search.Query{}); err == nil {
		t.Fatal("expected the redirect to be refused")
	}
	if leaked {
		t.Fatal("request followed a redirect to another host")
	}
}

func TestMagnetURI(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		body    string
		want    string
		wantErr string
	}{
		{name: "ok", id: "42", body: `{"magnet_uri":"magnet:?xt=urn:btih:abc&dn=x"}`, want: "magnet:?xt=urn:btih:abc&dn=x"},
		{name: "not a magnet", id: "42", body: `{"magnet_uri":"https://evil.example/x.torrent"}`, wantErr: "magnet"},
		// qBittorrent takes one URL per line.
		{name: "second line", id: "42", body: `{"magnet_uri":"magnet:?xt=urn:btih:abc\nhttp://evil.example/x"}`, wantErr: "magnet"},
		{name: "CRLF", id: "42", body: `{"magnet_uri":"magnet:?xt=urn:btih:abc\r\nhttp://evil.example/x"}`, wantErr: "magnet"},
		{name: "space", id: "42", body: `{"magnet_uri":"magnet:?xt=urn:btih:abc http://evil.example/x"}`, wantErr: "magnet"},
		{name: "control character", id: "42", body: `{"magnet_uri":"magnet:?xt=urn:btih:abc\u0000x"}`, wantErr: "magnet"},
		{name: "bad id", id: "4/../2", wantErr: "invalid torrent id"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/torrents/42" {
					t.Errorf("path = %q", r.URL.Path)
				}
				writeJSON(w, tc.body)
			})

			got, err := client.MagnetURI(context.Background(), search.Result{ID: tc.id})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}

				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("MagnetURI = %q, %v", got, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The server gives a search 60 s and 10 s more to answer; other requests are
// quick.
func TestSearchOutlastsTheServerDeadline(t *testing.T) {
	client, err := NewClient(Config{BaseURL: "https://m.example", Token: testToken}, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	var left []time.Duration
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		deadline, _ := r.Context().Deadline()
		left = append(left, time.Until(deadline))

		return nil, errors.New("stop")
	})

	_, _ = client.Search(context.Background(), search.Query{Text: "linux"})
	_, _ = client.MagnetURI(context.Background(), search.Result{ID: "1"})

	if len(left) != 2 || left[0] <= 70*time.Second || left[1] > DefaultTimeout {
		t.Fatalf("time left per request = %v", left)
	}
}

// The server refuses such a query without saying why.
func TestSearchExplainsQueryLimits(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, `{"title":"Invalid parameter","detail":"The search text is not valid."}`)
	})
	tests := []struct {
		name     string
		query    string
		explains bool
	}{
		{name: "nine words", query: "one two three four five six seven eight nine", explains: true},
		{name: "too long", query: strings.Repeat("a", 513), explains: true},
		// Short words and repeats do not count.
		{name: "eight words", query: "one two three four five six seven eight ONE of a"},
		{name: "another reason", query: "linux"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Search(context.Background(), search.Query{Text: tc.query})

			var problem *ProblemError
			if !errors.As(err, &problem) {
				t.Fatalf("expected the server's problem, got %v", err)
			}
			if got := strings.Contains(err.Error(), "at most 8 words"); got != tc.explains {
				t.Fatalf("explains = %v: %v", got, err)
			}
		})
	}
}

func TestListDirFollowsPagesAndDecodesNames(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/42/files" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.URL.Query().Get("dir"); got != "0_1" {
			t.Errorf("dir = %q", got)
		}
		switch r.URL.Query().Get("offset") {
		case "0":
			writeJSON(w, `{"dir":{"entry_count":3},"next_offset":1,"entries":[
				{"type":"dir","name":"sub","path":"0_1_0","size":10,"file_count":2}]}`)
		case "1":
			// "bad\xff" is not valid UTF-8, so the name arrives as bytes only.
			writeJSON(w, `{"dir":{"entry_count":3},"next_offset":null,"entries":[
				{"type":"file","name":"readme.txt","size":5,"file_index":0},
				{"type":"file","name":null,"name_base64":"YmFk/w==","size":6,"file_index":1}]}`)
		default:
			t.Errorf("unexpected offset %q", r.URL.Query().Get("offset"))
		}
	})

	listing, err := client.ListDir(context.Background(), "42", "0_1")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	want := []search.FileEntry{
		{Name: "sub", Path: "0_1_0", IsDir: true, Size: 10, FileCount: 2},
		{Name: "readme.txt", Size: 5},
		{Name: "bad�", Size: 6},
	}
	if !slices.Equal(listing.Entries, want) || listing.Omitted != 0 {
		t.Fatalf("listing = %#v", listing)
	}
}

func TestListDirStopsAtTheCap(t *testing.T) {
	const total = maxDirEntries + 250
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		entries := strings.TrimSuffix(strings.Repeat(`{"type":"file","name":"f","size":1},`, 1000), ",")
		writeJSON(w, fmt.Sprintf(`{"dir":{"entry_count":%d},"next_offset":%d,"entries":[%s]}`,
			total, offset+1000, entries))
	})

	listing, err := client.ListDir(context.Background(), "42", "")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	if len(listing.Entries) != maxDirEntries || listing.Omitted != 250 {
		t.Fatalf("entries = %d, omitted = %d", len(listing.Entries), listing.Omitted)
	}
}

func TestListDirRejectsNonAdvancingOffset(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, `{"dir":{"entry_count":9},"next_offset":0,"entries":[]}`)
	})

	if _, err := client.ListDir(context.Background(), "42", ""); err == nil {
		t.Fatal("expected an error instead of an endless loop")
	}
}
