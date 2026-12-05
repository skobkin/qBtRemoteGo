package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/credentials"
	"github.com/skobkin/qbtremotego/internal/search"
	"github.com/skobkin/qbtremotego/internal/search/magnetico"
)

// magneticoTokenAccount names the keychain entry of the magnetico-web token.
const magneticoTokenAccount = "search/magnetico"

// searchKeychainReadTimeout leaves time to answer a wallet unlock prompt.
const searchKeychainReadTimeout = 30 * time.Second

// SearchProviders returns the search providers that are enabled and
// configured. It does no I/O: a token kept in the system keychain is read when
// the provider is first used.
func (c *Controller) SearchProviders() []search.Provider {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()

	cfg := c.config.Search.Magnetico
	if !cfg.Enabled || cfg.BaseURL == "" || (c.searchToken == "" && !cfg.KeychainHasToken) {
		return nil
	}

	return []search.Provider{magneticoProvider{controller: c}}
}

// SearchTokenStored reports whether a magnetico-web token is available, in the
// session or in the system keychain.
func (c *Controller) SearchTokenStored() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()

	return c.searchToken != "" || c.config.Search.Magnetico.KeychainHasToken
}

// SearchToken returns the token to show in the settings form. A token kept in
// the system keychain is not handed out.
func (c *Controller) SearchToken() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()

	if c.config.Search.Magnetico.TokenStorage == config.CredentialStorageKeychain {
		return ""
	}

	return c.searchToken
}

// SaveSearchSettings stores the search settings and the magnetico-web token.
// token is what the settings form holds: an empty one keeps a token in the
// system keychain, which the form does not show, and removes any other. The
// field of a disabled integration is hidden, so text left in it is ignored. A
// kept token moves with a changed storage mode. On error nothing is persisted.
func (c *Controller) SaveSearchSettings(ctx context.Context, cfg config.SearchConfig, token string) error {
	token = strings.TrimSpace(token)
	c.registerSearchToken(token)
	next := cfg.Magnetico
	next.BaseURL = strings.TrimSpace(next.BaseURL)
	previous := c.Config().Search.Magnetico
	storedInKeychain := previous.TokenStorage == config.CredentialStorageKeychain && previous.KeychainHasToken

	hidden := !next.Enabled && token != ""
	if hidden {
		token = ""
	}
	if next.Enabled {
		if _, err := magnetico.NormalizeBaseURL(next.BaseURL); err != nil {
			return err
		}
	}
	if token != "" {
		if err := magnetico.ValidateToken(token); err != nil {
			return err
		}
	}

	effective := token
	if effective == "" && (hidden || previous.TokenStorage == config.CredentialStorageKeychain) {
		effective = c.sessionSearchToken()
	}
	next.Token = ""
	next.KeychainHasToken = false

	// Until both are written, the keychain and the config disagree.
	c.searchSaves.Add(1)
	defer c.searchSaves.Add(1)

	// undo takes the keychain back if the config cannot be written.
	var undo func() error
	switch next.TokenStorage {
	case config.CredentialStorageKeychain:
		next.KeychainHasToken = storedInKeychain
		if token != "" || (!storedInKeychain && effective != "") {
			restore, err := c.replaceSearchSecret(ctx, effective, storedInKeychain)
			if err != nil {
				return err
			}
			undo = restore
			next.KeychainHasToken = true
		}
	case config.CredentialStoragePlaintext, config.CredentialStorageNone:
		// The token has to be read before its keychain entry goes away.
		if effective == "" && storedInKeychain {
			stored, err := c.readSearchSecret(ctx)
			switch {
			case err == nil:
				effective = stored
			case !credentials.IsNotStored(err):
				return err
			case next.Enabled:
				return fmt.Errorf("%w; paste the token again", err)
			}
		}
		if next.TokenStorage == config.CredentialStoragePlaintext {
			next.Token = effective
		}
	default:
		return fmt.Errorf("unsupported token storage: %q", next.TokenStorage)
	}

	// The URL and the token are published together, so that no request pairs
	// one instance's token with another's URL.
	if _, err := c.persistConfigThen(false, func(dst *config.AppConfig) {
		dst.Search.Magnetico = next
	}, func() {
		c.searchToken = effective
		c.cachedSearchClient = nil
	}); err != nil {
		if undo != nil {
			if undoErr := undo(); undoErr != nil {
				err = errors.Join(err, fmt.Errorf("restore the previous token in the system keychain: %w", undoErr))
			}
		}

		return err
	}

	if storedInKeychain && next.TokenStorage != config.CredentialStorageKeychain {
		if err := c.deleteSearchSecret(ctx); err != nil {
			c.currentLogger().Warn("delete search token from system keychain", "provider", magnetico.ProviderID, "error", err)
		}
	}

	return nil
}

// TestSearchProvider runs a minimal search with the given settings. An empty
// token means the stored one.
func (c *Controller) TestSearchProvider(ctx context.Context, cfg config.MagneticoConfig, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		stored, err := c.searchTokenForUse(ctx)
		if err != nil {
			return err
		}
		token = stored
	}
	c.registerSearchToken(token)
	// The check lists a single torrent, so it does not wait as long as a search.
	client, err := magnetico.NewClient(
		magnetico.Config{BaseURL: cfg.BaseURL, Token: token, Timeout: magnetico.DefaultTimeout},
		c.currentLogger(),
		magnetico.WithScrubber(c.secrets.Current),
	)
	if err != nil {
		return err
	}
	_, err = client.Search(ctx, search.Query{Limit: 1})

	return err
}

func (c *Controller) sessionSearchToken() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()

	return c.searchToken
}

var errSearchSettingsChanged = errors.New("the search settings changed, try again")

// searchTokenForUse returns the session token, reading it from the system
// keychain first if that is where it is.
func (c *Controller) searchTokenForUse(ctx context.Context) (string, error) {
	c.stateMu.Lock()
	token := c.searchToken
	cfg := c.config.Search.Magnetico
	var read *keychainRead
	if token == "" && cfg.TokenStorage == config.CredentialStorageKeychain && cfg.KeychainHasToken {
		read = c.joinSearchTokenReadLocked(ctx)
	}
	c.stateMu.Unlock()

	switch {
	case token != "":
		return token, nil
	case read == nil:
		return "", errors.New("no magnetico-web API token is stored; open Settings > Integration and paste it")
	}

	return read.wait(ctx)
}

// keychainRead is one read of the search token from the system keychain,
// shared by everyone who needs the token while it runs, so that a locked
// wallet prompts once.
type keychainRead struct {
	started time.Time
	// saves is the save counter when the read started.
	saves uint64
	done  chan struct{} // closed once token and err are set
	token string
	err   error
}

// joinSearchTokenReadLocked returns the read in progress or starts one. A read
// is replaced when a save made its result useless, or when it has run so long
// that it is taken for stuck. The caller holds stateMu.
func (c *Controller) joinSearchTokenReadLocked(ctx context.Context) *keychainRead {
	saves := c.searchSaves.Load()
	if read := c.searchTokenRead; read != nil && read.saves == saves && time.Since(read.started) < searchKeychainReadTimeout {
		return read
	}
	read := &keychainRead{started: time.Now(), saves: saves, done: make(chan struct{})}
	c.searchTokenRead = read
	// The read outlives the request that started it: others may be waiting,
	// and the keychain ignores cancellation anyway.
	go c.runSearchTokenRead(context.WithoutCancel(ctx), read)

	return read
}

func (c *Controller) runSearchTokenRead(ctx context.Context, read *keychainRead) {
	token, err := c.getSearchSecret(ctx)

	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	defer close(read.done)

	if c.searchTokenRead == read {
		c.searchTokenRead = nil
	}
	switch {
	case err != nil:
		read.err = keychainReadError(err)
	case read.saves%2 != 0 || read.saves != c.searchSaves.Load():
		// A save was writing the keychain: this may be its token, while the
		// URL is still the previous one.
		read.err = errSearchSettingsChanged
	default:
		if c.searchToken == "" {
			c.searchToken = token
		}
		read.token = c.searchToken
	}
}

// wait returns the result of the read, giving up when the caller does or after
// the timeout. The read itself carries on and keeps a token that comes late.
func (r *keychainRead) wait(ctx context.Context) (string, error) {
	timer := time.NewTimer(searchKeychainReadTimeout)
	defer timer.Stop()

	select {
	case <-r.done:
		return r.token, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	case <-timer.C:
		return "", keychainReadError(errKeychainTimeout)
	}
}

// magneticoClient returns the cached client, rebuilding it when the URL or the
// token changed (the config struct doubles as the cache key, like client()).
func (c *Controller) magneticoClient(ctx context.Context) (*magnetico.Client, error) {
	if _, err := c.searchTokenForUse(ctx); err != nil {
		return nil, err
	}

	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	// Read together with the URL: a save publishes the two together.
	if c.searchToken == "" {
		return nil, errSearchSettingsChanged
	}
	key := magnetico.Config{BaseURL: c.config.Search.Magnetico.BaseURL, Token: c.searchToken}
	if c.cachedSearchClient != nil && c.cachedSearchConfig == key {
		return c.cachedSearchClient, nil
	}
	client, err := magnetico.NewClient(key, c.logger, magnetico.WithScrubber(c.secrets.Current))
	if err != nil {
		return nil, err
	}
	c.cachedSearchClient = client
	c.cachedSearchConfig = key

	return client, nil
}

var errNoSecretStore = errors.New("the system keychain is not available")

func keychainReadError(err error) error {
	return fmt.Errorf("read magnetico-web token from the system keychain: %w", err)
}

// getSearchSecret reads the token from the system keychain, waiting as long as
// that takes.
func (c *Controller) getSearchSecret(ctx context.Context) (string, error) {
	if c.secretStore == nil {
		return "", errNoSecretStore
	}
	secret, err := c.secretStore.GetSecret(ctx, magneticoTokenAccount)
	if err != nil {
		return "", err
	}
	c.registerSearchToken(secret)

	return secret, nil
}

// readSearchSecret is getSearchSecret with a bounded wait.
func (c *Controller) readSearchSecret(ctx context.Context) (string, error) {
	secret, err := callWithTimeout(searchKeychainReadTimeout, func() (string, error) {
		return c.getSearchSecret(ctx)
	})
	if err != nil {
		return "", keychainReadError(err)
	}

	return secret, nil
}

// replaceSearchSecret stores the token in the system keychain and returns how
// to undo that. replacing says there is an entry to bring back.
func (c *Controller) replaceSearchSecret(ctx context.Context, token string, replacing bool) (func() error, error) {
	var previous string
	if replacing {
		// Like the write, this waits for a locked wallet.
		stored, err := c.getSearchSecret(ctx)
		if err != nil && !credentials.IsNotStored(err) {
			return nil, keychainReadError(err)
		}
		previous = stored
	}
	if err := c.setSearchSecret(ctx, token); err != nil {
		return nil, err
	}

	return func() error {
		if previous == "" {
			return c.deleteSearchSecret(ctx)
		}

		return c.setSearchSecret(ctx, previous)
	}, nil
}

func (c *Controller) setSearchSecret(ctx context.Context, token string) error {
	if c.secretStore == nil {
		return errNoSecretStore
	}
	if err := c.secretStore.SetSecret(ctx, magneticoTokenAccount, token); err != nil {
		return fmt.Errorf("store magnetico-web token in the system keychain: %w", err)
	}

	return nil
}

func (c *Controller) deleteSearchSecret(ctx context.Context) error {
	if c.secretStore == nil {
		return errNoSecretStore
	}
	return c.secretStore.DeleteSecret(ctx, magneticoTokenAccount)
}

// magneticoProvider is the magnetico-web provider as handed to the UI: it
// resolves the client on each call, so it follows settings changes and defers
// keychain access to the first request.
type magneticoProvider struct {
	controller *Controller
}

var (
	_ search.Provider    = magneticoProvider{}
	_ search.FileBrowser = magneticoProvider{}
)

func (p magneticoProvider) ID() string { return magnetico.ProviderID }

func (p magneticoProvider) Name() string { return magnetico.ProviderName }

func (p magneticoProvider) Capabilities() search.Capabilities { return magnetico.Capabilities() }

func (p magneticoProvider) Search(ctx context.Context, query search.Query) (search.Page, error) {
	client, err := p.controller.magneticoClient(ctx)
	if err != nil {
		return search.Page{}, err
	}

	return client.Search(ctx, query)
}

func (p magneticoProvider) MagnetURI(ctx context.Context, result search.Result) (string, error) {
	client, err := p.controller.magneticoClient(ctx)
	if err != nil {
		return "", err
	}

	return client.MagnetURI(ctx, result)
}

func (p magneticoProvider) ListDir(ctx context.Context, resultID string, dirPath string) (search.DirListing, error) {
	client, err := p.controller.magneticoClient(ctx)
	if err != nil {
		return search.DirListing{}, err
	}

	return client.ListDir(ctx, resultID, dirPath)
}
