package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"

	keyring "github.com/zalando/go-keyring"
)

const (
	serviceName = "qbtremotego"
	accountName = "connection/default"
)

type State string

const (
	StateAvailable   State = "available"
	StateLocked      State = "locked"
	StateUnavailable State = "unavailable"
	StateUnsupported State = "unsupported"
	// StateInvalid means the keychain answered and holds an entry, but its
	// payload cannot be decoded — distinct from "nothing stored" so a corrupt
	// entry is never mistaken for missing credentials.
	StateInvalid State = "invalid"
)

type Credentials struct {
	Username string
	Password string
	APIKey   string
}

type Status struct {
	Backend string
	State   State
	Message string
}

type Store interface {
	Status(context.Context) Status
	Get(context.Context) (Credentials, error)
	Set(context.Context, Credentials) error
	Delete(context.Context) error
}

// SecretStore keeps single secrets, each in its own keychain entry named by
// account. The store returned by NewStore implements it. A missing entry is
// reported by GetSecret as an error that satisfies IsNotStored.
type SecretStore interface {
	GetSecret(ctx context.Context, account string) (string, error)
	SetSecret(ctx context.Context, account string, secret string) error
	DeleteSecret(ctx context.Context, account string) error
}

type Error struct {
	state State
	err   error
}

func (e *Error) Error() string {
	if e == nil || e.err == nil {
		return ""
	}

	return e.err.Error()
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.err
}

func (e *Error) State() State {
	if e == nil {
		return StateUnavailable
	}

	return e.state
}

type keyringStore struct {
	get func(service, user string) (string, error)
	set func(service, user, password string) error
	del func(service, user string) error
}

type payload struct {
	Username string `json:"username"`
	Password string `json:"password"`
	APIKey   string `json:"api_key,omitempty"`
}

func NewStore() Store {
	return &keyringStore{
		get: keyring.Get,
		set: keyring.Set,
		del: keyring.Delete,
	}
}

func NewStoreForTests(
	get func(service, user string) (string, error),
	set func(service, user, password string) error,
	del func(service, user string) error,
) Store {
	return &keyringStore{get: get, set: set, del: del}
}

func (s *keyringStore) Status(ctx context.Context) Status {
	_, err := s.Get(ctx)
	switch {
	case err == nil:
		return Status{
			Backend: backendName(),
			State:   StateAvailable,
			Message: "System keychain is available.",
		}
	case errors.Is(err, keyring.ErrNotFound):
		return Status{
			Backend: backendName(),
			State:   StateAvailable,
			Message: "System keychain is available.",
		}
	default:
		var credErr *Error
		if errors.As(err, &credErr) {
			return statusForState(backendName(), credErr.State(), credErr.Error())
		}

		return statusForState(backendName(), StateUnavailable, err.Error())
	}
}

func (s *keyringStore) Get(_ context.Context) (Credentials, error) {
	raw, err := s.get(serviceName, accountName)
	if err != nil {
		return Credentials{}, classifyError("read keychain credentials", err)
	}

	var stored payload
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return Credentials{}, &Error{
			state: StateInvalid,
			err:   fmt.Errorf("decode keychain credentials: %w", err),
		}
	}

	return Credentials(stored), nil
}

func (s *keyringStore) Set(_ context.Context, creds Credentials) error {
	//nolint:gosec // Credentials must be serialized before handing them to the system keychain backend.
	data, err := json.Marshal(payload{
		Username: strings.TrimSpace(creds.Username),
		Password: creds.Password,
		APIKey:   strings.TrimSpace(creds.APIKey),
	})
	if err != nil {
		return fmt.Errorf("encode keychain credentials: %w", err)
	}

	if err := s.set(serviceName, accountName, string(data)); err != nil {
		return classifyError("write keychain credentials", err)
	}

	return nil
}

func (s *keyringStore) Delete(_ context.Context) error {
	err := s.del(serviceName, accountName)
	if err == nil || errors.Is(err, keyring.ErrNotFound) {
		return nil
	}

	return classifyError("delete keychain credentials", err)
}

// GetSecret implements SecretStore.
func (s *keyringStore) GetSecret(_ context.Context, account string) (string, error) {
	secret, err := s.get(serviceName, account)
	if err != nil {
		return "", classifyError("read keychain secret", err)
	}

	return secret, nil
}

// SetSecret implements SecretStore.
func (s *keyringStore) SetSecret(_ context.Context, account string, secret string) error {
	if err := s.set(serviceName, account, secret); err != nil {
		return classifyError("write keychain secret", err)
	}

	return nil
}

// DeleteSecret implements SecretStore.
func (s *keyringStore) DeleteSecret(_ context.Context, account string) error {
	err := s.del(serviceName, account)
	if err == nil || errors.Is(err, keyring.ErrNotFound) {
		return nil
	}

	return classifyError("delete keychain secret", err)
}

func statusForState(backend string, state State, detail string) Status {
	message := detail
	if message == "" {
		switch state {
		case StateLocked:
			message = "System keychain is locked."
		case StateUnsupported:
			message = "System keychain is not supported on this platform."
		case StateInvalid:
			message = "The stored keychain credentials are unreadable."
		default:
			message = "System keychain is unavailable."
		}
	}

	return Status{
		Backend: backend,
		State:   state,
		Message: message,
	}
}

func classifyError(op string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, keyring.ErrNotFound):
		return err
	case errors.Is(err, keyring.ErrUnsupportedPlatform):
		return &Error{
			state: StateUnsupported,
			err:   fmt.Errorf("%s: %w", op, err),
		}
	default:
		text := strings.ToLower(err.Error())
		state := StateUnavailable
		if strings.Contains(text, "locked") || strings.Contains(text, "unlock") || strings.Contains(text, "prompt") {
			state = StateLocked
		}

		return &Error{
			state: state,
			err:   fmt.Errorf("%s: %w", op, err),
		}
	}
}

func backendName() string {
	switch runtime.GOOS {
	case "windows":
		return "Windows Credential Manager"
	case "linux", "freebsd", "openbsd", "netbsd", "dragonfly":
		return "Secret Service"
	default:
		return "System keychain"
	}
}

// BackendName reports the human-readable name of the system keychain backend
// on this platform (e.g. "Secret Service" on Linux) so callers can label
// statuses without performing a keyring probe.
func BackendName() string {
	return backendName()
}

// IsNotStored reports whether err means the keychain answered but holds no
// entry for this app — as opposed to the keychain being unavailable, locked,
// or returning an unreadable payload. Callers that persist a marker saying
// credentials were stored can use this to tell "not loaded yet" from
// "nothing stored".
func IsNotStored(err error) bool {
	return errors.Is(err, keyring.ErrNotFound)
}
