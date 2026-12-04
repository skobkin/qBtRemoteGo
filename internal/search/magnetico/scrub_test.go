package magnetico

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/skobkin/qbtremotego/internal/search"
	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

func TestErrorsDoNotRepeatTheToken(t *testing.T) {
	registry := secretscrub.NewRegistry()
	registry.Register(secretscrub.Secret{Name: "magnetico-token", Value: testToken})

	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "problem document echoes the token",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"type":"urn:` + testToken + `","title":"bad ` + testToken + //nolint:gosec // JSON from a test server
					`","detail":"got ` + r.Header.Get("Authorization") + `"}`))
			},
		},
		{
			name: "redirect to a URL carrying the token",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://elsewhere.invalid/?t="+testToken, http.StatusFound)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.handler)
			t.Cleanup(server.Close)
			client, err := NewClient(Config{BaseURL: server.URL, Token: testToken}, nil, WithScrubber(registry.Current))
			if err != nil {
				t.Fatalf("new client: %v", err)
			}

			_, err = client.Search(context.Background(), search.Query{})
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), testToken) {
				t.Fatalf("error repeats the token: %v", err)
			}
			if !strings.Contains(err.Error(), "[REDACTED:") {
				t.Fatalf("expected the redaction marker: %v", err)
			}
			var problem *ProblemError
			if errors.As(err, &problem) {
				for _, field := range []string{problem.Type, problem.Title, problem.Detail} {
					if strings.Contains(field, testToken) {
						t.Fatalf("problem field repeats the token: %q", field)
					}
				}
			}
		})
	}
}
