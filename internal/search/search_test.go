package search

import (
	"slices"
	"testing"
)

func TestSortFieldUsableWith(t *testing.T) {
	tests := []struct {
		name    string
		minWord int
		query   string
		want    bool
	}{
		{name: "no requirement", minWord: 0, query: "", want: true},
		{name: "empty query", minWord: 3, query: "", want: false},
		{name: "only short words", minWord: 3, query: "ab cd", want: false},
		{name: "one long word", minWord: 3, query: "ab linux", want: true},
		{name: "runes, not bytes", minWord: 3, query: "яя", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			field := SortField{Key: "name", MinQueryWord: tc.minWord}
			if got := field.UsableWith(tc.query); got != tc.want {
				t.Fatalf("UsableWith(%q) = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

func TestCapabilitiesIgnoredWords(t *testing.T) {
	tests := []struct {
		name       string
		minWord    int
		query      string
		ignored    []string
		searchable bool
	}{
		{name: "empty query", minWord: 3},
		{name: "every word counts", query: "a bb", searchable: true},
		{name: "only short words", minWord: 3, query: "4K яя", ignored: []string{"4K", "яя"}},
		{name: "mixed", minWord: 3, query: "ubuntu 24", ignored: []string{"24"}, searchable: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ignored, searchable := Capabilities{MinQueryWord: tc.minWord}.IgnoredWords(tc.query)
			if !slices.Equal(ignored, tc.ignored) || searchable != tc.searchable {
				t.Fatalf("IgnoredWords(%q) = %q, %v", tc.query, ignored, searchable)
			}
		})
	}
}

func TestCapabilitiesField(t *testing.T) {
	caps := Capabilities{SortFields: []SortField{{Key: "size", Label: "Size"}}}
	if field, ok := caps.Field("size"); !ok || field.Label != "Size" {
		t.Fatalf("Field(size) = %#v, %v", field, ok)
	}
	if _, ok := caps.Field("files"); ok {
		t.Fatal("expected unknown sort key to be reported as unsupported")
	}
}
