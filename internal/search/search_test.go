package search

import "testing"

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

func TestCapabilitiesField(t *testing.T) {
	caps := Capabilities{SortFields: []SortField{{Key: "size", Label: "Size"}}}
	if field, ok := caps.Field("size"); !ok || field.Label != "Size" {
		t.Fatalf("Field(size) = %#v, %v", field, ok)
	}
	if _, ok := caps.Field("files"); ok {
		t.Fatal("expected unknown sort key to be reported as unsupported")
	}
}
