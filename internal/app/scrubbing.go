package app

import (
	"github.com/skobkin/qbtremotego/internal/credentials"
	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

// Secrets returns the registry of the credentials the controller has seen:
// stored, typed or received. The API clients and the logger scrub with it.
func (c *Controller) Secrets() *secretscrub.Registry {
	return c.secrets
}

// registerCredentials adds qBittorrent credentials to the registry. The
// username is left out: a generic word would mangle unrelated text.
func (c *Controller) registerCredentials(creds credentials.Credentials) {
	c.secrets.Register(
		secretscrub.Secret{Name: "password", Value: creds.Password},
		secretscrub.Secret{Name: "api-key", Value: creds.APIKey},
	)
}

func (c *Controller) registerSearchToken(token string) {
	c.secrets.Register(secretscrub.Secret{Name: "magnetico-token", Value: token})
}

// preferencePasswords are the server preferences that hold passwords.
var preferencePasswords = []string{
	"web_ui_password", "proxy_password", "mail_notification_password", "dyndns_password",
}

// registerPreferences adds the passwords among changed server preferences to
// the registry.
func (c *Controller) registerPreferences(changes map[string]any) {
	for _, key := range preferencePasswords {
		if value, ok := changes[key].(string); ok {
			c.secrets.Register(secretscrub.Secret{Name: key, Value: value})
		}
	}
}
