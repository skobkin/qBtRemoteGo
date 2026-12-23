package qbt

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestAddTorrentReadsServerAnswer(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		want    AddResult
		wantErr bool
	}{
		{name: "old server added", status: http.StatusOK, body: "Ok."},
		{name: "old server added nothing", status: http.StatusOK, body: "Fails.", want: AddResult{NothingAdded: true}},
		{name: "empty body", status: http.StatusOK},
		{name: "unknown body", status: http.StatusOK, body: "<html></html>"},
		{name: "unknown JSON", status: http.StatusOK, body: `{"other":1}`},
		{
			name:   "partial",
			status: http.StatusOK,
			body:   `{"success_count":1,"failure_count":2,"pending_count":0,"added_torrent_ids":["abc"]}`,
			want:   AddResult{Detailed: true, AddedIDs: []string{"abc"}, Failures: 2},
		},
		{
			name:   "pending",
			status: http.StatusAccepted,
			body:   `{"success_count":0,"failure_count":0,"pending_count":1,"added_torrent_ids":[]}`,
			want:   AddResult{Detailed: true, AddedIDs: []string{}},
		},
		{name: "conflict", status: http.StatusConflict, body: "Conflict", want: AddResult{NothingAdded: true}},
		{name: "bad torrent file", status: http.StatusUnsupportedMediaType, body: "nope", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			client, err := NewClient(ClientConfig{URL: server.URL, APIKey: testAPIKey}, slog.Default())
			if err != nil {
				t.Fatalf("new client: %v", err)
			}

			got, err := client.AddTorrent(context.Background(), AddRequest{
				SourceType:  SourceMagnet,
				MagnetLinks: []string{"magnet:?xt=urn:btih:abc"},
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("result = %+v, want %+v", got, tt.want)
			}
		})
	}
}
