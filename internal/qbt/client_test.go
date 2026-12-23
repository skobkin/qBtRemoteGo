package qbt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSplitRemotePath(t *testing.T) {
	parent, prefix := splitRemotePath("/home/user/downloads/abc")
	if parent != "/home/user/downloads/" || prefix != "abc" {
		t.Fatalf("unexpected split: %q %q", parent, prefix)
	}

	parent, prefix = splitRemotePath("C:\\data\\")
	if parent != "C:\\data\\" || prefix != "" {
		t.Fatalf("unexpected trailing split: %q %q", parent, prefix)
	}
}

func TestNewClientRejectsUnsupportedURLs(t *testing.T) {
	t.Parallel()

	credentialedURL := (&url.URL{
		Scheme: "https",
		User:   url.UserPassword("user", "pass"),
		Host:   "example.com",
	}).String()

	tests := []struct {
		name string
		url  string
		want string
	}{
		{
			name: "unsupported scheme",
			url:  "ftp://example.com",
			want: "connection URL must use http or https",
		},
		{
			name: "embedded credentials",
			url:  credentialedURL,
			want: "connection URL must not include embedded credentials",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := NewClient(ClientConfig{URL: tc.url}, slog.Default())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

func TestParseHostOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		value     string
		wantHost  string
		wantPort  string
		wantError string
	}{
		{name: "empty disables override", value: "", wantHost: "", wantPort: ""},
		{name: "whitespace disables override", value: "   ", wantHost: "", wantPort: ""},
		{name: "hostname", value: "internal.domain.tld", wantHost: "internal.domain.tld", wantPort: ""},
		{name: "hostname trimmed", value: " internal.domain.tld\n", wantHost: "internal.domain.tld", wantPort: ""},
		{name: "ipv4", value: "192.168.0.5", wantHost: "192.168.0.5", wantPort: ""},
		{name: "bare ipv6", value: "::1", wantHost: "::1", wantPort: ""},
		{name: "bare full ipv6", value: "::1:8080", wantHost: "::1:8080", wantPort: ""},
		{name: "bracketed ipv6", value: "[::1]", wantHost: "::1", wantPort: ""},
		{name: "bracketed ipv6 with port", value: "[::1]:8083", wantHost: "::1", wantPort: "8083"},
		{name: "hostname with port", value: "internal.domain.tld:8080", wantHost: "internal.domain.tld", wantPort: "8080"},
		{name: "ipv4 with port", value: "192.168.0.5:8080", wantHost: "192.168.0.5", wantPort: "8080"},
		{
			name:      "pasted URL rejected",
			value:     "https://internal.example",
			wantError: "not a URL",
		},
		{
			name:      "path rejected",
			value:     "internal.example/api",
			wantError: "not a URL",
		},
		{
			name:      "userinfo rejected",
			value:     "user@internal.example",
			wantError: "not a URL",
		},
		{
			name:      "space rejected",
			value:     "internal example",
			wantError: "not a URL",
		},
		{
			name:      "port only rejected",
			value:     ":8080",
			wantError: "must not be empty",
		},
		{
			name:      "trailing colon rejected",
			value:     "192.168.0.5:",
			wantError: "must be a number",
		},
		{
			name:      "bracketed trailing colon rejected",
			value:     "[::1]:",
			wantError: "must be a number",
		},
		{
			name:      "non-numeric port rejected",
			value:     "192.168.0.5:notaport",
			wantError: "must be a number",
		},
		{
			name:      "zero port rejected",
			value:     "192.168.0.5:0",
			wantError: "must be a number",
		},
		{
			name:      "port out of range rejected",
			value:     "192.168.0.5:70000",
			wantError: "must be a number",
		},
		{
			name:      "bracketed port out of range rejected",
			value:     "[::1]:70000",
			wantError: "must be a number",
		},
		{
			name:      "unclosed bracket rejected",
			value:     "[::1",
			wantError: "must close the bracketed IPv6 address",
		},
		{
			name:      "text after bracket rejected",
			value:     "[::1]8083",
			wantError: `may only add ":port"`,
		},
		{
			name:      "unbracketed multi-colon host rejected",
			value:     "internal:example:8080",
			wantError: "must wrap IPv6 addresses in brackets",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			host, port, err := parseHostOverride(tc.value)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected error containing %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if host != tc.wantHost || port != tc.wantPort {
				t.Fatalf("parseHostOverride(%q) = (%q, %q), want (%q, %q)", tc.value, host, port, tc.wantHost, tc.wantPort)
			}
		})
	}
}

func TestOverrideDialAddr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		addr         string
		urlHost      string
		overrideHost string
		overridePort string
		want         string
	}{
		{
			name:         "bare override keeps scheme default port",
			addr:         "torrent.example:443",
			urlHost:      "torrent.example",
			overrideHost: "192.168.0.5",
			want:         "192.168.0.5:443",
		},
		{
			name:         "bare override keeps explicit URL port",
			addr:         "torrent.example:8080",
			urlHost:      "torrent.example",
			overrideHost: "internal.example",
			want:         "internal.example:8080",
		},
		{
			name:         "override port replaces URL port",
			addr:         "torrent.example:443",
			urlHost:      "torrent.example",
			overrideHost: "192.168.0.5",
			overridePort: "8443",
			want:         "192.168.0.5:8443",
		},
		{
			name:         "ipv6 override host is bracketed",
			addr:         "torrent.example:443",
			urlHost:      "torrent.example",
			overrideHost: "2001:db8::1",
			want:         "[2001:db8::1]:443",
		},
		{
			name:         "host match is case-insensitive",
			addr:         "Torrent.Example:443",
			urlHost:      "torrent.example",
			overrideHost: "192.168.0.5",
			want:         "192.168.0.5:443",
		},
		{
			name:         "ipv6 URL host matches",
			addr:         "[2001:db8::2]:443",
			urlHost:      "2001:db8::2",
			overrideHost: "192.168.0.5",
			want:         "192.168.0.5:443",
		},
		{
			name:         "other host passes through unchanged",
			addr:         "proxy.example:3128",
			urlHost:      "torrent.example",
			overrideHost: "192.168.0.5",
			want:         "proxy.example:3128",
		},
		{
			name:         "malformed addr passes through unchanged",
			addr:         "noport",
			urlHost:      "noport",
			overrideHost: "192.168.0.5",
			want:         "noport",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := overrideDialAddr(tc.addr, tc.urlHost, tc.overrideHost, tc.overridePort)
			if got != tc.want {
				t.Fatalf("overrideDialAddr(%q, %q, %q, %q) = %q, want %q", tc.addr, tc.urlHost, tc.overrideHost, tc.overridePort, got, tc.want)
			}
		})
	}
}

func TestNewClientRejectsInvalidHostOverrides(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		hostOverride string
		want         string
	}{
		{
			name:         "URL value",
			hostOverride: "https://internal.example",
			want:         "not a URL",
		},
		{
			name:         "unclosed bracket",
			hostOverride: "[::1",
			want:         "must close the bracketed IPv6 address",
		},
		{
			name:         "bad port",
			hostOverride: "192.168.0.5:notaport",
			want:         "must be a number between 1 and 65535",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := NewClient(ClientConfig{URL: "https://torrent.example", HostOverride: tc.hostOverride}, slog.Default())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

// Regression guard for the unset case: an empty host override must leave the
// transport's dialer exactly as the cloned DefaultTransport provides it, so
// dialing behaves as before the feature existed.
func TestHostOverrideEmptyKeepsDefaultDial(t *testing.T) {
	t.Parallel()

	plain, err := NewClient(ClientConfig{URL: "https://torrent.example"}, slog.Default())
	if err != nil {
		t.Fatalf("new client without override: %v", err)
	}
	plainDial := reflect.ValueOf(plain.httpClient.Transport.(*http.Transport).DialContext).Pointer()

	withOverride, err := NewClient(ClientConfig{URL: "https://torrent.example", HostOverride: "192.168.0.5"}, slog.Default())
	if err != nil {
		t.Fatalf("new client with override: %v", err)
	}
	overrideDial := reflect.ValueOf(withOverride.httpClient.Transport.(*http.Transport).DialContext).Pointer()

	if plainDial != reflect.ValueOf(http.DefaultTransport.(*http.Transport).DialContext).Pointer() {
		t.Fatal("expected empty host override to keep the default transport dialer")
	}
	if overrideDial == plainDial {
		t.Fatal("expected host override to replace the transport dialer")
	}
}

func TestHostOverrideDialsOverrideHost(t *testing.T) {
	t.Parallel()

	newServer := func(t *testing.T, record *[]string) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*record = append(*record, r.Host)
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = io.WriteString(w, "Ok.")
			case "/api/v2/app/version":
				_, _ = io.WriteString(w, "5.1.2")
			default:
				http.NotFound(w, r)
			}
		}))
	}

	// Control: with no override configured, dialing works exactly as before —
	// the request reaches the URL host and carries its Host header.
	t.Run("no override dials the URL host as usual", func(t *testing.T) {
		t.Parallel()

		var hosts []string
		server := newServer(t, &hosts)
		defer server.Close()

		client, err := NewClient(ClientConfig{URL: server.URL, Username: "user", Password: "pass"}, slog.Default())
		if err != nil {
			t.Fatalf("new client: %v", err)
		}
		if err := client.TestConnection(context.Background()); err != nil {
			t.Fatalf("test connection: %v", err)
		}
		serverHost := server.Listener.Addr().String()
		if len(hosts) != 2 || hosts[0] != serverHost || hosts[1] != serverHost {
			t.Fatalf("expected every request to carry the URL host %q, got %q", serverHost, hosts)
		}
	})

	// torrent.invalid never resolves, so any successful request must have been
	// dialed through the override while r.Host still carries the URL host.
	t.Run("override dials override host and keeps URL host header", func(t *testing.T) {
		t.Parallel()

		var hosts []string
		server := newServer(t, &hosts)
		defer server.Close()

		_, port, err := net.SplitHostPort(server.Listener.Addr().String())
		if err != nil {
			t.Fatalf("split server address: %v", err)
		}
		publicURL := fmt.Sprintf("http://torrent.invalid:%s", port)

		client, err := NewClient(ClientConfig{URL: publicURL, Username: "user", Password: "pass", HostOverride: "127.0.0.1"}, slog.Default())
		if err != nil {
			t.Fatalf("new client: %v", err)
		}
		if err := client.TestConnection(context.Background()); err != nil {
			t.Fatalf("test connection: %v", err)
		}
		wantHost := "torrent.invalid:" + port
		if len(hosts) != 2 || hosts[0] != wantHost || hosts[1] != wantHost {
			t.Fatalf("expected every request to carry the URL host %q, got %q", wantHost, hosts)
		}
	})

	t.Run("override with explicit port", func(t *testing.T) {
		t.Parallel()

		var hosts []string
		server := newServer(t, &hosts)
		defer server.Close()

		serverAddr := server.Listener.Addr().String()
		_, port, err := net.SplitHostPort(serverAddr)
		if err != nil {
			t.Fatalf("split server address: %v", err)
		}

		client, err := NewClient(ClientConfig{
			URL:          fmt.Sprintf("http://torrent.invalid:%s", port),
			Username:     "user",
			Password:     "pass",
			HostOverride: serverAddr,
		}, slog.Default())
		if err != nil {
			t.Fatalf("new client: %v", err)
		}
		if err := client.TestConnection(context.Background()); err != nil {
			t.Fatalf("test connection: %v", err)
		}
		wantHost := "torrent.invalid:" + port
		if len(hosts) != 2 || hosts[0] != wantHost || hosts[1] != wantHost {
			t.Fatalf("expected every request to carry the URL host %q, got %q", wantHost, hosts)
		}
	})

	// Negative control for the tests above: without an override the unresolvable
	// URL host must fail, proving nothing silently redirects traffic.
	t.Run("no override to unresolvable host fails", func(t *testing.T) {
		t.Parallel()

		var hosts []string
		server := newServer(t, &hosts)
		defer server.Close()

		_, port, err := net.SplitHostPort(server.Listener.Addr().String())
		if err != nil {
			t.Fatalf("split server address: %v", err)
		}

		client, err := NewClient(ClientConfig{URL: fmt.Sprintf("http://torrent.invalid:%s", port), Username: "user", Password: "pass"}, slog.Default())
		if err != nil {
			t.Fatalf("new client: %v", err)
		}
		if err := client.TestConnection(context.Background()); err == nil {
			t.Fatal("expected the unresolvable URL host to fail without an override")
		}
		if len(hosts) != 0 {
			t.Fatalf("expected no request to reach the server, got %q", hosts)
		}
	})
}

func TestExecuteRejectsUnexpectedRequestTarget(t *testing.T) {
	t.Parallel()

	client, err := NewClient(ClientConfig{URL: "https://example.com/qbt"}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	req, err := client.newRequest(context.Background(), http.MethodGet, "app/version", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	req.URL = &url.URL{
		Scheme: "https",
		Host:   "evil.example",
		Path:   "/qbt/api/v2/app/version",
	}

	resp, err := client.execute(req)
	if resp != nil {
		defer resp.Body.Close()
	}
	if err == nil {
		t.Fatal("expected execute to reject unexpected host")
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		t.Fatalf("expected validation error before transport call, got %v", err)
	}
	if !strings.Contains(err.Error(), "unexpected host") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoginAcceptsLegacyOKBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/app/version":
			_, _ = io.WriteString(w, "5.1.2")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if err := client.TestConnection(context.Background()); err != nil {
		t.Fatalf("test connection: %v", err)
	}
}

func TestLoginAcceptsNoContentWithPortNamedSessionCookie(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			// The session cookie must stay non-Secure: the test server is plain
			// HTTP and the jar would not resend a Secure cookie, breaking the
			// session check below.
			http.SetCookie(w, &http.Cookie{ //nolint:gosec
				Name:     "QBT_SID_8112",
				Value:    "test-value",
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/app/version":
			cookie, err := r.Cookie("QBT_SID_8112")
			if err != nil {
				t.Fatalf("expected non-legacy session cookie: %v", err)
			}
			if cookie.Value != "test-value" {
				t.Fatalf("unexpected cookie value: %q", cookie.Value)
			}
			_, _ = io.WriteString(w, "5.2.0")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if err := client.TestConnection(context.Background()); err != nil {
		t.Fatalf("test connection: %v", err)
	}
}

func TestLoginRejectsFailsBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Fails.")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "bad-pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	err = client.TestConnection(context.Background())
	if err == nil {
		t.Fatal("expected authentication failure")
	}
	if !strings.Contains(err.Error(), "authentication failed: Fails.") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoginRejectsErrorStatus(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "bad-pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	err = client.TestConnection(context.Background())
	if err == nil {
		t.Fatal("expected login status failure")
	}
	if !strings.Contains(err.Error(), "auth/login returned 403 Forbidden") {
		t.Fatalf("expected auth/login status in error, got %v", err)
	}
}

func TestVersionReturnsServerVersion(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/app/version":
			_, _ = io.WriteString(w, "5.2.5")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	version, err := client.Version(context.Background())
	if err != nil {
		t.Fatalf("server version: %v", err)
	}
	if version != "5.2.5" {
		t.Fatalf("unexpected version: %q", version)
	}
}

const testAPIKey = "qbt_" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestAPIKeySkipsLoginAndSendsBearer(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			t.Fatalf("API key auth must never call auth/login")
		}
		switch r.URL.Path {
		case "/api/v2/app/version":
			if got := r.Header.Get("Authorization"); got != "Bearer "+testAPIKey {
				t.Fatalf("unexpected Authorization header: %q", got)
			}
			_, _ = io.WriteString(w, "5.2.0")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:    server.URL,
		APIKey: testAPIKey,
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if err := client.TestConnection(context.Background()); err != nil {
		t.Fatalf("test connection: %v", err)
	}
}

func TestAPIKeySendsBearerOnAllRequestKinds(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testAPIKey {
			t.Fatalf("unexpected Authorization header on %s: %q", r.URL.Path, got)
		}
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v2/torrents/stop":
			_, _ = io.WriteString(w, "{}")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:    server.URL,
		APIKey: testAPIKey,
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if _, err := client.Torrents(context.Background()); err != nil {
		t.Fatalf("fetch torrents: %v", err)
	}
	if err := client.Stop(context.Background(), []string{"abc"}); err != nil {
		t.Fatalf("stop torrent: %v", err)
	}
}

func TestNewClientRejectsMalformedAPIKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		apiKey string
		want   string
	}{
		{
			name:   "too short",
			apiKey: "qbt_abc",
			want:   "invalid API key",
		},
		{
			name:   "missing prefix",
			apiKey: strings.Repeat("a", 32),
			want:   "invalid API key",
		},
		{
			name:   "invalid character in secret part",
			apiKey: "qbt_" + strings.Repeat("a", 27) + "!",
			want:   "invalid API key",
		},
		{
			name:   "valid key",
			apiKey: testAPIKey,
			want:   "",
		},
		{
			name:   "digits and mixed case are valid",
			apiKey: "qbt_" + strings.Repeat("zZ9", 9) + "x",
			want:   "",
		},
		{
			name:   "surrounding whitespace is trimmed",
			apiKey: "  " + testAPIKey + "\n",
			want:   "",
		},
		{
			name:   "empty key means password auth",
			apiKey: "",
			want:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := NewClient(ClientConfig{URL: "https://example.com", APIKey: tc.apiKey}, slog.Default())
			if tc.want == "" {
				if err != nil {
					t.Fatalf("expected success, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

func TestTestConnectionAPIKeyFailureHint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
	}{
		{
			name:   "unauthorized",
			status: http.StatusUnauthorized,
		},
		{
			name:   "forbidden",
			status: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/app/version" {
					t.Fatalf("unexpected path: %s", r.URL.Path)
				}
				http.Error(w, "denied", tc.status)
			}))
			defer server.Close()

			client, err := NewClient(ClientConfig{
				URL:    server.URL,
				APIKey: testAPIKey,
			}, slog.Default())
			if err != nil {
				t.Fatalf("new client: %v", err)
			}

			err = client.TestConnection(context.Background())
			if err == nil {
				t.Fatal("expected connection failure")
			}
			message := err.Error()
			if !strings.Contains(message, "may have failed") {
				t.Fatalf("expected cautious API key hint, got %v", err)
			}
			if !strings.Contains(message, "v5.2.0") {
				t.Fatalf("expected version requirement in hint, got %v", err)
			}
			if !strings.Contains(message, "proxy") {
				t.Fatalf("expected server/proxy denial mention, got %v", err)
			}
			if got := strings.Count(message, http.StatusText(tc.status)); got != 1 {
				t.Fatalf("expected status text exactly once, got %d in: %s", got, message)
			}
		})
	}

	t.Run("password mode keeps generic error", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = io.WriteString(w, "Ok.")
			case "/api/v2/app/version":
				http.Error(w, "denied", http.StatusForbidden)
			default:
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
		}))
		defer server.Close()

		client, err := NewClient(ClientConfig{
			URL:      server.URL,
			Username: "user",
			Password: "pass",
		}, slog.Default())
		if err != nil {
			t.Fatalf("new client: %v", err)
		}

		err = client.TestConnection(context.Background())
		if err == nil {
			t.Fatal("expected connection failure")
		}
		message := err.Error()
		if !strings.Contains(message, "app/version returned 403 Forbidden") {
			t.Fatalf("expected generic error, got %v", err)
		}
		if strings.Contains(message, "may have failed") {
			t.Fatalf("did not expect API key hint in password mode, got %v", err)
		}
	})
}

func TestDirectorySuggestionsFiltersPrefix(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/qbt/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/qbt/api/v2/app/getDirectoryContent":
			_, _ = io.WriteString(w, `["/data/alpha","/data/beta","/data/alpine"]`)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL + "/qbt",
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	items, _, err := client.DirectorySuggestions(context.Background(), "/data/al")
	if err != nil {
		t.Fatalf("directory suggestions: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("unexpected items: %#v", items)
	}
}

// The typed path is reported missing only when the server says so: its 404
// text is translatable and shared with unknown endpoints, and its listing
// leaves out hidden directories. A path the listing doesn't settle is left to
// CheckDirectory, so that the matches don't wait for it.
func TestDirectorySuggestionsReportsMissingDirectory(t *testing.T) {
	directories := map[string]string{
		"/":              `["/data"]`,
		"/data":          `["/data/alpha","/data/alpine"]`,
		"/data/alpha":    `[]`,
		"/data/ALPINE":   `[]`, // as a server that ignores case answers
		"/data/.hidden":  `[]`,
		`D:\`:            `[]`,
		"/broken-parent": "",
	}

	tests := []struct {
		name        string
		path        string
		unsupported bool
		wantItems   int
		// wantUnconfirmed is a listing that doesn't settle whether the path
		// exists. wantMissing and wantErr describe the final outcome, from
		// whichever of the two calls gives it.
		wantUnconfirmed bool
		wantMissing     bool
		wantErr         bool
		wantCheckErr    bool
	}{
		{name: "existing directory", path: "/data/alpha", wantItems: 1},
		{name: "existing with trailing slash", path: "/data/alpha/"},
		{name: "hidden directory left out of the listing", path: "/data/.hidden", wantUnconfirmed: true},
		{name: "hidden directory with surrounding spaces", path: " /data/.hidden ", wantUnconfirmed: true},
		{name: "partial name", path: "/data/al", wantItems: 2, wantUnconfirmed: true, wantMissing: true},
		{name: "new directory", path: "/data/new", wantUnconfirmed: true, wantMissing: true},
		{name: "new directory with surrounding spaces", path: " /data/new ", wantUnconfirmed: true, wantMissing: true},
		{name: "new directory with trailing slash", path: "/data/new/", wantMissing: true},
		{name: "new nested directory", path: "/data/new/sub", wantMissing: true},
		{name: "new directory on a Windows drive", path: `D:\new\sub`, wantMissing: true},
		{name: "new directory on a UNC share", path: `\\nas\share\new\sub`, wantMissing: true},
		{name: "new drive-less Windows directory", path: `\data\new\sub`, wantMissing: true},
		{name: "case differs and the server minds", path: "/data/Alpha", wantItems: 1, wantUnconfirmed: true, wantMissing: true},
		{name: "case differs and the server ignores it", path: "/data/ALPINE", wantItems: 1, wantUnconfirmed: true},
		{name: "relative path", path: "movies/new"},
		{name: "home shorthand", path: "~/downloads"},
		{name: "failed existence check", path: "/broken-parent", wantUnconfirmed: true, wantCheckErr: true},
		{name: "server without the endpoint", path: "/data/new/sub", unsupported: true, wantErr: true},
		{name: "server failure", path: "/broken-parent/sub", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v2/auth/login" {
					_, _ = io.WriteString(w, "Ok.")
					return
				}
				dir := r.URL.Query().Get("dirPath")
				if len(dir) > 1 && dir != `D:\` {
					dir = strings.TrimRight(dir, `/\`)
				}
				listing, found := directories[dir]
				switch {
				case tt.unsupported || !found:
					http.Error(w, "Not Found", http.StatusNotFound)
				case listing == "":
					http.Error(w, "boom", http.StatusInternalServerError)
				default:
					_, _ = io.WriteString(w, listing)
				}
			}))
			defer server.Close()

			client, err := NewClient(ClientConfig{URL: server.URL, Username: "user", Password: "pass"}, slog.Default())
			if err != nil {
				t.Fatalf("new client: %v", err)
			}

			items, unconfirmed, err := client.DirectorySuggestions(context.Background(), tt.path)
			if unconfirmed != tt.wantUnconfirmed {
				t.Errorf("unconfirmed = %v, want %v", unconfirmed, tt.wantUnconfirmed)
			}
			if unconfirmed {
				if err != nil {
					t.Fatalf("unconfirmed listing with error %v", err)
				}
				err = client.CheckDirectory(context.Background(), tt.path)
				if got := err != nil && !errors.Is(err, ErrDirectoryNotExist); got != tt.wantCheckErr {
					t.Errorf("check failure = %v (error %v), want %v", got, err, tt.wantCheckErr)
				}
				if tt.wantCheckErr {
					err = nil
				}
			}
			if got := errors.Is(err, ErrDirectoryNotExist); got != tt.wantMissing {
				t.Errorf("missing = %v (error %v), want %v", got, err, tt.wantMissing)
			}
			if got := err != nil && !errors.Is(err, ErrDirectoryNotExist); got != tt.wantErr {
				t.Errorf("failure = %v (error %v), want %v", got, err, tt.wantErr)
			}
			if len(items) != tt.wantItems {
				t.Errorf("items %#v, want %d", items, tt.wantItems)
			}
		})
	}
}

// The matches for a partly typed name must not wait for a second request.
func TestDirectorySuggestionsListsOnce(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			_, _ = io.WriteString(w, "Ok.")
			return
		}
		requests = append(requests, r.URL.Query().Get("dirPath"))
		_, _ = io.WriteString(w, `["/data/alpha","/data/alpine"]`)
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{URL: server.URL, Username: "user", Password: "pass"}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if _, _, err := client.DirectorySuggestions(context.Background(), "/data/al"); err != nil {
		t.Fatalf("directory suggestions: %v", err)
	}
	if want := []string{"/data/"}; !reflect.DeepEqual(requests, want) {
		t.Fatalf("requested %#v, want %#v", requests, want)
	}

	// A relative path is not something the server can be asked about.
	requests = nil
	if err := client.CheckDirectory(context.Background(), "movies/new"); err != nil || len(requests) != 0 {
		t.Fatalf("relative path check: error %v, requests %#v, want neither", err, requests)
	}
}

func TestDefaultSavePathLoadsServerValue(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/app/defaultSavePath":
			_, _ = io.WriteString(w, "/srv/downloads")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	path, err := client.DefaultSavePath(context.Background())
	if err != nil {
		t.Fatalf("default save path: %v", err)
	}
	if path != "/srv/downloads" {
		t.Fatalf("unexpected path: %q", path)
	}
}

func TestTorrentsDecodesMagnetURI(t *testing.T) {
	var torrent Torrent
	if err := json.Unmarshal([]byte(`{"hash":"abc","name":"sample","magnet_uri":"magnet:?xt=urn:btih:abc"}`), &torrent); err != nil {
		t.Fatalf("decode torrent: %v", err)
	}
	if torrent.MagnetURI != "magnet:?xt=urn:btih:abc" {
		t.Fatalf("unexpected magnet URI: %q", torrent.MagnetURI)
	}
}

func TestForceRecheckPostsHashes(t *testing.T) {
	testHashesAction(t, "/api/v2/torrents/recheck", func(ctx context.Context, client *Client, hashes []string) error {
		return client.ForceRecheck(ctx, hashes)
	})
}

func TestForceReannouncePostsHashes(t *testing.T) {
	testHashesAction(t, "/api/v2/torrents/reannounce", func(ctx context.Context, client *Client, hashes []string) error {
		return client.ForceReannounce(ctx, hashes)
	})
}

func TestSetLocationPostsHashesAndLocation(t *testing.T) {
	values := testHashesAction(t, "/api/v2/torrents/setLocation", func(ctx context.Context, client *Client, hashes []string) error {
		return client.SetLocation(ctx, hashes, "/data/new")
	})
	if got := values.Get("location"); got != "/data/new" {
		t.Fatalf("unexpected location: %q", got)
	}
}

func TestRenamePostsHashAndName(t *testing.T) {
	var (
		contentType string
		payload     string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/torrents/rename":
			if r.Method != http.MethodPost {
				t.Fatalf("unexpected method: %s", r.Method)
			}
			contentType = r.Header.Get("Content-Type")
			data, _ := io.ReadAll(r.Body)
			payload = string(data)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if err := client.Rename(context.Background(), "a", "New name"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if contentType != "application/x-www-form-urlencoded" {
		t.Fatalf("unexpected content type: %q", contentType)
	}
	values, err := url.ParseQuery(payload)
	if err != nil {
		t.Fatalf("parse payload: %v", err)
	}
	if got := values.Get("hash"); got != "a" {
		t.Fatalf("unexpected hash: %q", got)
	}
	if got := values.Get("name"); got != "New name" {
		t.Fatalf("unexpected name: %q", got)
	}
}

func TestRenameFilePostsPaths(t *testing.T) {
	testRenameContentPostsPaths(t, "/api/v2/torrents/renameFile", func(ctx context.Context, c *Client, oldPath, newPath string) error {
		return c.RenameFile(ctx, "a", oldPath, newPath)
	})
}

func TestRenameFolderPostsPaths(t *testing.T) {
	testRenameContentPostsPaths(t, "/api/v2/torrents/renameFolder", func(ctx context.Context, c *Client, oldPath, newPath string) error {
		return c.RenameFolder(ctx, "a", oldPath, newPath)
	})
}

func testRenameContentPostsPaths(t *testing.T, wantEndpoint string, call func(context.Context, *Client, string, string) error) {
	t.Helper()

	// Surrounding spaces must reach the server untouched.
	const (
		oldPath = " Season 1/old name "
		newPath = "Season 1/new name"
	)

	var (
		contentType string
		payload     string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case wantEndpoint:
			if r.Method != http.MethodPost {
				t.Fatalf("unexpected method: %s", r.Method)
			}
			contentType = r.Header.Get("Content-Type")
			data, _ := io.ReadAll(r.Body)
			payload = string(data)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if err := call(context.Background(), client, oldPath, newPath); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if contentType != "application/x-www-form-urlencoded" {
		t.Fatalf("unexpected content type: %q", contentType)
	}
	values, err := url.ParseQuery(payload)
	if err != nil {
		t.Fatalf("parse payload: %v", err)
	}
	if got := values.Get("hash"); got != "a" {
		t.Fatalf("unexpected hash: %q", got)
	}
	if got := values.Get("oldPath"); got != oldPath {
		t.Fatalf("unexpected oldPath: %q", got)
	}
	if got := values.Get("newPath"); got != newPath {
		t.Fatalf("unexpected newPath: %q", got)
	}
}

func TestRenameContentConflictReportsServerMessage(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		message  string
		call     func(context.Context, *Client) error
	}{
		{
			name:     "file",
			endpoint: "/api/v2/torrents/renameFile",
			message:  "The file already exists: 'b.mkv'.",
			call: func(ctx context.Context, c *Client) error {
				return c.RenameFile(ctx, "a", "a.mkv", "b.mkv")
			},
		},
		{
			name:     "folder",
			endpoint: "/api/v2/torrents/renameFolder",
			message:  "The folder already exists: 'Extras'.",
			call: func(ctx context.Context, c *Client) error {
				return c.RenameFolder(ctx, "a", "Bonus", "Extras")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/auth/login":
					_, _ = io.WriteString(w, "Ok.")
				case tt.endpoint:
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, tt.message)
				default:
					t.Fatalf("unexpected path: %s", r.URL.Path)
				}
			}))
			defer server.Close()

			client, err := NewClient(ClientConfig{
				URL:      server.URL,
				Username: "user",
				Password: "pass",
			}, slog.Default())
			if err != nil {
				t.Fatalf("new client: %v", err)
			}

			err = tt.call(context.Background(), client)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.message) || !strings.Contains(err.Error(), "409") {
				t.Fatalf("error should carry the status and server message: %v", err)
			}
		})
	}
}

func testHashesAction(t *testing.T, wantPath string, action func(context.Context, *Client, []string) error) url.Values {
	t.Helper()

	var payload string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case wantPath:
			if r.Method != http.MethodPost {
				t.Fatalf("unexpected method: %s", r.Method)
			}
			data, _ := io.ReadAll(r.Body)
			payload = string(data)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if err := action(context.Background(), client, []string{"a", "b"}); err != nil {
		t.Fatalf("post hashes action: %v", err)
	}
	values, err := url.ParseQuery(payload)
	if err != nil {
		t.Fatalf("parse payload: %v", err)
	}
	if got := values.Get("hashes"); got != "a|b" {
		t.Fatalf("unexpected hashes: %q", got)
	}
	return values
}

func TestAddTorrentEncodesMagnetFields(t *testing.T) {
	var (
		contentType string
		payload     []byte
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/torrents/add":
			contentType = r.Header.Get("Content-Type")
			payload, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	dl := 12
	req := AddRequest{
		SourceType:         SourceMagnet,
		MagnetLinks:        []string{"magnet:?xt=urn:btih:abc"},
		ManagementMode:     "auto",
		SavePath:           "/data",
		StartTorrent:       false,
		SequentialDownload: true,
		SkipHashCheck:      true,
		DownloadLimitKiB:   &dl,
		ContentLayout:      "Original",
	}

	if _, err := client.AddTorrent(context.Background(), req); err != nil {
		t.Fatalf("add torrent: %v", err)
	}

	if !strings.HasPrefix(contentType, "multipart/form-data; boundary=") {
		t.Fatalf("unexpected content type: %q", contentType)
	}
	boundary := strings.TrimPrefix(contentType, "multipart/form-data; boundary=")
	reader := multipart.NewReader(bytes.NewReader(payload), boundary)
	fields := map[string]string{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("next part: %v", err)
		}
		data, _ := io.ReadAll(part)
		fields[part.FormName()] = string(data)
	}

	if fields["urls"] == "" || fields["autoTMM"] != "true" || fields["stopped"] != "true" {
		t.Fatalf("unexpected fields: %#v", fields)
	}
	if fields["dlLimit"] != "12288" {
		t.Fatalf("unexpected dlLimit: %q", fields["dlLimit"])
	}
	// qBittorrent 5.3 renamed skip_checking to seedMode; older versions only
	// read the old name.
	if fields["skip_checking"] != "true" || fields["seedMode"] != "true" {
		t.Fatalf("unexpected hash check fields: %#v", fields)
	}
}

func TestAddTorrentUploadsFile(t *testing.T) {
	var sawFilename string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/torrents/add":
			mediaType := r.Header.Get("Content-Type")
			boundary := strings.TrimPrefix(mediaType, "multipart/form-data; boundary=")
			reader := multipart.NewReader(r.Body, boundary)
			for {
				part, err := reader.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("read multipart: %v", err)
				}
				if part.FormName() == "torrents" {
					sawFilename = part.FileName()
				}
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "sample.torrent")
	if err := os.WriteFile(path, []byte("torrent-bytes"), 0o600); err != nil {
		t.Fatalf("write torrent: %v", err)
	}

	if _, err := client.AddTorrent(context.Background(), AddRequest{
		SourceType:      SourceTorrentFile,
		TorrentFilePath: path,
		StartTorrent:    true,
	}); err != nil {
		t.Fatalf("add torrent file: %v", err)
	}

	if sawFilename != "sample.torrent" {
		t.Fatalf("unexpected filename: %q", sawFilename)
	}
}

func TestServerStateLoadsFreeSpaceAndSlowMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/sync/maindata":
			if got := r.URL.Query().Get("rid"); got != "0" {
				t.Fatalf("unexpected rid: %q", got)
			}
			_, _ = io.WriteString(w, `{"server_state":{"free_space_on_disk":5368709120,"use_alt_speed_limits":true}}`)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	state, err := client.ServerState(context.Background())
	if err != nil {
		t.Fatalf("server state: %v", err)
	}
	if state.FreeSpaceOnDisk != 5368709120 || !state.UseAltSpeedLimits {
		t.Fatalf("unexpected state: %#v", state)
	}
}

func TestClientReauthenticatesAfterSessionExpiry(t *testing.T) {
	var logins atomic.Int32
	var expired atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			logins.Add(1)
			// The session cookie must stay non-Secure: the test server is plain
			// HTTP and the jar would not resend a Secure cookie.
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "session"}) //nolint:gosec
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/torrents/info":
			if expired.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "expired session")

				return
			}
			_, _ = io.WriteString(w, "[]")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	ctx := context.Background()
	if _, err := client.Torrents(ctx); err != nil {
		t.Fatalf("initial torrents fetch: %v", err)
	}

	expired.Store(true)
	if _, err := client.Torrents(ctx); err == nil {
		t.Fatalf("expected expired session to fail the request")
	}

	expired.Store(false)
	if _, err := client.Torrents(ctx); err != nil {
		t.Fatalf("torrents fetch after re-login: %v", err)
	}

	if got := logins.Load(); got != 2 {
		t.Fatalf("expected a fresh login after session expiry, got %d logins", got)
	}
}

func TestConcurrentRequestsPerformSingleLogin(t *testing.T) {
	var logins atomic.Int32
	// loginStarted signals each entry into the login handler; release gates the
	// reply so every goroutine that decided to log in is parked inside the
	// handler before any of them can mark the client authenticated.
	loginStarted := make(chan struct{}, 8)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			logins.Add(1)
			loginStarted <- struct{}{}
			<-release
			// The session cookie must stay non-Secure: the test server is plain
			// HTTP and the jar would not resend a Secure cookie.
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "session"}) //nolint:gosec
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/torrents/info":
			_, _ = io.WriteString(w, "[]")
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	const goroutines = 8
	start := make(chan struct{})
	errs := make([]error, goroutines)
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()

			<-start
			_, errs[i] = client.Torrents(context.Background())
		}()
	}
	close(start)

	select {
	case <-loginStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected a login attempt to start")
	}
	close(release)

	wg.Wait()

	if got := logins.Load(); got != 1 {
		t.Fatalf("expected concurrent first requests to share one login, got %d", got)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
}

func TestPlainEndpointsReauthenticateAfterSessionExpiry(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		action func(context.Context, *Client) error
	}{
		{
			name: "app/version",
			path: "/api/v2/app/version",
			action: func(ctx context.Context, client *Client) error {
				_, err := client.Version(ctx)

				return err
			},
		},
		{
			name: "app/defaultSavePath",
			path: "/api/v2/app/defaultSavePath",
			action: func(ctx context.Context, client *Client) error {
				_, err := client.DefaultSavePath(ctx)

				return err
			},
		},
		{
			name: "torrents/add",
			path: "/api/v2/torrents/add",
			action: func(ctx context.Context, client *Client) error {
				_, err := client.AddTorrent(ctx, AddRequest{
					SourceType:  SourceMagnet,
					MagnetLinks: []string{"magnet:?xt=urn:btih:abc"},
				})

				return err
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var logins atomic.Int32
			var expired atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/auth/login":
					logins.Add(1)
					// The session cookie must stay non-Secure: the test server is
					// plain HTTP and the jar would not resend a Secure cookie.
					http.SetCookie(w, &http.Cookie{Name: "SID", Value: "session"}) //nolint:gosec
					_, _ = io.WriteString(w, "Ok.")
				case tc.path:
					if expired.Load() {
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, "expired session")

						return
					}
					_, _ = io.WriteString(w, "/srv/downloads")
				default:
					t.Fatalf("unexpected path: %s", r.URL.Path)
				}
			}))
			defer server.Close()

			client, err := NewClient(ClientConfig{
				URL:      server.URL,
				Username: "user",
				Password: "pass",
			}, slog.Default())
			if err != nil {
				t.Fatalf("new client: %v", err)
			}

			ctx := context.Background()
			if err := tc.action(ctx, client); err != nil {
				t.Fatalf("initial request: %v", err)
			}

			// The session expired: the endpoint must fail once, drop the cached
			// session, and succeed after a fresh login on the next call.
			expired.Store(true)
			if err := tc.action(ctx, client); err == nil {
				t.Fatal("expected expired session to fail the request")
			}

			expired.Store(false)
			if err := tc.action(ctx, client); err != nil {
				t.Fatalf("request after re-login: %v", err)
			}

			if got := logins.Load(); got != 2 {
				t.Fatalf("expected a fresh login after session expiry, got %d logins", got)
			}
		})
	}
}

func TestTorrentDetailsEndpointsDecodeResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/torrents/properties":
			if got := r.URL.Query().Get("hash"); got != "abc" {
				t.Fatalf("unexpected properties hash param: %q", got)
			}
			_, _ = io.WriteString(w, `{"name":"Demo","hash":"abc","infohash_v1":"v1","infohash_v2":"v2","time_elapsed":3600,"share_ratio":1.5,"private":true,"progress":0.25}`)
		case "/api/v2/torrents/files":
			if got := r.URL.Query().Get("hash"); got != "abc" {
				t.Fatalf("unexpected files hash param: %q", got)
			}
			_, _ = io.WriteString(w, `[{"index":0,"name":"dir/file.bin","size":100,"progress":0.5,"priority":1,"availability":0.75,"piece_range":[0,3]}]`)
		case "/api/v2/torrents/trackers":
			if got := r.URL.Query().Get("hash"); got != "abc" {
				t.Fatalf("unexpected trackers hash param: %q", got)
			}
			_, _ = io.WriteString(w, `[{"url":"udp://tracker","tier":0,"status":2,"msg":"","num_peers":10,"num_seeds":5,"num_leeches":3,"num_downloaded":7}]`)
		case "/api/v2/torrents/webseeds":
			if got := r.URL.Query().Get("hash"); got != "abc" {
				t.Fatalf("unexpected webseeds hash param: %q", got)
			}
			_, _ = io.WriteString(w, `[{"url":"https://seed.example/file"}]`)
		case "/api/v2/sync/torrentPeers":
			if got := r.URL.Query().Get("hash"); got != "abc" {
				t.Fatalf("unexpected peers hash param: %q", got)
			}
			if got := r.URL.Query().Get("rid"); got != "0" {
				t.Fatalf("unexpected peers rid param: %q", got)
			}
			_, _ = io.WriteString(w, `{"rid":1,"full_update":true,"show_flags":false,"peers":{"1.2.3.4:6881":{"ip":"1.2.3.4","port":6881,"client":"qBittorrent","progress":0.7,"dl_speed":100,"up_speed":200,"downloaded":300,"uploaded":400,"connection":"uTP","flags":"D","flags_desc":"Downloading","relevance":1}}}`)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		URL:      server.URL,
		Username: "user",
		Password: "pass",
	}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	properties, err := client.TorrentProperties(context.Background(), "abc")
	if err != nil {
		t.Fatalf("TorrentProperties() error = %v", err)
	}
	if properties.Name != "Demo" || properties.Hash != "abc" || properties.ShareRatio != 1.5 {
		t.Fatalf("unexpected properties: %#v", properties)
	}
	if properties.Private == nil || !*properties.Private {
		t.Fatalf("expected private flag to decode: %#v", properties.Private)
	}

	files, err := client.TorrentFiles(context.Background(), "abc")
	if err != nil {
		t.Fatalf("TorrentFiles() error = %v", err)
	}
	if len(files) != 1 || files[0].Name != "dir/file.bin" || files[0].PieceRange[1] != 3 {
		t.Fatalf("unexpected files: %#v", files)
	}

	trackers, err := client.TorrentTrackers(context.Background(), "abc")
	if err != nil {
		t.Fatalf("TorrentTrackers() error = %v", err)
	}
	if len(trackers) != 1 || trackers[0].Peers != 10 || trackers[0].Status != 2 {
		t.Fatalf("unexpected trackers: %#v", trackers)
	}

	webSeeds, err := client.TorrentWebSeeds(context.Background(), "abc")
	if err != nil {
		t.Fatalf("TorrentWebSeeds() error = %v", err)
	}
	if len(webSeeds) != 1 || webSeeds[0].URL == "" {
		t.Fatalf("unexpected web seeds: %#v", webSeeds)
	}

	peers, err := client.TorrentPeers(context.Background(), "abc", 0)
	if err != nil {
		t.Fatalf("TorrentPeers() error = %v", err)
	}
	if peers.RID != 1 || len(peers.Peers) != 1 {
		t.Fatalf("unexpected peers envelope: %#v", peers)
	}
	if peer := peers.Peers["1.2.3.4:6881"]; peer.Client != "qBittorrent" || peer.Connection != "uTP" {
		t.Fatalf("unexpected peer payload: %#v", peer)
	}
}

func TestToggleSpeedLimitsModePostsToTransferEndpoint(t *testing.T) {
	t.Parallel()

	var toggled int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/transfer/toggleSpeedLimitsMode":
			if r.Method != http.MethodPost {
				t.Errorf("method %s, want POST", r.Method)
			}
			toggled++
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{URL: server.URL, Username: "user", Password: "pass"}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if err := client.ToggleSpeedLimitsMode(context.Background()); err != nil {
		t.Fatalf("toggle speed limits mode: %v", err)
	}
	if toggled != 1 {
		t.Fatalf("toggle endpoint called %d times, want 1", toggled)
	}
}

func TestCategoriesDetailedReturnsSortedSavePaths(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/torrents/categories":
			_, _ = io.WriteString(w, `{"movies":{"name":"movies","savePath":"/data/movies"},"iso":{"name":"iso","savePath":""}}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{URL: server.URL, Username: "user", Password: "pass"}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	got, err := client.CategoriesDetailed(context.Background())
	if err != nil {
		t.Fatalf("categories: %v", err)
	}
	want := []Category{{Name: "iso"}, {Name: "movies", SavePath: "/data/movies"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("categories = %+v, want %+v", got, want)
	}

	names, err := client.Categories(context.Background())
	if err != nil {
		t.Fatalf("category names: %v", err)
	}
	if len(names) != 2 || names[0] != "iso" || names[1] != "movies" {
		t.Fatalf("category names = %v, want [iso movies]", names)
	}
}

func TestTorrentsDecodesExtraColumnFields(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/torrents/info":
			_, _ = io.WriteString(w, `[{"hash":"h","ratio":1.25,"num_seeds":5,"num_complete":120,"num_leechs":2,"num_incomplete":30,"category":"iso","tags":"linux, debian","uploaded":4096}]`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{URL: server.URL, Username: "user", Password: "pass"}, slog.Default())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	torrents, err := client.Torrents(context.Background())
	if err != nil {
		t.Fatalf("torrents: %v", err)
	}
	got := torrents[0]
	if got.Ratio != 1.25 || got.NumSeeds != 5 || got.NumComplete != 120 || got.NumLeechs != 2 ||
		got.NumIncomplete != 30 || got.Category != "iso" || got.Tags != "linux, debian" || got.Uploaded != 4096 {
		t.Fatalf("decoded torrent %+v", got)
	}
}
