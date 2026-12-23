package qbt

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

func TestErrorsDoNotRepeatCredentials(t *testing.T) {
	const (
		password = "PASSWORDFIXTURE"                  //nolint:gosec // fake credential of the test server
		apiKey   = "qbt_APIKEYFIXTURE000000000000000" //nolint:gosec // fake credential of the test server
	)
	registry := secretscrub.NewRegistry()
	registry.Register(
		secretscrub.Secret{Name: "password", Value: password},
		secretscrub.Secret{Name: "api-key", Value: apiKey},
	)

	// The server rejects everything and echoes what it was sent.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, r.Header.Get("Authorization")+" "+string(body)+" "+password+" "+apiKey) //nolint:gosec // plain text from a test server
	}))
	t.Cleanup(server.Close)

	newClient := func(cfg ClientConfig) *Client {
		cfg.URL = server.URL
		client, err := NewClient(cfg, nil, WithScrubber(registry.Current))
		if err != nil {
			t.Fatalf("new client: %v", err)
		}

		return client
	}
	byKey := newClient(ClientConfig{APIKey: apiKey})
	byPassword := newClient(ClientConfig{Username: "demo", Password: password})
	ctx := context.Background()

	calls := map[string]func() error{
		"login": func() error { return byPassword.TestConnection(ctx) },
		"version": func() error {
			_, err := byKey.Version(ctx)

			return err
		},
		"json endpoint": func() error {
			_, err := byKey.Torrents(ctx)

			return err
		},
		"save path": func() error {
			_, err := byKey.DefaultSavePath(ctx)

			return err
		},
		"add": func() error {
			_, err := byKey.AddTorrent(ctx, AddRequest{SourceType: SourceMagnet, MagnetLinks: []string{"magnet:?xt=urn:btih:a"}})
			return err
		},
		"action": func() error { return byKey.ToggleSpeedLimitsMode(ctx) },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			if err == nil {
				t.Fatal("expected an error")
			}
			text := err.Error()
			if strings.Contains(text, password) || strings.Contains(text, apiKey) {
				t.Fatalf("error repeats a credential: %s", text)
			}
			if !strings.Contains(text, "[REDACTED:") {
				t.Fatalf("expected the redaction marker: %s", text)
			}
		})
	}
}

// A refused login can arrive with HTTP 200, so that body is quoted too.
func TestRefusedLoginCutAtTheErrorLimitIsNotRepeated(t *testing.T) {
	const password = "PASSWORDFIXTURE" //nolint:gosec // fake credential of the test server
	registry := secretscrub.NewRegistry()
	registry.Register(secretscrub.Secret{Name: "password", Value: password})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", 2040)+password)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(ClientConfig{URL: server.URL, Username: "demo", Password: password}, nil,
		WithScrubber(registry.Current))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	err = client.TestConnection(context.Background())

	if err == nil || !strings.Contains(err.Error(), "authentication failed") || strings.Contains(err.Error(), "PASS") {
		t.Fatalf("error = %v", err)
	}
}

func TestCredentialCutAtTheErrorLimitIsNotRepeated(t *testing.T) {
	const password = "PASSWORDFIXTURE" //nolint:gosec // fake credential of the test server
	registry := secretscrub.NewRegistry()
	registry.Register(secretscrub.Secret{Name: "password", Value: password})
	client := &Client{scrubber: registry.Current}

	text := client.errorText(strings.NewReader(strings.Repeat("x", 90)+password), 100)

	if strings.Contains(text, "PASSWORD") || len(text) > 100 {
		t.Fatalf("errorText = %q", text)
	}
}
