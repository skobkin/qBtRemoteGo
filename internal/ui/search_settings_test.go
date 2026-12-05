package ui

import (
	"strings"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"github.com/skobkin/qbtremotego/internal/config"
)

func TestMagneticoSettingsShowDetailsOnlyWhenEnabled(t *testing.T) {
	test.NewTempApp(t)
	tests := []struct {
		name    string
		enabled bool
	}{
		{name: "disabled"},
		{name: "enabled", enabled: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			form := newMagneticoSettingsForm(config.MagneticoConfig{Enabled: tc.enabled}, "", false)
			if got := form.details.Visible(); got != tc.enabled {
				t.Fatalf("details visible = %v, want %v", got, tc.enabled)
			}
			form.enabled.SetChecked(!tc.enabled)
			if got := form.details.Visible(); got == tc.enabled {
				t.Fatal("toggling the checkbox should toggle the details")
			}
		})
	}
}

func TestMagneticoSettingsReadsBackValues(t *testing.T) {
	test.NewTempApp(t)
	form := newMagneticoSettingsForm(config.MagneticoConfig{
		Enabled: true, BaseURL: "https://m.example", TokenStorage: config.CredentialStoragePlaintext,
	}, "mgt_old", true)

	if form.token.Text != "mgt_old" || !form.token.Password {
		t.Fatalf("expected the stored token in a password field, got %q", form.token.Text)
	}
	form.baseURL.SetText(" https://other.example ")
	form.token.SetText(" mgt_new ")
	form.storage.SetSelected(searchStorageLabel(config.CredentialStorageNone))

	want := config.MagneticoConfig{
		Enabled: true, BaseURL: "https://other.example", TokenStorage: config.CredentialStorageNone,
	}
	if got := form.config(); got != want {
		t.Fatalf("config = %#v, want %#v", got, want)
	}
	if got := form.tokenInput(); got != "mgt_new" {
		t.Fatalf("token = %q", got)
	}
}

func TestMagneticoSettingsDefaultsToKeychain(t *testing.T) {
	test.NewTempApp(t)
	form := newMagneticoSettingsForm(config.MagneticoConfig{}, "", false)

	if got := form.config().TokenStorage; got != config.CredentialStorageKeychain {
		t.Fatalf("storage = %q, want keychain", got)
	}
	if strings.Contains(form.token.PlaceHolder, "keychain") {
		t.Fatalf("nothing is stored, placeholder = %q", form.token.PlaceHolder)
	}

	stored := newMagneticoSettingsForm(config.MagneticoConfig{TokenStorage: config.CredentialStorageKeychain}, "", true)
	if !strings.Contains(stored.token.PlaceHolder, "leave empty to keep") {
		t.Fatalf("placeholder = %q", stored.token.PlaceHolder)
	}
}

func TestMagneticoSettingsValidate(t *testing.T) {
	test.NewTempApp(t)
	enabled := func(url string, storage config.CredentialStorageMode) config.MagneticoConfig {
		return config.MagneticoConfig{Enabled: true, BaseURL: url, TokenStorage: storage}
	}
	tests := []struct {
		name    string
		cfg     config.MagneticoConfig
		token   string
		stored  bool
		wantErr string
	}{
		{name: "disabled needs nothing", cfg: config.MagneticoConfig{}},
		{name: "URL required", cfg: enabled("", "keychain"), token: "mgt_a", wantErr: "base URL is required"},
		{name: "URL must be valid", cfg: enabled("m.example", "keychain"), token: "mgt_a", wantErr: "scheme and host"},
		{name: "token required", cfg: config.MagneticoConfig{BaseURL: "https://m.example"}, wantErr: "token is required"},
		{name: "bad token", cfg: enabled("https://m.example", "keychain"), token: "mgt a", wantErr: "not allowed"},
		{name: "typed token", cfg: enabled("https://m.example", "keychain"), token: "mgt_a"},
		{name: "stored token", cfg: enabled("https://m.example", "keychain"), stored: true},
		// A session-only token is gone after a restart; that must not block
		// saving unrelated settings.
		{name: "expired session token", cfg: enabled("https://m.example", "none")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			form := newMagneticoSettingsForm(tc.cfg, "", tc.stored)
			if tc.name == "token required" {
				form.enabled.SetChecked(true)
			}
			form.token.SetText(tc.token)

			err := form.validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Only a keychain token, which the form does not show, is kept by an empty
// field; and a hidden field is not validated.
func TestMagneticoSettingsValidateShownAndHiddenTokens(t *testing.T) {
	test.NewTempApp(t)
	form := newMagneticoSettingsForm(config.MagneticoConfig{
		Enabled: true, BaseURL: "https://m.example", TokenStorage: config.CredentialStoragePlaintext,
	}, "mgt_old", true)

	form.token.SetText("")
	if err := form.validate(); err == nil || !strings.Contains(err.Error(), "token is required") {
		t.Fatalf("cleared token: %v", err)
	}

	form.token.SetText("mgt bad")
	form.enabled.SetChecked(false)
	if err := form.validate(); err != nil {
		t.Fatalf("hidden token: %v", err)
	}
}

// After a save moved the token out of the keychain, the next one must not see
// an empty field and remove it.
func TestMagneticoSettingsShowWhatWasSaved(t *testing.T) {
	test.NewTempApp(t)
	cfg := config.MagneticoConfig{
		Enabled: true, BaseURL: "https://m.example", TokenStorage: config.CredentialStorageKeychain,
	}
	form := newMagneticoSettingsForm(cfg, "", true)
	cfg.TokenStorage = config.CredentialStoragePlaintext
	form.storage.SetSelected(searchStorageLabel(cfg.TokenStorage))

	form.saved(cfg, "mgt_moved", true)

	if got := form.tokenInput(); got != "mgt_moved" {
		t.Fatalf("token = %q", got)
	}
	// The shown token is not in the keychain, whatever is selected next.
	form.storage.SetSelected(searchStorageLabel(config.CredentialStorageKeychain))
	if strings.Contains(form.token.PlaceHolder, "keychain") {
		t.Fatalf("placeholder = %q", form.token.PlaceHolder)
	}
}

func TestIntegrationSettingsHasSearchSection(t *testing.T) {
	test.NewTempApp(t)
	form := newMagneticoSettingsForm(config.MagneticoConfig{}, "", false)
	check := func() *widget.Check { return widget.NewCheck("", nil) }

	content := integrationSettingsContent(integrationSettingsControls{
		registerMagnet:   check(),
		registerTorrent:  check(),
		startWithSystem:  check(),
		notifyOnComplete: check(),
		search:           []fyne.CanvasObject{form.root},
	})

	if got := sectionOf(content, form.enabled); got != "Search" {
		t.Fatalf("enable checkbox in section %q, want Search", got)
	}
}

func TestSettingsWindowOffersSearchIntegration(t *testing.T) {
	app := newTorrentTableTestApp(t)
	app.openSettingsWindow()
	t.Cleanup(app.settingsWindow.Close)

	tabs := findSettingsTabs(app.settingsWindow.Content())
	var found bool
	for _, item := range tabs.Items {
		if item.Text != "Integration" {
			continue
		}
		for _, check := range findChecks(item.Content) {
			found = found || check.Text == "Enable magnetico-web integration"
		}
	}
	if !found {
		t.Fatal("the Integration tab has no magnetico-web checkbox")
	}
}
