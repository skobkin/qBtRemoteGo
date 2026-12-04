package secretscrub

import (
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Registry holds the secrets an application learns while running and serves
// the Scrubber for them. Secrets are only ever added: a replaced credential
// can still show up in the error of a request that was in flight.
//
// A nil Registry is valid and scrubs nothing.
type Registry struct {
	mu      sync.Mutex
	secrets []Secret
	known   map[string]bool
	current atomic.Pointer[Scrubber]
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{known: map[string]bool{}}
}

// Current returns the scrubber for the secrets registered so far. Its method
// value serves as a scrubber source for code that outlives settings changes.
func (r *Registry) Current() *Scrubber {
	if r == nil {
		return nil
	}

	return r.current.Load()
}

// Register adds secrets, along with the trimmed and quoted renderings that
// remote services and error messages carry. Blank values are ignored.
func (r *Registry) Register(secrets ...Secret) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	changed := false
	for _, secret := range secrets {
		for _, form := range derivedForms(secret) {
			if r.known[form.Value] {
				continue
			}
			r.known[form.Value] = true
			r.secrets = append(r.secrets, form)
			changed = true
		}
	}
	if changed {
		r.current.Store(New(r.secrets))
	}
}

// derivedForms lists a secret as configured, trimmed (HTTP headers strip the
// surrounding space) and, for both, as %q renders them in error messages.
func derivedForms(secret Secret) []Secret {
	trimmed := strings.TrimSpace(secret.Value)
	if trimmed == "" {
		return nil
	}

	forms := []Secret{secret}
	if trimmed != secret.Value {
		forms = append(forms, Secret{Name: secret.Name, Value: trimmed})
	}
	for _, form := range forms {
		quoted := strconv.Quote(form.Value)
		if inner := quoted[1 : len(quoted)-1]; inner != form.Value {
			forms = append(forms, Secret{Name: form.Name, Value: inner})
		}
	}

	return forms
}
