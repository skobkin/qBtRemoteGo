package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/search"
	"github.com/skobkin/qbtremotego/internal/search/magnetico"
)

// magneticoTokenAccount names the keychain entry of the magnetico-web token.
const magneticoTokenAccount = "search/magnetico"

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
// An empty token keeps the stored one, moving it if the storage mode changed.
// On error nothing is persisted.
func (c *Controller) SaveSearchSettings(ctx context.Context, cfg config.SearchConfig, token string) error {
	token = strings.TrimSpace(token)
	c.registerSearchToken(token)
	next := cfg.Magnetico
	next.BaseURL = strings.TrimSpace(next.BaseURL)
	previous := c.Config().Search.Magnetico
	storedInKeychain := previous.TokenStorage == config.CredentialStorageKeychain && previous.KeychainHasToken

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
	if effective == "" {
		effective = c.sessionSearchToken()
	}
	next.Token = ""
	next.KeychainHasToken = false

	switch next.TokenStorage {
	case config.CredentialStorageKeychain:
		next.KeychainHasToken = storedInKeychain
		if token != "" || (!storedInKeychain && effective != "") {
			if err := c.setSearchSecret(ctx, effective); err != nil {
				return err
			}
			next.KeychainHasToken = true
		}
	case config.CredentialStoragePlaintext, config.CredentialStorageNone:
		// The token has to be read before its keychain entry goes away.
		if effective == "" && storedInKeychain {
			stored, err := c.readSearchSecret(ctx)
			if err != nil {
				return err
			}
			effective = stored
		}
		if next.TokenStorage == config.CredentialStoragePlaintext {
			next.Token = effective
		}
	default:
		return fmt.Errorf("unsupported token storage: %q", next.TokenStorage)
	}

	if _, err := c.persistConfig(false, func(dst *config.AppConfig) {
		dst.Search.Magnetico = next
	}); err != nil {
		return err
	}

	c.stateMu.Lock()
	c.searchToken = effective
	c.cachedSearchClient = nil
	c.stateMu.Unlock()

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
	client, err := magnetico.NewClient(magnetico.Config{BaseURL: cfg.BaseURL, Token: token}, c.currentLogger(),
		magnetico.WithScrubber(c.secrets.Current))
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

// searchTokenForUse returns the session token, reading it from the system
// keychain first if that is where it is.
func (c *Controller) searchTokenForUse(ctx context.Context) (string, error) {
	c.stateMu.RLock()
	token := c.searchToken
	cfg := c.config.Search.Magnetico
	c.stateMu.RUnlock()

	if token != "" {
		return token, nil
	}
	if cfg.TokenStorage != config.CredentialStorageKeychain || !cfg.KeychainHasToken {
		return "", errors.New("no magnetico-web API token is stored; open Settings > Integration and paste it")
	}

	stored, err := c.readSearchSecret(ctx)
	if err != nil {
		return "", err
	}

	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	// A save may have set a newer token while the keychain was being read.
	if c.searchToken == "" {
		c.searchToken = stored
	}

	return c.searchToken, nil
}

// magneticoClient returns the cached client, rebuilding it when the URL or the
// token changed (the config struct doubles as the cache key, like client()).
func (c *Controller) magneticoClient(ctx context.Context) (*magnetico.Client, error) {
	token, err := c.searchTokenForUse(ctx)
	if err != nil {
		return nil, err
	}

	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	key := magnetico.Config{BaseURL: c.config.Search.Magnetico.BaseURL, Token: token}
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

func (c *Controller) readSearchSecret(ctx context.Context) (string, error) {
	if c.secretStore == nil {
		return "", errNoSecretStore
	}
	secret, err := callWithTimeout(startupCredentialTimeout, func() (string, error) {
		return c.secretStore.GetSecret(ctx, magneticoTokenAccount)
	})
	if err != nil {
		return "", fmt.Errorf("read magnetico-web token from the system keychain: %w", err)
	}
	c.registerSearchToken(secret)

	return secret, nil
}

func (c *Controller) setSearchSecret(ctx context.Context, token string) error {
	if c.secretStore == nil {
		return errNoSecretStore
	}
	_, err := callWithTimeout(startupCredentialTimeout, func() (struct{}, error) {
		return struct{}{}, c.secretStore.SetSecret(ctx, magneticoTokenAccount, token)
	})
	if err != nil {
		return fmt.Errorf("store magnetico-web token in the system keychain: %w", err)
	}

	return nil
}

func (c *Controller) deleteSearchSecret(ctx context.Context) error {
	if c.secretStore == nil {
		return errNoSecretStore
	}
	_, err := callWithTimeout(startupCredentialTimeout, func() (struct{}, error) {
		return struct{}{}, c.secretStore.DeleteSecret(ctx, magneticoTokenAccount)
	})

	return err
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
