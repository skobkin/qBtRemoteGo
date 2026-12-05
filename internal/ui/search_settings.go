package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"

	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/search/magnetico"
)

// searchStorageModes are the token storage choices, in display order.
var searchStorageModes = []config.CredentialStorageMode{
	config.CredentialStorageKeychain,
	config.CredentialStoragePlaintext,
	config.CredentialStorageNone,
}

func searchStorageLabel(mode config.CredentialStorageMode) string {
	switch mode {
	case config.CredentialStoragePlaintext:
		return "Plain text in the config file"
	case config.CredentialStorageNone:
		return "None (this session only)"
	default:
		return "System keychain"
	}
}

func searchStorageMode(label string) config.CredentialStorageMode {
	for _, mode := range searchStorageModes {
		if searchStorageLabel(mode) == label {
			return mode
		}
	}

	return config.CredentialStorageKeychain
}

// magneticoSettingsForm is the magnetico-web block of the Search settings: a
// checkbox that reveals the provider's settings.
type magneticoSettingsForm struct {
	initial config.MagneticoConfig
	// stored reports that a token is already available.
	stored bool

	enabled    *widget.Check
	baseURL    *widget.Entry
	token      *widget.Entry
	storage    *widget.Select
	testButton *widget.Button
	status     *widget.Label
	details    *fyne.Container
	root       fyne.CanvasObject
}

// newMagneticoSettingsForm builds the block. token is the stored token when it
// may be shown for editing, empty otherwise.
func newMagneticoSettingsForm(cfg config.MagneticoConfig, token string, stored bool) *magneticoSettingsForm {
	f := &magneticoSettingsForm{initial: cfg, stored: stored}

	f.baseURL = widget.NewEntry()
	f.baseURL.SetPlaceHolder("https://magnetico.example.org")
	f.baseURL.SetText(cfg.BaseURL)
	f.token = widget.NewPasswordEntry()
	f.token.SetText(token)

	labels := make([]string, 0, len(searchStorageModes))
	for _, mode := range searchStorageModes {
		labels = append(labels, searchStorageLabel(mode))
	}
	f.storage = widget.NewSelect(labels, func(string) { f.syncTokenPlaceholder() })
	f.storage.SetSelected(searchStorageLabel(cfg.TokenStorage))

	status, statusScroll := newPinnedStatus()
	f.status = status
	f.testButton = widget.NewButton("Test", nil)

	f.details = container.NewVBox(
		widget.NewForm(
			widget.NewFormItem("Base URL", f.baseURL),
			widget.NewFormItem("API token", f.token),
			widget.NewFormItem("Token storage", f.storage),
		),
		f.testButton,
		statusScroll,
	)

	f.enabled = widget.NewCheck("Enable "+magnetico.ProviderName+" integration", nil)
	f.enabled.OnChanged = func(checked bool) {
		if checked {
			f.details.Show()
		} else {
			f.details.Hide()
		}
	}
	f.details.Hide()
	f.enabled.SetChecked(cfg.Enabled)
	f.root = container.NewVBox(f.enabled, f.details)

	return f
}

func (f *magneticoSettingsForm) syncTokenPlaceholder() {
	if f.keepsStored() && searchStorageMode(f.storage.Selected) == config.CredentialStorageKeychain {
		f.token.SetPlaceHolder("Stored in the system keychain — leave empty to keep")

		return
	}
	f.token.SetPlaceHolder("mgt_…")
}

// keepsStored reports that saving an empty field keeps the stored token: one in
// the system keychain, which the form does not show.
func (f *magneticoSettingsForm) keepsStored() bool {
	return f.stored && f.initial.TokenStorage == config.CredentialStorageKeychain
}

// saved shows what a save stored, so that another save from the same window
// starts from it: an empty field would otherwise remove a token that has just
// left the keychain.
func (f *magneticoSettingsForm) saved(cfg config.MagneticoConfig, token string, stored bool) {
	f.initial, f.stored = cfg, stored
	f.token.SetText(token)
	f.syncTokenPlaceholder()
}

// setTester wires the Test button. test runs off the UI thread.
func (f *magneticoSettingsForm) setTester(test func(ctx context.Context, cfg config.MagneticoConfig, token string) error) {
	f.testButton.OnTapped = func() {
		cfg, token := f.config(), f.tokenInput()
		f.testButton.Disable()
		f.status.SetText("Testing connection...")
		go func() {
			err := test(context.Background(), cfg, token)
			fyne.Do(func() {
				f.testButton.Enable()
				if err != nil {
					f.status.SetText("Connection test failed: " + err.Error())

					return
				}
				f.status.SetText("Connection successful.")
			})
		}()
	}
}

// config returns the edited settings, without the token.
func (f *magneticoSettingsForm) config() config.MagneticoConfig {
	return config.MagneticoConfig{
		Enabled:      f.enabled.Checked,
		BaseURL:      strings.TrimSpace(f.baseURL.Text),
		TokenStorage: searchStorageMode(f.storage.Selected),
	}
}

func (f *magneticoSettingsForm) tokenInput() string {
	return strings.TrimSpace(f.token.Text)
}

// validate checks the settings of an enabled provider. Those of a disabled one
// are hidden, and must not block saving.
func (f *magneticoSettingsForm) validate() error {
	cfg, token := f.config(), f.tokenInput()
	if !cfg.Enabled {
		return nil
	}
	if token != "" {
		if err := magnetico.ValidateToken(token); err != nil {
			return fmt.Errorf("%s: %w", magnetico.ProviderName, err)
		}
	}
	if cfg.BaseURL == "" {
		return errors.New(magnetico.ProviderName + ": base URL is required")
	}
	if _, err := magnetico.NormalizeBaseURL(cfg.BaseURL); err != nil {
		return fmt.Errorf("%s: %w", magnetico.ProviderName, err)
	}
	// A session-only token does not survive a restart; asking for it again must
	// not block saving unrelated settings.
	sessionOnlyBefore := f.initial.Enabled && f.initial.TokenStorage == config.CredentialStorageNone &&
		cfg.TokenStorage == config.CredentialStorageNone
	if token == "" && !f.keepsStored() && !sessionOnlyBefore {
		return errors.New(magnetico.ProviderName + ": API token is required")
	}

	return nil
}
