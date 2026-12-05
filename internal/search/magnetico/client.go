// Package magnetico implements the search provider for magnetico-web.
//
// It follows the v2 API specification:
// https://raw.githubusercontent.com/skobkin/magnetico-web/refs/heads/master/internal/web/apidocs/openapi/v2.yaml
package magnetico

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/skobkin/qbtremotego/internal/search"
	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

const (
	// ProviderID identifies this provider.
	ProviderID = "magnetico"
	// ProviderName is the human-readable provider name.
	ProviderName = "magnetico-web"

	// DefaultTimeout bounds each API request but a search.
	DefaultTimeout = 15 * time.Second
	// searchTimeout bounds a search. The server gives one 60 s and 10 s more
	// to write the answer, so its reply arrives before this expires.
	searchTimeout = 75 * time.Second

	apiPath       = "/api/v2"
	maxPageSize   = 100
	dirPageSize   = 1000
	maxDirEntries = 5000
	// The server ignores shorter words, and refuses a query with more of the
	// others, or more bytes.
	minQueryWord   = 3
	maxQueryWords  = 8
	maxQueryBytes  = 512
	maxBodyBytes   = 16 << 20
	maxErrorBytes  = 4 << 10
	maxRedirectHop = 10
)

// Config holds the settings of a Client.
type Config struct {
	// BaseURL is the instance URL, with or without the /api/v2 suffix.
	BaseURL string
	Token   string
	// Timeout bounds each request; 0 means DefaultTimeout, and longer for a
	// search.
	Timeout time.Duration
}

// Client talks to the JSON API of one magnetico-web instance.
type Client struct {
	baseURL       *url.URL
	token         string
	timeout       time.Duration
	searchTimeout time.Duration
	httpClient    *http.Client
	logger        *slog.Logger
	scrubber      func() *secretscrub.Scrubber
}

// Option adjusts a Client. Options are separate from Config, which callers
// compare to decide whether a cached client is still current.
type Option func(*Client)

// WithScrubber keeps the secrets of the scrubber source returns out of the
// client's errors.
func WithScrubber(source func() *secretscrub.Scrubber) Option {
	return func(c *Client) { c.scrubber = source }
}

// scrub returns the current scrubber; a nil one changes nothing.
func (c *Client) scrub() *secretscrub.Scrubber {
	if c.scrubber == nil {
		return nil
	}

	return c.scrubber()
}

var (
	_ search.Provider    = (*Client)(nil)
	_ search.FileBrowser = (*Client)(nil)
)

// NormalizeBaseURL validates an instance URL and strips everything that is
// not part of it.
func NormalizeBaseURL(raw string) (*url.URL, error) {
	base, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}
	if base.Scheme == "" || base.Host == "" {
		return nil, errors.New("search URL must include scheme and host")
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return nil, errors.New("search URL must use http or https")
	}
	if base.User != nil {
		return nil, errors.New("search URL must not include embedded credentials")
	}
	base.RawQuery = ""
	base.ForceQuery = false
	base.Fragment = ""
	base.RawFragment = ""
	base.RawPath = ""
	base.Path = strings.TrimRight(strings.TrimSuffix(strings.TrimRight(base.Path, "/"), apiPath), "/")

	return base, nil
}

// ValidateToken checks that the token can be sent in an HTTP header.
func ValidateToken(token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("API token is required")
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return errors.New("API token contains characters that are not allowed")
	}

	return nil
}

// NewClient validates the configuration; it performs no network requests.
func NewClient(cfg Config, logger *slog.Logger, opts ...Option) (*Client, error) {
	base, err := NormalizeBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	if err := ValidateToken(cfg.Token); err != nil {
		return nil, err
	}
	timeout, forSearch := cfg.Timeout, cfg.Timeout
	if cfg.Timeout <= 0 {
		timeout, forSearch = DefaultTimeout, searchTimeout
	}

	client := &Client{
		baseURL:       base,
		token:         strings.TrimSpace(cfg.Token),
		timeout:       timeout,
		searchTimeout: forSearch,
		httpClient: &http.Client{
			CheckRedirect: sameOriginRedirect,
		},
		logger: logger,
	}
	for _, opt := range opts {
		opt(client)
	}

	return client, nil
}

// sameOriginRedirect keeps the bearer token on the configured origin: the
// standard client would forward it to subdomains and over plain HTTP.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirectHop {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("refusing redirect to another origin: %s", req.URL.Redacted())
	}

	return nil
}

// ID implements search.Provider.
func (c *Client) ID() string { return ProviderID }

// Name implements search.Provider.
func (c *Client) Name() string { return ProviderName }

// Capabilities implements search.Provider.
func (c *Client) Capabilities() search.Capabilities { return Capabilities() }

// Capabilities describes what magnetico-web supports; it needs no client.
func Capabilities() search.Capabilities {
	return search.Capabilities{
		SortFields: []search.SortField{
			{Key: search.SortName, Label: "Name", MinQueryWord: minQueryWord},
			{Key: search.SortSize, Label: "Size", DefaultDescending: true},
			{Key: search.SortDiscovered, Label: "Discovered", DefaultDescending: true},
		},
		DefaultSort:  search.SortDiscovered,
		MinQueryWord: minQueryWord,
	}
}

type torrent struct {
	ID           int       `json:"id"`
	InfoHash     string    `json:"info_hash"`
	Name         string    `json:"name"`
	TotalSize    int64     `json:"total_size"`
	FileCount    int       `json:"file_count"`
	DiscoveredAt time.Time `json:"discovered_at"`
}

// Search implements search.Provider.
func (c *Client) Search(ctx context.Context, query search.Query) (search.Page, error) {
	params := url.Values{}
	text := strings.TrimSpace(query.Text)
	if text != "" {
		params.Set("q", text)
	}
	if query.Sort != "" {
		params.Set("sort", query.Sort)
		order := "asc"
		if query.Descending {
			order = "desc"
		}
		params.Set("order", order)
	}
	if query.Cursor != "" {
		params.Set("cursor", query.Cursor)
	}
	if query.Limit > 0 {
		params.Set("limit", strconv.Itoa(min(query.Limit, maxPageSize)))
	}

	var response struct {
		Items      []torrent `json:"items"`
		NextCursor *string   `json:"next_cursor"`
	}
	if err := c.get(ctx, c.searchTimeout, "/torrents", params, &response); err != nil {
		return search.Page{}, explainRefusal(err, text)
	}

	page := search.Page{Results: make([]search.Result, 0, len(response.Items))}
	for _, item := range response.Items {
		page.Results = append(page.Results, search.Result{
			ID:         strconv.Itoa(item.ID),
			InfoHash:   item.InfoHash,
			Name:       item.Name,
			Size:       item.TotalSize,
			FileCount:  item.FileCount,
			Discovered: item.DiscoveredAt,
		})
	}
	if response.NextCursor != nil {
		page.NextCursor = *response.NextCursor
	}

	return page, nil
}

// explainRefusal adds the server's query limits to its refusal of a query over
// them: its own message does not name them.
func explainRefusal(err error, text string) error {
	var problem *ProblemError
	if !errors.As(err, &problem) || problem.Status != http.StatusBadRequest || !exceedsQueryLimits(text) {
		return err
	}

	return fmt.Errorf("%w; it accepts at most %d words and %d bytes", err, maxQueryWords, maxQueryBytes)
}

// exceedsQueryLimits counts as the server does: repeats and ignored words are
// free.
func exceedsQueryLimits(text string) bool {
	words := map[string]bool{}
	for _, word := range strings.Fields(text) {
		if utf8.RuneCountInString(word) >= minQueryWord {
			words[strings.ToLower(word)] = true
		}
	}

	return len(words) > maxQueryWords || len(text) > maxQueryBytes
}

// MagnetURI implements search.Provider.
func (c *Client) MagnetURI(ctx context.Context, result search.Result) (string, error) {
	endpoint, err := torrentEndpoint(result.ID)
	if err != nil {
		return "", err
	}
	var response struct {
		MagnetURI string `json:"magnet_uri"`
	}
	if err := c.get(ctx, c.timeout, endpoint, nil, &response); err != nil {
		return "", err
	}
	magnet := strings.TrimSpace(response.MagnetURI)
	// The value is handed to qBittorrent, which also downloads plain URLs and
	// takes one URL per line.
	if !strings.HasPrefix(strings.ToLower(magnet), "magnet:?") ||
		strings.ContainsFunc(magnet, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", errors.New("magnetico-web returned something that is not a magnet link")
	}

	return magnet, nil
}

type dirEntry struct {
	Type       string  `json:"type"`
	Name       *string `json:"name"`
	NameBase64 string  `json:"name_base64"`
	Path       string  `json:"path"`
	Size       int64   `json:"size"`
	FileCount  int     `json:"file_count"`
}

// ListDir implements search.FileBrowser. It reads every page of the
// directory, up to maxDirEntries entries.
func (c *Client) ListDir(ctx context.Context, resultID string, dirPath string) (search.DirListing, error) {
	endpoint, err := torrentEndpoint(resultID)
	if err != nil {
		return search.DirListing{}, err
	}

	var listing search.DirListing
	offset := 0
	for {
		var response struct {
			Dir struct {
				EntryCount int `json:"entry_count"`
			} `json:"dir"`
			NextOffset *int       `json:"next_offset"`
			Entries    []dirEntry `json:"entries"`
		}
		params := url.Values{}
		params.Set("dir", dirPath)
		params.Set("offset", strconv.Itoa(offset))
		params.Set("limit", strconv.Itoa(dirPageSize))
		if err := c.get(ctx, c.timeout, endpoint+"/files", params, &response); err != nil {
			return search.DirListing{}, err
		}

		for _, entry := range response.Entries {
			if len(listing.Entries) == maxDirEntries {
				break
			}
			listing.Entries = append(listing.Entries, entry.convert())
		}

		if len(listing.Entries) == maxDirEntries {
			listing.Omitted = max(response.Dir.EntryCount-maxDirEntries, 0)

			return listing, nil
		}
		if response.NextOffset == nil {
			return listing, nil
		}
		if *response.NextOffset <= offset {
			return search.DirListing{}, errors.New("magnetico-web returned a file page that does not advance")
		}
		offset = *response.NextOffset
	}
}

func (e dirEntry) convert() search.FileEntry {
	out := search.FileEntry{Name: e.name(), Size: e.Size}
	if e.Type == "dir" {
		out.IsDir = true
		out.Path = e.Path
		out.FileCount = e.FileCount
	}

	return out
}

// name returns the display name: names that are not valid UTF-8 arrive as
// base64-encoded bytes.
func (e dirEntry) name() string {
	if e.Name != nil {
		return *e.Name
	}
	raw, err := base64.StdEncoding.DecodeString(e.NameBase64)
	if err != nil {
		return "(unreadable name)"
	}

	return strings.ToValidUTF8(string(raw), "�")
}

func torrentEndpoint(id string) (string, error) {
	number, err := strconv.ParseInt(id, 10, 32)
	if err != nil || number <= 0 {
		return "", fmt.Errorf("invalid torrent id %q", id)
	}

	return "/torrents/" + strconv.FormatInt(number, 10), nil
}

// get performs an authenticated GET and decodes the JSON response into target.
func (c *Client) get(
	ctx context.Context,
	timeout time.Duration,
	endpoint string,
	params url.Values,
	target any,
) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	requestURL := *c.baseURL
	requestURL.Path += apiPath + endpoint
	requestURL.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return fmt.Errorf("build magnetico-web request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	// #nosec G704 -- the request goes to the user-configured instance; the URL is
	// built from the validated base URL and redirects are limited to its origin.
	resp, err := secretscrub.WrapDoer(c.scrub(), c.httpClient).Do(req)
	if err != nil {
		return fmt.Errorf("magnetico-web request: %w", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil && c.logger != nil {
			c.logger.Warn("close magnetico-web response body", "path", requestURL.Path, "error", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return problemFromResponse(resp, c.scrub())
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(target); err != nil {
		return fmt.Errorf("unexpected response from magnetico-web (check the base URL): %w", err)
	}

	return nil
}
