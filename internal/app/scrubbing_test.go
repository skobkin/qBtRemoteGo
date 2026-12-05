package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/credentials"
	"github.com/skobkin/qbtremotego/internal/search"
)

// echoServer rejects every request and repeats the credentials it received.
func echoServer(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/v2/torrents" && r.Header.Get("Authorization") != "" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"title":"`+r.Header.Get("Authorization")+`"}`) //nolint:gosec // JSON from a test server

			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "rejected "+string(body)) //nolint:gosec // plain text from a test server
	}))
	t.Cleanup(server.Close)

	return server.URL
}

func assertRedacted(t *testing.T, err error, secret string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[REDACTED:") {
		t.Fatalf("error was not scrubbed: %v", err)
	}
}

func TestControllerScrubsStoredAndTypedCredentials(t *testing.T) {
	const (
		stored = "STOREDFIXTURE"    //nolint:gosec // fake credential
		typed  = "TYPEDFIXTURE"     //nolint:gosec // fake credential
		token  = "mgt_TOKENFIXTURE" //nolint:gosec // fake credential
	)
	url := echoServer(t)
	cfg := config.Default()
	cfg.Connection.URL = url
	cfg.Connection.AuthMethod = config.AuthMethodPassword
	cfg.Connection.CredentialStorage = config.CredentialStoragePlaintext
	cfg.Connection.Username = "demo"
	cfg.Connection.Password = stored
	cfg.Search = magneticoSettings(url, config.CredentialStoragePlaintext)
	cfg.Search.Magnetico.Token = token
	c := newTestController(t, cfg, (&fakeKeychain{}).store())
	ctx := context.Background()

	_, err := c.FetchTorrents(ctx)
	assertRedacted(t, err, stored)

	err = c.TestConnection(ctx, c.Config().Connection, credentials.Credentials{Username: "demo", Password: typed})
	assertRedacted(t, err, typed)

	_, err = firstProvider(t, c).Search(ctx, search.Query{})
	assertRedacted(t, err, token)

	err = c.TestSearchProvider(ctx, cfg.Search.Magnetico, "mgt_OTHERFIXTURE")
	assertRedacted(t, err, "mgt_OTHERFIXTURE")

	for _, secret := range []string{stored, typed, token} {
		if got := c.Secrets().Current().Scrub(secret); got == secret {
			t.Fatalf("%q is not registered", secret)
		}
	}
	if got := c.Secrets().Current().Scrub("demo"); got != "demo" {
		t.Fatalf("the username must not be registered, got %q", got)
	}
}

// Server preferences carry passwords of their own, which the server can quote
// back.
func TestControllerScrubsServerPreferencePasswords(t *testing.T) {
	cfg := config.Default()
	cfg.Connection.URL = echoServer(t)
	cfg.Connection.AuthMethod = config.AuthMethodAPIKey
	cfg.Connection.CredentialStorage = config.CredentialStoragePlaintext
	cfg.Connection.APIKey = "qbt_APIKEYFIXTURE000000000000000" //nolint:gosec // fake credential
	c := newTestController(t, cfg, (&fakeKeychain{}).store())

	keys := []string{"web_ui_password", "proxy_password", "mail_notification_password", "dyndns_password"}
	for index, key := range keys {
		value := fmt.Sprintf("PREFFIXTURE%d", index)
		err := c.ApplyPreferences(context.Background(), map[string]any{key: value})
		assertRedacted(t, err, value)
	}
}

func TestControllerRegistersKeychainSecrets(t *testing.T) {
	cfg := config.Default()
	cfg.Connection.CredentialStorage = config.CredentialStorageKeychain
	cfg.Connection.AuthMethod = config.AuthMethodPassword
	cfg.Search = magneticoSettings("https://m.example", config.CredentialStorageKeychain)
	cfg.Search.Magnetico.KeychainHasToken = true
	keychain := &fakeKeychain{entries: map[string]string{
		"connection/default": `{"username":"demo","password":"KEYCHAINFIXTURE"}`,
		searchAccount:        "mgt_KEYCHAINFIXTURE",
	}}
	c := newTestController(t, cfg, keychain.store())

	if got := c.Secrets().Current().Scrub("KEYCHAINFIXTURE"); got == "KEYCHAINFIXTURE" {
		t.Fatal("the loaded password is not registered")
	}
	if _, err := c.searchTokenForUse(context.Background()); err != nil {
		t.Fatalf("load token: %v", err)
	}
	if got := c.Secrets().Current().Scrub("mgt_KEYCHAINFIXTURE"); got != "[REDACTED:magnetico-token]" {
		t.Fatalf("token scrubbed to %q", got)
	}
}
