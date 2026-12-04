package secretscrub

import (
	"strings"
	"sync"
	"testing"
)

func TestRegistryScrubsSecretsRegisteredLater(t *testing.T) {
	t.Parallel()

	registry := NewRegistry()
	source := registry.Current
	if got := source().Scrub("value FIRSTFIXTURE"); got != "value FIRSTFIXTURE" {
		t.Fatalf("empty registry changed text: %q", got)
	}

	registry.Register(Secret{Name: "first", Value: "FIRSTFIXTURE"})
	registry.Register(Secret{Name: "second", Value: "SECONDFIXTURE"})

	got := source().Scrub("FIRSTFIXTURE and SECONDFIXTURE")
	if got != "[REDACTED:first] and [REDACTED:second]" {
		t.Fatalf("Scrub = %q", got)
	}
}

func TestRegistryRegistersDerivedForms(t *testing.T) {
	t.Parallel()

	registry := NewRegistry()
	registry.Register(Secret{Name: "password", Value: " pa\"ss\tFIXTURE \n"})

	for _, rendered := range []string{
		"raw  pa\"ss\tFIXTURE \n",
		"trimmed pa\"ss\tFIXTURE",
		`quoted pa\"ss\tFIXTURE`,
		`quoted raw  pa\"ss\tFIXTURE \n`,
	} {
		if got := registry.Current().Scrub(rendered); strings.Contains(got, "FIXTURE") {
			t.Fatalf("%q was scrubbed to %q", rendered, got)
		}
	}
}

func TestRegistryIgnoresBlankValuesAndNilReceiver(t *testing.T) {
	t.Parallel()

	registry := NewRegistry()
	registry.Register(Secret{Name: "empty"}, Secret{Name: "blank", Value: "   "})
	if got := registry.Current().Scrub("a   b"); got != "a   b" {
		t.Fatalf("blank secrets must not be registered: %q", got)
	}

	var missing *Registry
	missing.Register(Secret{Name: "x", Value: "y"})
	if got := missing.Current().Scrub("y"); got != "y" {
		t.Fatalf("nil registry changed text: %q", got)
	}
}

func TestRegistryConcurrentUse(t *testing.T) {
	t.Parallel()

	registry := NewRegistry()
	var group sync.WaitGroup
	for _, value := range []string{"AAAFIXTURE", "BBBFIXTURE", "CCCFIXTURE", "DDDFIXTURE"} {
		group.Go(func() {
			registry.Register(Secret{Name: "v", Value: value})
			_ = registry.Current().Scrub(value)
		})
	}
	group.Wait()

	for _, value := range []string{"AAAFIXTURE", "BBBFIXTURE", "CCCFIXTURE", "DDDFIXTURE"} {
		if got := registry.Current().Scrub(value); got != "[REDACTED:v]" {
			t.Fatalf("lost a registration: %q", got)
		}
	}
}
