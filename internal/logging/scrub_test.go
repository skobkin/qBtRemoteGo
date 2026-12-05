package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

const logFixture = "LOGFIXTURE"

func fixtureRegistry() *secretscrub.Registry {
	registry := secretscrub.NewRegistry()
	registry.Register(secretscrub.Secret{Name: "fixture", Value: logFixture})

	return registry
}

// scrubTestLogger writes text records without timestamps into the buffer.
func scrubTestLogger(source func() *secretscrub.Scrubber) (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	handler := slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			if len(groups) == 0 && attr.Key == slog.TimeKey {
				return slog.Attr{}
			}

			return attr
		},
	})

	return slog.New(newScrubHandler(source, handler)), &buf
}

type panicError struct{}

func (panicError) Error() string { panic("boom " + logFixture) }

type typedNilError struct{ text string }

func (e *typedNilError) Error() string { return e.text }

type deferredSecret struct{}

func (deferredSecret) LogValue() slog.Value { return slog.StringValue("carry " + logFixture) }

type textFixture struct{}

func (textFixture) MarshalText() ([]byte, error) { return []byte("text " + logFixture), nil }

func TestScrubHandlerRedactsEveryPart(t *testing.T) {
	var missing *typedNilError
	tests := []struct {
		name string
		log  func(logger *slog.Logger)
	}{
		{name: "message", log: func(l *slog.Logger) { l.Error("request /" + logFixture + " failed") }},
		{name: "string attribute", log: func(l *slog.Logger) { l.Info("m", "url", "https://h/"+logFixture) }},
		{name: "error attribute", log: func(l *slog.Logger) { l.Info("m", "error", errors.New("got "+logFixture)) }},
		{name: "key", log: func(l *slog.Logger) { l.Info("m", logFixture, 1) }},
		{name: "struct", log: func(l *slog.Logger) { l.Info("m", "creds", struct{ Password string }{logFixture}) }},
		{name: "slice", log: func(l *slog.Logger) { l.Info("m", "links", []string{"a", logFixture}) }},
		{name: "bytes", log: func(l *slog.Logger) { l.Info("m", "body", []byte(logFixture)) }},
		{name: "text marshaler", log: func(l *slog.Logger) { l.Info("m", "v", textFixture{}) }},
		{name: "log valuer", log: func(l *slog.Logger) { l.Info("m", "v", deferredSecret{}) }},
		{name: "panicking error", log: func(l *slog.Logger) { l.Info("m", "error", panicError{}) }},
		{name: "typed nil error", log: func(l *slog.Logger) { l.Info("m", "error", missing, "s", logFixture) }},
		{name: "group attribute", log: func(l *slog.Logger) { l.Info("m", slog.Group("g", "s", logFixture)) }},
		{name: "with attributes", log: func(l *slog.Logger) { l.With("key", logFixture).Info("m") }},
		{name: "with group", log: func(l *slog.Logger) { l.WithGroup("g").With("a", logFixture).Info("m", "b", logFixture) }},
		{name: "group name", log: func(l *slog.Logger) { l.WithGroup(logFixture).Info("m", "a", 1) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger, buf := scrubTestLogger(fixtureRegistry().Current)

			tc.log(logger)

			out := buf.String()
			if out == "" || strings.Contains(out, logFixture) {
				t.Fatalf("not scrubbed: %q", out)
			}
		})
	}
}

// The text handler writes any slice of bytes as text, named types included.
func TestScrubHandlerRedactsNamedByteSlices(t *testing.T) {
	logger, buf := scrubTestLogger(fixtureRegistry().Current)

	logger.Info("m", "body", json.RawMessage(`{"token":"`+logFixture+`"}`))

	if !strings.Contains(buf.String(), "[REDACTED:fixture]") {
		t.Fatalf("not scrubbed: %q", buf.String())
	}
}

// Without a matching secret the output is exactly the text handler's.
func TestScrubHandlerKeepsCleanRecordsUnchanged(t *testing.T) {
	var missing *typedNilError
	log := func(logger *slog.Logger) {
		logger = logger.With("component", "x").WithGroup("outer").With("a", 1)
		logger.Warn("plain message",
			"struct", struct{ A, B string }{"x y", "z"},
			"slice", []string{"a", "b"},
			"map", map[string]int{"k": 1},
			"bytes", []byte("raw"),
			"named_bytes", json.RawMessage("raw"),
			"error", errors.New("boom"),
			"nil", nil,
			"typed_nil", missing,
			slog.Group("inner", "n", 2.5),
			slog.Group("empty"),
		)
		logger.WithGroup("unused").Info("no attributes")
	}
	plain, want := scrubTestLogger(func() *secretscrub.Scrubber { return nil })
	plain = slog.New(plain.Handler().(*scrubHandler).next)
	wrapped, got := scrubTestLogger(fixtureRegistry().Current)

	log(plain)
	log(wrapped)

	if got.String() != want.String() {
		t.Fatalf("output differs:\n got %q\nwant %q", got.String(), want.String())
	}
}

func TestScrubHandlerRedactsSecretsRegisteredLater(t *testing.T) {
	registry := secretscrub.NewRegistry()
	logger, buf := scrubTestLogger(registry.Current)
	derived := logger.With("early", logFixture).WithGroup("g")

	registry.Register(secretscrub.Secret{Name: "late", Value: logFixture})
	derived.Info("saw "+logFixture, "v", logFixture)

	if strings.Contains(buf.String(), logFixture) || strings.Count(buf.String(), "[REDACTED:late]") != 3 {
		t.Fatalf("not scrubbed: %q", buf.String())
	}
}

func TestScrubHandlerKeepsAttributeAttachmentGroup(t *testing.T) {
	logger, buf := scrubTestLogger(fixtureRegistry().Current)

	logger.With("before", 1).WithGroup("g").With("inside", 2).Info("m", "call", 3)

	if got := buf.String(); !strings.Contains(got, "before=1 g.inside=2 g.call=3") {
		t.Fatalf("output = %q", got)
	}
}

func TestScrubHandlerDoesNotMutateCallerGroup(t *testing.T) {
	logger, _ := scrubTestLogger(fixtureRegistry().Current)
	group := slog.Group("g", "s", logFixture)

	logger.Info("m", group)

	if got := group.Value.Group()[0].Value.String(); got != logFixture {
		t.Fatalf("caller's attribute was changed to %q", got)
	}
}

func TestManagerScrubsAcrossReconfiguration(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	cfg := config.LoggingConfig{Level: "info", LogToFile: true}
	manager, err := New(cfg)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	// Loggers made before the registry is set must scrub too.
	early := manager.Logger("early")
	registry := secretscrub.NewRegistry()
	manager.SetSecrets(registry)
	registry.Register(secretscrub.Secret{Name: "fixture", Value: logFixture})
	path := filepath.Join(t.TempDir(), "app.log")

	for _, name := range []string{"first", "second"} {
		if err := manager.Configure(cfg, path); err != nil {
			t.Fatalf("configure: %v", err)
		}
		manager.Logger(name).Info("message " + logFixture)
		slog.Info("default " + logFixture)
	}
	early.Info("early " + logFixture)
	if err := manager.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	data, err := os.ReadFile(path) //nolint:gosec // test file
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(data), logFixture) || strings.Count(string(data), "[REDACTED:fixture]") != 4 {
		t.Fatalf("log file = %s", data)
	}
}
