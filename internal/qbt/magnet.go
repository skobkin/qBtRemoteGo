package qbt

import (
	"encoding/base32"
	"encoding/hex"
	"net/url"
	"slices"
	"strings"
)

const (
	v1HashLength    = 40
	v1Base32Length  = 32
	v2HashLength    = 64
	v2MultihashMark = "1220" // SHA-256, 32 bytes
)

// InfoHash holds the info hashes one link names, as lowercase hex. A hybrid
// link has both.
type InfoHash struct {
	V1 string
	V2 string
}

// ParseInfoHash reads the hashes of a magnet link or of a bare info hash, which
// qBittorrent accepts in place of a link. Anything else, such as a URL of a
// .torrent file, has none.
func ParseInfoHash(line string) InfoHash {
	line = strings.TrimSpace(line)

	// A link can be as long as a hash, so only a line that decodes is one.
	if bare := (InfoHash{V1: decodeV1Hash(line), V2: decodeHexHash(line, v2HashLength)}); !bare.IsZero() {
		return bare
	}

	query, isMagnet := strings.CutPrefix(strings.ToLower(line), "magnet:?")
	if !isMagnet {
		return InfoHash{}
	}

	var out InfoHash
	for _, param := range strings.Split(query, "&") {
		name, value, _ := strings.Cut(param, "=")
		if name != "xt" && !strings.HasPrefix(name, "xt.") {
			continue
		}
		if decoded, err := url.PathUnescape(value); err == nil {
			value = strings.ToLower(decoded)
		}
		if hash, ok := strings.CutPrefix(value, "urn:btih:"); ok && out.V1 == "" {
			out.V1 = decodeV1Hash(hash)
		}
		if hash, ok := strings.CutPrefix(value, "urn:btmh:"+v2MultihashMark); ok && out.V2 == "" {
			out.V2 = decodeHexHash(hash, v2HashLength)
		}
	}

	return out
}

func decodeV1Hash(raw string) string {
	if len(raw) != v1Base32Length {
		return decodeHexHash(raw, v1HashLength)
	}

	decoded, err := base32.StdEncoding.DecodeString(strings.ToUpper(raw))
	if err != nil {
		return ""
	}

	return hex.EncodeToString(decoded)
}

func decodeHexHash(raw string, length int) string {
	if len(raw) != length {
		return ""
	}
	if _, err := hex.DecodeString(raw); err != nil {
		return ""
	}

	return strings.ToLower(raw)
}

// IsZero reports that no hash is known.
func (h InfoHash) IsZero() bool {
	return h.V1 == "" && h.V2 == ""
}

// Matches reports whether t is the torrent the hashes name.
func (h InfoHash) Matches(t Torrent) bool {
	return sameHash(h.V1, t.InfoHashV1) || sameHash(h.V2, t.InfoHashV2) || h.ListedIn([]string{t.Hash})
}

// ListedIn reports whether one of the torrent IDs belongs to these hashes. The
// ID of a torrent is its v1 hash, or its v2 hash cut to the same length, which
// also covers hybrid torrents.
func (h InfoHash) ListedIn(ids []string) bool {
	truncatedV2 := h.V2
	if len(truncatedV2) > v1HashLength {
		truncatedV2 = truncatedV2[:v1HashLength]
	}

	return slices.ContainsFunc(ids, func(id string) bool {
		return sameHash(h.V1, id) || sameHash(truncatedV2, id)
	})
}

// sameHash never matches an unknown hash: v1-only torrents report an empty v2
// hash, and the other way round.
func sameHash(a, b string) bool {
	return a != "" && strings.EqualFold(a, b)
}
