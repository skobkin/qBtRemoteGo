package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	// onSet runs after an entry was written.
	onSet func()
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
			if f.onSet != nil {
				f.onSet()
			}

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

// tokenServer answers searches and fails the test on any token but its own.
func tokenServer(t *testing.T, token string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("the server of %s received %q", token, got)
		}
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
	}))
	t.Cleanup(server.Close)

	return server.URL
}

func TestSaveSearchSettingsIgnoresTheTokenOfADisabledProvider(t *testing.T) {
	for _, typed := range []string{"mgt bad", "mgt_typed"} {
		t.Run(typed, func(t *testing.T) {
			c := newTestController(t, config.Default(), (&fakeKeychain{}).store())
			settings := magneticoSettings("https://m.example", config.CredentialStoragePlaintext)
			if err := c.SaveSearchSettings(context.Background(), settings, "mgt_stored"); err != nil {
				t.Fatalf("save: %v", err)
			}
			settings.Magnetico.Enabled = false

			if err := c.SaveSearchSettings(context.Background(), settings, typed); err != nil {
				t.Fatalf("save disabled: %v", err)
			}

			if got := c.Config().Search.Magnetico.Token; got != "mgt_stored" {
				t.Fatalf("token = %q", got)
			}
		})
	}
}

func TestSaveSearchSettingsRemovesAClearedToken(t *testing.T) {
	storages := []config.CredentialStorageMode{config.CredentialStoragePlaintext, config.CredentialStorageNone}
	for _, storage := range storages {
		t.Run(string(storage), func(t *testing.T) {
			c := newTestController(t, config.Default(), (&fakeKeychain{}).store())
			settings := magneticoSettings("https://m.example", storage)
			if err := c.SaveSearchSettings(context.Background(), settings, "mgt_old"); err != nil {
				t.Fatalf("save: %v", err)
			}
			settings.Magnetico.Enabled = false

			if err := c.SaveSearchSettings(context.Background(), settings, ""); err != nil {
				t.Fatalf("save cleared: %v", err)
			}

			if c.SearchTokenStored() || c.Config().Search.Magnetico.Token != "" {
				t.Fatalf("the token survived: %#v", c.Config().Search.Magnetico)
			}
		})
	}
}

// The marker can outlive the entry, e.g. when the config moves to another machine.
func TestSaveSearchSettingsLeavingKeychainWithoutAnEntry(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
		wantErr string
	}{
		{name: "disabled"},
		{name: "enabled", enabled: true, wantErr: "paste the token again"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Search = magneticoSettings("https://m.example", config.CredentialStorageKeychain)
			cfg.Search.Magnetico.KeychainHasToken = true
			c := newTestController(t, cfg, (&fakeKeychain{}).store())
			settings := magneticoSettings("https://m.example", config.CredentialStoragePlaintext)
			settings.Magnetico.Enabled = tc.enabled

			err := c.SaveSearchSettings(context.Background(), settings, "")

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v", err)
				}

				return
			}
			if err != nil || c.Config().Search.Magnetico.KeychainHasToken {
				t.Fatalf("save: %v, %#v", err, c.Config().Search.Magnetico)
			}
		})
	}
}

func TestSaveSearchSettingsRestoresTheKeychainWhenTheConfigIsNotWritten(t *testing.T) {
	tests := []struct {
		name   string
		stored bool
	}{
		{name: "replaced entry", stored: true},
		{name: "new entry"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Search = magneticoSettings("https://old.example", config.CredentialStorageKeychain)
			keychain := &fakeKeychain{entries: map[string]string{}}
			if tc.stored {
				cfg.Search.Magnetico.KeychainHasToken = true
				keychain.entries[searchAccount] = "mgt_old"
			}
			c := newTestController(t, cfg, keychain.store())
			// A file in place of the config directory fails the write.
			blocker := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(blocker, nil, 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			c.configPath = filepath.Join(blocker, "config.json")

			err := c.SaveSearchSettings(context.Background(),
				magneticoSettings("https://new.example", config.CredentialStorageKeychain), "mgt_new")

			if err == nil {
				t.Fatal("expected the config write to fail")
			}
			if got, ok := keychain.entries[searchAccount]; ok != tc.stored || (ok && got != "mgt_old") {
				t.Fatalf("entries = %v", keychain.entries)
			}
		})
	}
}

// A request made while a save is writing the keychain must not send the new
// token to the old instance.
func TestSearchDuringASaveDoesNotSendTheNewTokenToTheOldURL(t *testing.T) {
	cfg := config.Default()
	cfg.Search = magneticoSettings(tokenServer(t, "mgt_old"), config.CredentialStorageKeychain)
	cfg.Search.Magnetico.KeychainHasToken = true
	keychain := &fakeKeychain{entries: map[string]string{searchAccount: "mgt_old"}}
	c := newTestController(t, cfg, keychain.store())
	provider := firstProvider(t, c)
	newURL := tokenServer(t, "mgt_new")
	var during error
	keychain.onSet = func() { _, during = provider.Search(context.Background(), search.Query{}) }

	err := c.SaveSearchSettings(context.Background(),
		magneticoSettings(newURL, config.CredentialStorageKeychain), "mgt_new")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if during == nil {
		t.Fatal("expected the search made during the save to be refused")
	}
	if _, err := provider.Search(context.Background(), search.Query{}); err != nil {
		t.Fatalf("search after the save: %v", err)
	}
}

// A request that waits for the config write must see the new URL and the new
// token together.
func TestSaveSearchSettingsPublishesTheTokenWithItsURL(t *testing.T) {
	ctx := context.Background()
	c := newTestController(t, config.Default(), (&fakeKeychain{}).store())
	save := func(url string, token string) error {
		return c.SaveSearchSettings(ctx, magneticoSettings(url, config.CredentialStoragePlaintext), token)
	}
	if err := save(tokenServer(t, "mgt_old"), "mgt_old"); err != nil {
		t.Fatalf("save: %v", err)
	}
	provider := firstProvider(t, c)
	newURL := tokenServer(t, "mgt_new")

	c.stateMu.RLock()
	saved := make(chan error, 1)
	go func() { saved <- save(newURL, "mgt_new") }()
	// TryRLock fails once the save waits to write.
	for c.stateMu.TryRLock() {
		c.stateMu.RUnlock()
		time.Sleep(time.Millisecond)
	}
	searched := make(chan error, 1)
	go func() {
		_, err := provider.Search(ctx, search.Query{})
		searched <- err
	}()
	// Lets the search queue behind the writer; if it is late, the test still
	// passes.
	time.Sleep(20 * time.Millisecond)
	c.stateMu.RUnlock()

	if err := <-saved; err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := <-searched; err != nil {
		t.Fatalf("search: %v", err)
	}
}

// A locked wallet is asked once, and unlocking it late still counts.
func TestSearchTokenReadIsSharedAndOutlivesItsCaller(t *testing.T) {
	unlock := make(chan struct{})
	var reads atomic.Int32
	store := credentials.NewStoreForTests(
		func(_, user string) (string, error) {
			if user != searchAccount {
				return "", keyring.ErrNotFound
			}
			reads.Add(1)
			<-unlock

			return "mgt_stored", nil
		},
		func(string, string, string) error { return nil },
		func(string, string) error { return nil },
	)
	cfg := config.Default()
	cfg.Search = magneticoSettings(tokenServer(t, "mgt_stored"), config.CredentialStorageKeychain)
	cfg.Search.Magnetico.KeychainHasToken = true
	c := newTestController(t, cfg, store)
	provider := firstProvider(t, c)

	// A request that is abandoned does not wait for the wallet.
	abandoned, cancel := context.WithCancel(context.Background())
	cancel()
	first := make(chan error, 1)
	go func() {
		_, err := provider.Search(abandoned, search.Query{})
		first <- err
	}()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned search: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(unlock)
		t.Fatal("an abandoned search still waits for the keychain")
	}

	second := make(chan error, 1)
	go func() {
		_, err := provider.Search(context.Background(), search.Query{})
		second <- err
	}()
	close(unlock)
	if err := <-second; err != nil {
		t.Fatalf("search: %v", err)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("keychain reads = %d, want 1", got)
	}
}
