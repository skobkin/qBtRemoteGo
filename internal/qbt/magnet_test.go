package qbt

import (
	"strings"
	"testing"
)

func TestParseInfoHash(t *testing.T) {
	const (
		v1     = "0123456789abcdef0123456789abcdef01234567"
		base32 = "AERUKZ4JVPG66AJDIVTYTK6N54ASGRLH"
		v2     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbbbbbbbbbbbbbbbbbbbbbb"
	)

	tests := []struct {
		name string
		line string
		want InfoHash
	}{
		{"hex", "magnet:?xt=urn:btih:" + v1 + "&dn=x", InfoHash{V1: v1}},
		{"uppercase hex", "magnet:?dn=x&xt=urn:btih:" + strings.ToUpper(v1), InfoHash{V1: v1}},
		{"base32", "magnet:?xt=urn:btih:" + base32, InfoHash{V1: v1}},
		{"lowercase base32", "magnet:?xt=urn:btih:" + strings.ToLower(base32), InfoHash{V1: v1}},
		{"v2", "magnet:?xt=urn:btmh:1220" + v2, InfoHash{V2: v2}},
		{"hybrid", "magnet:?xt=urn:btih:" + v1 + "&xt=urn:btmh:1220" + v2, InfoHash{V1: v1, V2: v2}},
		{"numbered xt", "magnet:?xt.1=urn:btih:" + v1, InfoHash{V1: v1}},
		{"percent-encoded", "magnet:?xt=urn%3Abtih%3A" + v1, InfoHash{V1: v1}},
		{"surrounding spaces", "  magnet:?xt=urn:btih:" + v1 + "\r", InfoHash{V1: v1}},
		{"bare v1 hex", strings.ToUpper(v1), InfoHash{V1: v1}},
		{"bare base32", base32, InfoHash{V1: v1}},
		{"bare v2", v2, InfoHash{V2: v2}},
		{"no hash", "magnet:?dn=x", InfoHash{}},
		{"short hash", "magnet:?xt=urn:btih:abc", InfoHash{}},
		{"not hex", "magnet:?xt=urn:btih:" + strings.Repeat("z", 40), InfoHash{}},
		{"wrong multihash", "magnet:?xt=urn:btmh:1320" + v2, InfoHash{}},
		{"url", "https://example.org/" + v1 + ".torrent", InfoHash{}},
		{"text", "not a link", InfoHash{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseInfoHash(tt.line); got != tt.want {
				t.Fatalf("ParseInfoHash(%q) = %+v, want %+v", tt.line, got, tt.want)
			}
		})
	}
}

func TestInfoHashMatching(t *testing.T) {
	v1 := strings.Repeat("1", 40)
	v2 := strings.Repeat("2", 64)
	cut := v2[:40]

	tests := []struct {
		name    string
		hash    InfoHash
		torrent Torrent
		id      string
		want    bool
	}{
		{"v1 by hash", InfoHash{V1: v1}, Torrent{Hash: v1}, v1, true},
		{"v1 of a hybrid torrent", InfoHash{V1: v1}, Torrent{Hash: cut, InfoHashV1: v1, InfoHashV2: v2}, v1, true},
		{"v2 by the cut hash", InfoHash{V2: v2}, Torrent{Hash: cut}, cut, true},
		{"hybrid link, v1 torrent", InfoHash{V1: v1, V2: v2}, Torrent{Hash: v1, InfoHashV1: v1}, v1, true},
		{"hybrid link listed under v2", InfoHash{V1: v1, V2: v2}, Torrent{InfoHashV2: v2, Hash: cut}, cut, true},
		{"case differs", InfoHash{V1: strings.Repeat("a", 40)}, Torrent{Hash: strings.Repeat("A", 40)}, strings.Repeat("A", 40), true},
		{"unrelated v1-only torrent", InfoHash{V1: v1}, Torrent{Hash: strings.Repeat("3", 40), InfoHashV1: strings.Repeat("3", 40)}, strings.Repeat("3", 40), false},
		{"empty hashes never match", InfoHash{}, Torrent{}, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.hash.Matches(tt.torrent); got != tt.want {
				t.Errorf("Matches = %v, want %v", got, tt.want)
			}
			if got := tt.hash.ListedIn([]string{tt.id}); got != tt.want {
				t.Errorf("ListedIn = %v, want %v", got, tt.want)
			}
		})
	}
}
