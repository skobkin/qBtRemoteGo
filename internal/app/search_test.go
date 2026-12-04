package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	keyring "github.com/zalando/go-keyring"

	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/credentials"
	"github.com/skobkin/qbtremotego/internal/search"
	"github.com/skobkin/qbtremotego/internal/search/magnetico"
)

const searchAccount = "search/magnetico"

// fakeKeychain is a multi-entry keychain that counts its calls.
type fakeKeychain struct {
	entries map[string]string
	reads   int
	writes  int
	failAll error
}

func (f *fakeKeychain) store() credentials.Store {
	if f.entries == nil {
		f.entries = map[string]string{}
	}

	return credentials.NewStoreForTests(
		func(_, user string) (string, error) {
			if user == searchAccount {
				f.reads++
			}
			if f.failAll != nil {
				return "", f.failAll
			}
			value, ok := f.entries[user]
			if !ok {
				return "", keyring.ErrNotFound
			}

			return value, nil
		},
		func(_, user, password string) error {
			if f.failAll != nil {
				return f.failAll
			}
			f.writes++
			f.entries[user] = password

			return nil
		},
		func(_, user string) error {
			if f.failAll != nil {
				return f.failAll
			}
			delete(f.entries, user)

			return nil
		},
	)
}

// searchServer answers searches and records the Authorization headers.
func searchServer(t *testing.T) (string, *[]string) {
	t.Helper()
	var auth []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
	}))
	t.Cleanup(server.Close)

	return server.URL, &auth
}

func magneticoSettings(url string, storage config.CredentialStorageMode) config.SearchConfig {
	return config.SearchConfig{Magnetico: config.MagneticoConfig{Enabled: true, BaseURL: url, TokenStorage: storage}}
}

func firstProvider(t *testing.T, c *Controller) search.Provider {
	t.Helper()
	providers := c.SearchProviders()
	if len(providers) != 1 {
		t.Fatalf("expected one provider, got %d", len(providers))
	}

	return providers[0]
}

func TestSearchProvidersRequireEnabledAndConfigured(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.MagneticoConfig
		want int
	}{
		{name: "default", want: 0},
		{
			name: "disabled",
			cfg:  config.MagneticoConfig{BaseURL: "https://m.example", TokenStorage: "plaintext", Token: "mgt_a"},
		},
		{name: "no URL", cfg: config.MagneticoConfig{Enabled: true, TokenStorage: "plaintext", Token: "mgt_a"}},
		{name: "no token", cfg: config.MagneticoConfig{Enabled: true, BaseURL: "https://m.example", TokenStorage: "none"}},
		{
			name: "plaintext token",
			cfg:  config.MagneticoConfig{Enabled: true, BaseURL: "https://m.example", TokenStorage: "plaintext", Token: "mgt_a"},
			want: 1,
		},
		{
			name: "keychain marker",
			cfg:  config.MagneticoConfig{Enabled: true, BaseURL: "https://m.example", TokenStorage: "keychain", KeychainHasToken: true},
			want: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Search.Magnetico = tc.cfg
			keychain := &fakeKeychain{}
			c := newTestController(t, cfg, keychain.store())

			if got := len(c.SearchProviders()); got != tc.want {
				t.Fatalf("providers = %d, want %d", got, tc.want)
			}
			if keychain.reads != 0 {
				t.Fatal("listing providers must not read the keychain")
			}
		})
	}
}

func TestSearchProviderLoadsKeychainTokenOnFirstUse(t *testing.T) {
	url, auth := searchServer(t)
	cfg := config.Default()
	cfg.Search = magneticoSettings(url, config.CredentialStorageKeychain)
	cfg.Search.Magnetico.KeychainHasToken = true
	keychain := &fakeKeychain{entries: map[string]string{searchAccount: "mgt_stored"}}
	c := newTestController(t, cfg, keychain.store())

	provider := firstProvider(t, c)
	if provider.ID() != magnetico.ProviderID || len(provider.Capabilities().SortFields) == 0 {
		t.Fatalf("unexpected provider %q", provider.ID())
	}
	for range 2 {
		if _, err := provider.Search(context.Background(), search.Query{}); err != nil {
			t.Fatalf("search: %v", err)
		}
	}
	if keychain.reads != 1 {
		t.Fatalf("keychain reads = %d, want 1", keychain.reads)
	}
	if len(*auth) != 2 || (*auth)[0] != "Bearer mgt_stored" {
		t.Fatalf("auth = %v", *auth)
	}
}

func TestSearchProviderReportsMissingKeychainEntry(t *testing.T) {
	cfg := config.Default()
	cfg.Search = magneticoSettings("https://m.example", config.CredentialStorageKeychain)
	cfg.Search.Magnetico.KeychainHasToken = true
	c := newTestController(t, cfg, (&fakeKeychain{}).store())

	_, err := firstProvider(t, c).Search(context.Background(), search.Query{})
	if err == nil || !strings.Contains(err.Error(), "keychain") {
		t.Fatalf("expected a keychain error, got %v", err)
	}
}

func TestSaveSearchSettingsKeychain(t *testing.T) {
	url, auth := searchServer(t)
	keychain := &fakeKeychain{}
	c := newTestController(t, config.Default(), keychain.store())
	settings := magneticoSettings(url, config.CredentialStorageKeychain)
	ctx := context.Background()

	if err := c.SaveSearchSettings(ctx, settings, " mgt_new "); err != nil {
		t.Fatalf("save: %v", err)
	}
	if keychain.entries[searchAccount] != "mgt_new" {
		t.Fatalf("entries = %v", keychain.entries)
	}
	saved := c.Config().Search.Magnetico
	if saved.Token != "" || !saved.KeychainHasToken || !c.SearchTokenStored() {
		t.Fatalf("saved = %#v", saved)
	}
	if c.SearchToken() != "" {
		t.Fatal("a keychain token must not be offered for editing")
	}

	writes := keychain.writes
	if err := c.SaveSearchSettings(ctx, settings, ""); err != nil {
		t.Fatalf("save again: %v", err)
	}
	if keychain.writes != writes || !c.Config().Search.Magnetico.KeychainHasToken {
		t.Fatal("an empty field must keep the stored token untouched")
	}

	if _, err := firstProvider(t, c).Search(ctx, search.Query{}); err != nil {
		t.Fatalf("search: %v", err)
	}
	if (*auth)[0] != "Bearer mgt_new" {
		t.Fatalf("auth = %v", *auth)
	}
}

func TestSaveSearchSettingsKeychainFailurePersistsNothing(t *testing.T) {
	keychain := &fakeKeychain{failAll: errors.New("keyring is locked")}
	c := newTestController(t, config.Default(), keychain.store())

	err := c.SaveSearchSettings(context.Background(),
		magneticoSettings("https://m.example", config.CredentialStorageKeychain), "mgt_new")
	if err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected the keychain error, got %v", err)
	}
	if c.Config().Search != (config.SearchConfig{}) || c.SearchTokenStored() {
		t.Fatalf("expected nothing to change: %#v", c.Config().Search)
	}
}

func TestSaveSearchSettingsLeavingKeychain(t *testing.T) {
	cfg := config.Default()
	cfg.Search = magneticoSettings("https://m.example", config.CredentialStorageKeychain)
	cfg.Search.Magnetico.KeychainHasToken = true
	keychain := &fakeKeychain{entries: map[string]string{searchAccount: "mgt_stored"}}
	c := newTestController(t, cfg, keychain.store())

	err := c.SaveSearchSettings(context.Background(),
		magneticoSettings("https://m.example", config.CredentialStoragePlaintext), "")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	saved := c.Config().Search.Magnetico
	if saved.Token != "mgt_stored" || saved.KeychainHasToken {
		t.Fatalf("saved = %#v", saved)
	}
	if _, ok := keychain.entries[searchAccount]; ok {
		t.Fatal("expected the keychain entry to be deleted")
	}
	if c.SearchToken() != "mgt_stored" {
		t.Fatalf("token = %q", c.SearchToken())
	}
}

func TestSaveSearchSettingsSessionOnly(t *testing.T) {
	keychain := &fakeKeychain{}
	c := newTestController(t, config.Default(), keychain.store())

	err := c.SaveSearchSettings(context.Background(),
		magneticoSettings("https://m.example", config.CredentialStorageNone), "mgt_session")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if len(c.SearchProviders()) != 1 || keychain.writes != 0 {
		t.Fatalf("expected a session-only provider, writes = %d", keychain.writes)
	}
	disk, err := config.Load(c.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if disk.Search.Magnetico.Token != "" || filepath.Base(c.configPath) != "config.json" {
		t.Fatalf("token must not reach the disk: %#v", disk.Search.Magnetico)
	}
}

func TestSaveSearchSettingsRejectsBadInput(t *testing.T) {
	c := newTestController(t, config.Default(), (&fakeKeychain{}).store())
	tests := []struct {
		name  string
		url   string
		token string
	}{
		{name: "bad URL", url: "m.example", token: "mgt_a"},
		{name: "missing URL", url: "", token: "mgt_a"},
		{name: "bad token", url: "https://m.example", token: "mgt a"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			settings := magneticoSettings(tc.url, config.CredentialStoragePlaintext)
			if err := c.SaveSearchSettings(context.Background(), settings, tc.token); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestSearchProviderFollowsSettingsChanges(t *testing.T) {
	firstURL, firstAuth := searchServer(t)
	secondURL, secondAuth := searchServer(t)
	c := newTestController(t, config.Default(), (&fakeKeychain{}).store())
	ctx := context.Background()

	if err := c.SaveSearchSettings(ctx, magneticoSettings(firstURL, config.CredentialStoragePlaintext), "mgt_one"); err != nil {
		t.Fatalf("save: %v", err)
	}
	provider := firstProvider(t, c)
	if _, err := provider.Search(ctx, search.Query{}); err != nil {
		t.Fatalf("search: %v", err)
	}
	if err := c.SaveSearchSettings(ctx, magneticoSettings(secondURL, config.CredentialStoragePlaintext), "mgt_two"); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, err := provider.Search(ctx, search.Query{}); err != nil {
		t.Fatalf("search: %v", err)
	}

	if len(*firstAuth) != 1 || len(*secondAuth) != 1 || (*secondAuth)[0] != "Bearer mgt_two" {
		t.Fatalf("first = %v, second = %v", *firstAuth, *secondAuth)
	}
}

func TestTestSearchProvider(t *testing.T) {
	url, auth := searchServer(t)
	cfg := config.Default()
	cfg.Search = magneticoSettings(url, config.CredentialStorageKeychain)
	cfg.Search.Magnetico.KeychainHasToken = true
	c := newTestController(t, cfg, (&fakeKeychain{entries: map[string]string{searchAccount: "mgt_stored"}}).store())
	ctx := context.Background()

	if err := c.TestSearchProvider(ctx, cfg.Search.Magnetico, ""); err != nil {
		t.Fatalf("test with stored token: %v", err)
	}
	if err := c.TestSearchProvider(ctx, cfg.Search.Magnetico, "mgt_typed"); err != nil {
		t.Fatalf("test with typed token: %v", err)
	}
	want := []string{"Bearer mgt_stored", "Bearer mgt_typed"}
	if strings.Join(*auth, ",") != strings.Join(want, ",") {
		t.Fatalf("auth = %v", *auth)
	}
}
