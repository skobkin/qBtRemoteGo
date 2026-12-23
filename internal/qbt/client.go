package qbt

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

type Client struct {
	baseURL    *url.URL
	username   string
	password   string
	apiKey     string
	httpClient *http.Client
	logger     *slog.Logger
	scrubber   func() *secretscrub.Scrubber

	mu            sync.Mutex
	authenticated bool // guarded by mu; login is single-flight under mu
}

type ClientConfig struct {
	URL                  string
	Username             string
	Password             string
	APIKey               string
	SkipCertificateCheck bool
	// HostOverride optionally redirects the raw TCP connection to this host
	// or IP (optionally with ":port") while the URL host keeps supplying the
	// HTTP Host header and the TLS server name/certificate validation. Empty
	// means connect to the URL host directly.
	HostOverride string
}

const (
	errorTextSlack = 512

	apiKeyPrefix = "qbt_"
	apiKeyLength = 32
)

// ValidateAPIKey reports whether key matches the qBittorrent WebAPI key format:
// 32 characters, prefix "qbt_" followed by 28 alphanumeric characters.
func ValidateAPIKey(key string) error {
	if len(key) != apiKeyLength || !strings.HasPrefix(key, apiKeyPrefix) {
		return errors.New("invalid API key: expected 32 characters starting with \"qbt_\" (generated in qBittorrent Preferences > WebUI > API Key)")
	}
	for _, r := range key[len(apiKeyPrefix):] {
		if !isASCIIAlphanumeric(r) {
			return errors.New("invalid API key: expected only alphanumeric characters after the \"qbt_\" prefix")
		}
	}

	return nil
}

func isASCIIAlphanumeric(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// parseHostOverride parses the host-override setting: a bare host, an IP
// (bare or bracketed IPv6), or host[:port]. Returns the dial host and the
// explicit port; an empty port keeps the URL's effective port. An empty
// (or whitespace-only) value disables the override.
func parseHostOverride(value string) (host, port string, err error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", "", nil
	}
	if strings.ContainsFunc(value, func(r rune) bool {
		return r <= ' ' || r == 0x7f || strings.ContainsRune(`/\?#@%`, r)
	}) {
		return "", "", errors.New(`connection host override must be a host name or IP address, optionally with ":port", not a URL`)
	}

	if strings.HasPrefix(value, "[") {
		end := strings.Index(value, "]")
		if end < 0 {
			return "", "", errors.New(`connection host override must close the bracketed IPv6 address, e.g. "[::1]"`)
		}
		host, port = value[1:end], ""
		if rest := value[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", "", errors.New(`connection host override after a bracketed IPv6 address may only add ":port", e.g. "[::1]:8080"`)
			}
			port = rest[1:]
			if port == "" {
				return "", "", fmt.Errorf("connection host override port %q must be a number between 1 and 65535", port)
			}
		}
	} else if h, p, splitErr := net.SplitHostPort(value); splitErr == nil {
		host, port = h, p
		// Only "host:" splits successfully with an empty port; "host" fails
		// above, so this rejects a dangling trailing colon.
		if port == "" {
			return "", "", fmt.Errorf("connection host override port %q must be a number between 1 and 65535", port)
		}
	} else if strings.Contains(value, ":") {
		// Not host:port — either a bare IPv6 literal (e.g. "::1", which is a
		// complete address on its own) or an invalid value.
		if net.ParseIP(value) == nil {
			return "", "", errors.New(`connection host override must wrap IPv6 addresses in brackets, e.g. "[::1]" or "[::1]:8080"`)
		}
		host = value
	} else {
		host = value
	}

	if host == "" {
		return "", "", errors.New(`connection host override must not be empty, e.g. "internal.example" or "192.168.0.5"`)
	}
	if port != "" {
		if n, convErr := strconv.Atoi(port); convErr != nil || n < 1 || n > 65535 {
			return "", "", fmt.Errorf("connection host override port %q must be a number between 1 and 65535", port)
		}
	}

	return host, port, nil
}

// overrideDialAddr rewrites a transport dial address for the connection host
// override: when addr targets the configured URL host, its host part (and the
// port, when the override carries an explicit one) is replaced. Any other
// address (a proxy, a redirect target) is returned unchanged.
func overrideDialAddr(addr, urlHost, overrideHost, overridePort string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !strings.EqualFold(host, urlHost) {
		return addr
	}
	if overridePort != "" {
		port = overridePort
	}
	return net.JoinHostPort(overrideHost, port)
}

// Option adjusts a Client. Options are separate from ClientConfig, which
// callers compare to decide whether a cached client is still current.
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

// errorText reads a response body to quote in an error: scrubbed, then cut to
// limit bytes.
func (c *Client) errorText(body io.Reader, limit int) string {
	// Reading past the limit lets a secret that straddles it be recognized.
	data, _ := io.ReadAll(io.LimitReader(body, int64(limit)+errorTextSlack))
	text := c.scrub().Scrub(strings.TrimSpace(string(data)))
	if len(text) > limit {
		text = strings.ToValidUTF8(text[:limit], "")
	}

	return strings.TrimSpace(text)
}

func NewClient(cfg ClientConfig, logger *slog.Logger, opts ...Option) (*Client, error) {
	base, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}
	if base.Scheme == "" || base.Host == "" {
		return nil, errors.New("connection URL must include scheme and host")
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return nil, errors.New("connection URL must use http or https")
	}
	if base.User != nil {
		return nil, errors.New("connection URL must not include embedded credentials")
	}
	base.RawQuery = ""
	base.Fragment = ""

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("create cookie jar: %w", err)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.SkipCertificateCheck {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}

	// The override only rewrites the dial address: net/http derives the Host
	// header and the TLS server name from the request URL before DialContext
	// runs, so both stay bound to the URL host. The rewrite is conditional on
	// the dialed host being the URL host so proxy dials (the dialed address is
	// then the proxy's) and redirect targets pass through untouched.
	overrideHost, overridePort, err := parseHostOverride(cfg.HostOverride)
	if err != nil {
		return nil, err
	}
	if overrideHost != "" {
		urlHost := base.Hostname()
		origDial := transport.DialContext // DefaultTransport's dialer: timeouts and keepalives preserved.
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			addr = overrideDialAddr(addr, urlHost, overrideHost, overridePort)
			if origDial != nil {
				return origDial(ctx, network, addr)
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, addr)
		}
		if logger != nil {
			logger.Info("connection host override active", "url_host", urlHost, "override_host", overrideHost)
		}
	}

	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey != "" {
		if err := ValidateAPIKey(apiKey); err != nil {
			return nil, err
		}
	}

	client := &Client{
		baseURL:  base,
		username: cfg.Username,
		password: cfg.Password,
		apiKey:   apiKey,
		httpClient: &http.Client{
			Timeout:   30 * time.Second,
			Jar:       jar,
			Transport: transport,
		},
		logger: logger,
	}
	for _, opt := range opts {
		opt(client)
	}

	return client, nil
}

func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.Version(ctx)

	return err
}

// Logger exposes the logger the client was built with, so callers can verify
// which logger a cached client captured.
func (c *Client) Logger() *slog.Logger {
	return c.logger
}

// Version authenticates if needed and returns the qBittorrent server version
// reported by app/version.
func (c *Client) Version(ctx context.Context) (string, error) {
	if err := c.ensureAuthenticated(ctx); err != nil {
		return "", err
	}

	req, err := c.newRequest(ctx, http.MethodGet, "app/version", nil)
	if err != nil {
		return "", err
	}

	resp, err := c.execute(req)
	if err != nil {
		return "", fmt.Errorf("request app/version: %w", err)
	}
	defer closeAndLog(c.logger, resp.Body, "close app/version response body")

	if resp.StatusCode != http.StatusOK {
		body := c.errorText(resp.Body, 2048)
		c.invalidateSessionOnAuthFailure(resp.StatusCode)
		if c.apiKey != "" && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return "", fmt.Errorf(
				"app/version returned %s: %s. API-key authentication may have failed: the key might be invalid or no longer current "+
					"(qBittorrent invalidates the previous key when it is rotated), the server might not support API keys "+
					"(qBittorrent v5.2.0 or newer is required), or the server or an intermediate proxy might have denied the request",
				resp.Status, body)
		}

		return "", fmt.Errorf("app/version returned %s: %s", resp.Status, body)
	}

	return readLimitedResponseText(resp.Body, 64), nil
}

func (c *Client) Torrents(ctx context.Context) ([]Torrent, error) {
	var torrents []Torrent
	if err := c.getJSON(ctx, "torrents/info", nil, &torrents); err != nil {
		return nil, err
	}
	for i := range torrents {
		torrents[i].AddedAt = time.Unix(torrents[i].AddedUnix, 0)
	}

	return torrents, nil
}

func (c *Client) TransferInfo(ctx context.Context) (TransferInfo, error) {
	var transfer TransferInfo
	if err := c.getJSON(ctx, "transfer/info", nil, &transfer); err != nil {
		return TransferInfo{}, err
	}

	return transfer, nil
}

func (c *Client) ServerState(ctx context.Context) (ServerState, error) {
	query := url.Values{}
	query.Set("rid", "0")

	var data MainData
	if err := c.getJSON(ctx, "sync/maindata", query, &data); err != nil {
		return ServerState{}, err
	}

	return data.ServerState, nil
}

func (c *Client) TorrentProperties(ctx context.Context, hash string) (TorrentProperties, error) {
	var properties TorrentProperties
	if err := c.getJSON(ctx, "torrents/properties", hashQuery(hash), &properties); err != nil {
		return TorrentProperties{}, err
	}

	return properties, nil
}

func (c *Client) TorrentFiles(ctx context.Context, hash string) ([]TorrentFile, error) {
	var files []TorrentFile
	if err := c.getJSON(ctx, "torrents/files", hashQuery(hash), &files); err != nil {
		return nil, err
	}

	return files, nil
}

func (c *Client) TorrentTrackers(ctx context.Context, hash string) ([]TorrentTracker, error) {
	var trackers []TorrentTracker
	if err := c.getJSON(ctx, "torrents/trackers", hashQuery(hash), &trackers); err != nil {
		return nil, err
	}

	return trackers, nil
}

func (c *Client) TorrentWebSeeds(ctx context.Context, hash string) ([]TorrentWebSeed, error) {
	var webSeeds []TorrentWebSeed
	if err := c.getJSON(ctx, "torrents/webseeds", hashQuery(hash), &webSeeds); err != nil {
		return nil, err
	}

	return webSeeds, nil
}

func (c *Client) TorrentPeers(ctx context.Context, hash string, rid int) (TorrentPeersSync, error) {
	query := hashQuery(hash)
	query.Set("rid", strconv.Itoa(rid))

	var peers TorrentPeersSync
	if err := c.getJSON(ctx, "sync/torrentPeers", query, &peers); err != nil {
		return TorrentPeersSync{}, err
	}

	return peers, nil
}

func (c *Client) Categories(ctx context.Context) ([]string, error) {
	categories, err := c.CategoriesDetailed(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(categories))
	for _, category := range categories {
		out = append(out, category.Name)
	}

	return out, nil
}

// CategoriesDetailed returns the server's categories with their save paths,
// sorted by name. An empty save path means the category uses the default.
func (c *Client) CategoriesDetailed(ctx context.Context) ([]Category, error) {
	var raw map[string]struct {
		SavePath string `json:"savePath"`
	}
	if err := c.getJSON(ctx, "torrents/categories", nil, &raw); err != nil {
		return nil, err
	}

	out := make([]Category, 0, len(raw))
	for name, category := range raw {
		out = append(out, Category{Name: name, SavePath: strings.TrimSpace(category.SavePath)})
	}
	slices.SortFunc(out, func(a, b Category) int { return strings.Compare(a.Name, b.Name) })

	return out, nil
}

func (c *Client) Tags(ctx context.Context) ([]string, error) {
	var tags []string
	if err := c.getJSON(ctx, "torrents/tags", nil, &tags); err != nil {
		return nil, err
	}
	slices.Sort(tags)

	return tags, nil
}

func (c *Client) DefaultSavePath(ctx context.Context) (string, error) {
	if err := c.ensureAuthenticated(ctx); err != nil {
		return "", err
	}

	req, err := c.newRequest(ctx, http.MethodGet, "app/defaultSavePath", nil)
	if err != nil {
		return "", err
	}

	resp, err := c.execute(req)
	if err != nil {
		return "", fmt.Errorf("request app/defaultSavePath: %w", err)
	}
	defer closeAndLog(c.logger, resp.Body, "close app/defaultSavePath response body")

	if resp.StatusCode != http.StatusOK {
		c.invalidateSessionOnAuthFailure(resp.StatusCode)
		return "", fmt.Errorf("app/defaultSavePath returned %s: %s", resp.Status, c.errorText(resp.Body, 2048))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", fmt.Errorf("read app/defaultSavePath response: %w", err)
	}

	return strings.TrimSpace(string(body)), nil
}

// AddTorrent sends links or a .torrent file to the server. Torrents the server
// declines, such as ones it already has, are reported in the result, not as an
// error.
func (c *Client) AddTorrent(ctx context.Context, req AddRequest) (AddResult, error) {
	if err := c.ensureAuthenticated(ctx); err != nil {
		return AddResult{}, err
	}

	body, contentType, err := c.buildAddTorrentBody(req)
	if err != nil {
		return AddResult{}, err
	}

	httpReq, err := c.newRequest(ctx, http.MethodPost, "torrents/add", body)
	if err != nil {
		return AddResult{}, err
	}
	httpReq.Header.Set("Content-Type", contentType)

	resp, err := c.execute(httpReq)
	if err != nil {
		return AddResult{}, fmt.Errorf("request torrents/add: %w", err)
	}
	defer closeAndLog(c.logger, resp.Body, "close torrents/add response body")

	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted:
		return c.readAddResult(resp.Body), nil
	case http.StatusConflict:
		return AddResult{NothingAdded: true}, nil
	default:
		c.invalidateSessionOnAuthFailure(resp.StatusCode)
		return AddResult{}, fmt.Errorf("torrents/add returned %s: %s", resp.Status, c.errorText(resp.Body, 4096))
	}
}

// readAddResult reads the body of a successful torrents/add response:
// qBittorrent 5.2+ sends counts as JSON, older versions "Ok." or "Fails.".
// The request has succeeded by now, so an unreadable body is only logged.
func (c *Client) readAddResult(body io.Reader) AddResult {
	data, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		c.logger.Warn("read torrents/add response", "error", err)
		return AddResult{}
	}
	if strings.TrimSpace(string(data)) == "Fails." {
		return AddResult{NothingAdded: true}
	}

	var counts struct {
		Failures *int     `json:"failure_count"`
		AddedIDs []string `json:"added_torrent_ids"`
	}
	if err := json.Unmarshal(data, &counts); err != nil || counts.Failures == nil {
		return AddResult{}
	}

	return AddResult{Detailed: true, AddedIDs: counts.AddedIDs, Failures: *counts.Failures}
}

func (c *Client) buildAddTorrentBody(req AddRequest) (_ *bytes.Buffer, contentType string, err error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	defer func() {
		closeErr := writer.Close()
		if err == nil && closeErr != nil {
			err = fmt.Errorf("close multipart writer: %w", closeErr)
		}
	}()

	switch req.SourceType {
	case SourceMagnet:
		if err := writer.WriteField("urls", strings.Join(req.MagnetLinks, "\n")); err != nil {
			return nil, "", fmt.Errorf("write urls field: %w", err)
		}
	case SourceTorrentFile:
		file, err := os.Open(filepath.Clean(req.TorrentFilePath))
		if err != nil {
			return nil, "", fmt.Errorf("open torrent file: %w", err)
		}
		defer closeAndLog(c.logger, file, "close torrent file")

		part, err := writer.CreateFormFile("torrents", filepath.Base(req.TorrentFilePath))
		if err != nil {
			return nil, "", fmt.Errorf("create form file: %w", err)
		}
		if _, err := io.Copy(part, file); err != nil {
			return nil, "", fmt.Errorf("copy torrent file: %w", err)
		}
	default:
		return nil, "", fmt.Errorf("unsupported source type %q", req.SourceType)
	}

	fields := map[string]string{
		"autoTMM":         strconv.FormatBool(strings.EqualFold(req.ManagementMode, "auto")),
		"savepath":        req.SavePath,
		"rename":          req.Rename,
		"category":        req.Category,
		"tags":            strings.Join(req.Tags, ","),
		"stopped":         strconv.FormatBool(!req.StartTorrent),
		"addToTopOfQueue": strconv.FormatBool(req.TopOfQueue),
		"stopCondition":   req.StopCondition,
		"skip_checking":   strconv.FormatBool(req.SkipHashCheck),
		// qBittorrent 5.3 reads only the new name of skip_checking.
		"seedMode":           strconv.FormatBool(req.SkipHashCheck),
		"contentLayout":      req.ContentLayout,
		"sequentialDownload": strconv.FormatBool(req.SequentialDownload),
		"firstLastPiecePrio": strconv.FormatBool(req.FirstLastPieceFirst),
	}

	for key, value := range fields {
		if strings.TrimSpace(value) == "" {
			continue
		}
		if err := writer.WriteField(key, value); err != nil {
			return nil, "", fmt.Errorf("write field %s: %w", key, err)
		}
	}
	if req.DownloadLimitKiB != nil {
		if err := writer.WriteField("dlLimit", strconv.Itoa(*req.DownloadLimitKiB*1024)); err != nil {
			return nil, "", fmt.Errorf("write dlLimit: %w", err)
		}
	}
	if req.UploadLimitKiB != nil {
		if err := writer.WriteField("upLimit", strconv.Itoa(*req.UploadLimitKiB*1024)); err != nil {
			return nil, "", fmt.Errorf("write upLimit: %w", err)
		}
	}

	return body, writer.FormDataContentType(), nil
}

// ToggleSpeedLimitsMode switches the server between its normal and
// alternative ("slow mode") global speed limits.
func (c *Client) ToggleSpeedLimitsMode(ctx context.Context) error {
	return c.postForm(ctx, "transfer/toggleSpeedLimitsMode", url.Values{})
}

func (c *Client) Start(ctx context.Context, hashes []string) error {
	return c.postHashes(ctx, "torrents/start", hashes, nil)
}

func (c *Client) Stop(ctx context.Context, hashes []string) error {
	return c.postHashes(ctx, "torrents/stop", hashes, nil)
}

func (c *Client) ForceRecheck(ctx context.Context, hashes []string) error {
	return c.postHashes(ctx, "torrents/recheck", hashes, nil)
}

func (c *Client) ForceReannounce(ctx context.Context, hashes []string) error {
	return c.postHashes(ctx, "torrents/reannounce", hashes, nil)
}

func (c *Client) SetLocation(ctx context.Context, hashes []string, location string) error {
	return c.postHashes(ctx, "torrents/setLocation", hashes, map[string]string{
		"location": location,
	})
}

func (c *Client) Rename(ctx context.Context, hash string, name string) error {
	return c.postForm(ctx, "torrents/rename", url.Values{
		"hash": []string{hash},
		"name": []string{name},
	})
}

// RenameFile renames one file of a torrent. Both paths are relative to the
// torrent root and use "/" separators; oldPath must match the server's path
// exactly. The server applies the rename asynchronously.
func (c *Client) RenameFile(ctx context.Context, hash, oldPath, newPath string) error {
	return c.postForm(ctx, "torrents/renameFile", url.Values{
		"hash":    []string{hash},
		"oldPath": []string{oldPath},
		"newPath": []string{newPath},
	})
}

// RenameFolder renames one folder of a torrent, with the same path rules as
// RenameFile.
func (c *Client) RenameFolder(ctx context.Context, hash, oldPath, newPath string) error {
	return c.postForm(ctx, "torrents/renameFolder", url.Values{
		"hash":    []string{hash},
		"oldPath": []string{oldPath},
		"newPath": []string{newPath},
	})
}

func (c *Client) Delete(ctx context.Context, hashes []string, deleteFiles bool) error {
	return c.postHashes(ctx, "torrents/delete", hashes, map[string]string{
		"deleteFiles": strconv.FormatBool(deleteFiles),
	})
}

// ErrDirectoryNotExist reports that a typed path is not a directory on the
// server (yet).
var ErrDirectoryNotExist = errors.New("directory does not exist")

// DirectorySuggestions lists the server directories matching the typed path, in
// one request unless the parent is missing. unconfirmed reports that the listing
// doesn't settle whether the path itself exists: ask CheckDirectory. A missing
// parent yields ErrDirectoryNotExist and no matches. A relative path gets
// nothing at all: the server lists absolute ones only.
func (c *Client) DirectorySuggestions(ctx context.Context, path string) (matches []string, unconfirmed bool, err error) {
	path = strings.TrimSpace(path)
	// A relative save path is still valid (qBittorrent resolves it), so don't
	// ask and then report the refusal as a failure.
	root := remoteRoot(path)
	if root == "" {
		return nil, false, nil
	}
	parent, prefix := splitRemotePath(path)

	raw, err := c.subdirectories(ctx, parent)
	if err != nil {
		// A 404 also answers an unknown endpoint (qBittorrent before 5.0), so
		// trust it only if the server can list the filesystem root.
		if isNotFound(err) {
			if _, rootErr := c.subdirectories(ctx, root); rootErr == nil {
				return nil, false, ErrDirectoryNotExist
			}
		}
		return nil, false, err
	}

	out := make([]string, 0, len(raw))
	listed := prefix == ""
	for _, item := range raw {
		name := pathBase(item)
		if prefix != "" && !strings.HasPrefix(strings.ToLower(name), strings.ToLower(prefix)) {
			continue
		}
		listed = listed || name == prefix
		out = append(out, item)
	}
	slices.Sort(out)

	// The listing leaves out hidden directories and the server may ignore
	// case, so a name that isn't in it may still exist.
	return out, !listed, nil
}

// CheckDirectory returns ErrDirectoryNotExist when the path is not a directory
// on the server. Call it only for a path DirectorySuggestions left unconfirmed:
// a server without the endpoint answers 404 too, which that listing rules out.
// A relative path passes unchecked.
func (c *Client) CheckDirectory(ctx context.Context, path string) error {
	path = strings.TrimSpace(path)
	if remoteRoot(path) == "" {
		return nil
	}

	_, err := c.subdirectories(ctx, path)
	if isNotFound(err) {
		return ErrDirectoryNotExist
	}

	return err
}

func (c *Client) subdirectories(ctx context.Context, dir string) ([]string, error) {
	query := url.Values{}
	query.Set("dirPath", dir)
	query.Set("mode", "dirs")

	var out []string
	if err := c.getJSON(ctx, "app/getDirectoryContent", query, &out); err != nil {
		return nil, err
	}

	return out, nil
}

// remoteRoot returns a filesystem root to probe for an absolute server path: a
// Windows drive such as `C:\`, or "/" (also for UNC and drive-less Windows
// paths). It returns "" for a relative path.
func remoteRoot(path string) string {
	switch {
	case strings.HasPrefix(path, "/"), strings.HasPrefix(path, `\`):
		return "/"
	case len(path) >= 3 && path[1] == ':' && strings.ContainsRune(`/\`, rune(path[2])):
		return path[:3]
	default:
		return ""
	}
}

func splitRemotePath(path string) (string, string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", ""
	}
	if strings.HasSuffix(path, "/") || strings.HasSuffix(path, "\\") {
		return path, ""
	}

	idx := strings.LastIndexAny(path, `/\`)
	if idx < 0 {
		return path, ""
	}

	return path[:idx+1], path[idx+1:]
}

func pathBase(path string) string {
	path = strings.TrimRight(path, `/\`)
	idx := strings.LastIndexAny(path, `/\`)
	if idx < 0 {
		return path
	}

	return path[idx+1:]
}

func (c *Client) postHashes(ctx context.Context, endpoint string, hashes []string, extra map[string]string) error {
	if len(hashes) == 0 {
		return nil
	}

	form := url.Values{}
	form.Set("hashes", strings.Join(hashes, "|"))
	for key, value := range extra {
		form.Set(key, value)
	}

	return c.postForm(ctx, endpoint, form)
}

func (c *Client) postForm(ctx context.Context, endpoint string, form url.Values) error {
	if err := c.ensureAuthenticated(ctx); err != nil {
		return err
	}

	req, err := c.newRequest(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.execute(req)
	if err != nil {
		return fmt.Errorf("request %s: %w", endpoint, err)
	}
	defer closeAndLog(c.logger, resp.Body, "close "+endpoint+" response body")

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		c.invalidateSessionOnAuthFailure(resp.StatusCode)
		return fmt.Errorf("%s returned %s: %s", endpoint, resp.Status, c.errorText(resp.Body, 4096))
	}

	return nil
}

// invalidateSessionOnAuthFailure drops the cached login after the server
// rejected a request with an authentication error, so the next request performs
// a fresh login instead of failing until the client is rebuilt. API keys
// authenticate statelessly and never need this.
func (c *Client) invalidateSessionOnAuthFailure(statusCode int) {
	if c.apiKey != "" {
		return
	}
	if statusCode != http.StatusUnauthorized && statusCode != http.StatusForbidden {
		return
	}

	c.mu.Lock()
	c.authenticated = false
	c.mu.Unlock()
}

// ensureAuthenticated performs a login when needed. The mu lock is held across
// the whole check → login → flag update sequence so concurrent fetch goroutines
// sharing one cached client perform a single login instead of racing each other
// into duplicate auth/login calls (each of which can invalidate the previous
// session server-side). A stale 401 from an older session can still clear the
// flag after another goroutine's fresh login, costing one redundant login; that
// path self-heals on the next request.
func (c *Client) ensureAuthenticated(ctx context.Context) error {
	if c.apiKey != "" {
		// API keys authenticate statelessly via the Authorization header; qBittorrent
		// rejects them on the auth endpoints, so login must never be attempted.
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.authenticated {
		return nil
	}

	form := url.Values{}
	form.Set("username", c.username)
	form.Set("password", c.password)

	req, err := c.newRequest(ctx, http.MethodPost, "auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.execute(req)
	if err != nil {
		return fmt.Errorf("request auth/login: %w", err)
	}
	defer closeAndLog(c.logger, resp.Body, "close auth/login response body")

	switch resp.StatusCode {
	case http.StatusOK:
		// Read past the quoted length: errorText needs what follows the cut to
		// recognize a secret that straddles it.
		text := readLimitedResponseText(resp.Body, 2048+errorTextSlack)
		if !strings.EqualFold(text, "ok.") && !strings.EqualFold(text, "ok") {
			return fmt.Errorf("authentication failed: %s", c.errorText(strings.NewReader(text), 2048))
		}
	case http.StatusNoContent:
	default:
		return fmt.Errorf("auth/login returned %s: %s", resp.Status, c.errorText(resp.Body, 2048))
	}

	c.authenticated = true

	return nil
}

func readLimitedResponseText(body io.Reader, limit int64) string {
	data, _ := io.ReadAll(io.LimitReader(body, limit))

	return strings.TrimSpace(string(data))
}

func (c *Client) newRequest(ctx context.Context, method string, endpoint string, body io.Reader) (*http.Request, error) {
	path := strings.TrimRight(c.baseURL.Path, "/") + "/api/v2/" + strings.TrimLeft(endpoint, "/")
	target := *c.baseURL
	target.Path = path
	target.RawPath = ""
	target.RawQuery = ""
	target.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, fmt.Errorf("build request %s: %w", endpoint, err)
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	return req, nil
}

// statusError is a non-200 API answer.
type statusError struct {
	path   string
	status string
	code   int
	body   string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s returned %s: %s", e.path, e.status, e.body)
}

func isNotFound(err error) bool {
	var answer *statusError

	return errors.As(err, &answer) && answer.code == http.StatusNotFound
}

func (c *Client) doJSON(req *http.Request, target any) error {
	resp, err := c.execute(req)
	if err != nil {
		return fmt.Errorf("request %s %s: %w", req.Method, req.URL.String(), err)
	}
	defer closeAndLog(c.logger, resp.Body, "close "+req.URL.Path+" response body")

	if resp.StatusCode != http.StatusOK {
		c.invalidateSessionOnAuthFailure(resp.StatusCode)

		return &statusError{
			path:   req.URL.Path,
			status: resp.Status,
			code:   resp.StatusCode,
			body:   c.errorText(resp.Body, 4096),
		}
	}

	if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
		return fmt.Errorf("decode %s: %w", req.URL.Path, err)
	}

	return nil
}

// getJSON performs an authenticated GET against an API endpoint and decodes the
// JSON response into target; the shared request path for all read endpoints.
func (c *Client) getJSON(ctx context.Context, endpoint string, query url.Values, target any) error {
	if err := c.ensureAuthenticated(ctx); err != nil {
		return err
	}

	req, err := c.newRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if len(query) > 0 {
		req.URL.RawQuery = query.Encode()
	}

	return c.doJSON(req, target)
}

func hashQuery(hash string) url.Values {
	query := url.Values{}
	query.Set("hash", strings.TrimSpace(hash))

	return query
}

func (c *Client) execute(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("request URL is empty")
	}

	expectedPathPrefix := strings.TrimRight(c.baseURL.Path, "/") + "/api/v2/"
	if req.URL.Scheme != c.baseURL.Scheme || req.URL.Host != c.baseURL.Host {
		return nil, fmt.Errorf("refusing request to unexpected host %s", req.URL.Redacted())
	}
	if !strings.HasPrefix(req.URL.Path, expectedPathPrefix) {
		return nil, fmt.Errorf("refusing request outside qBittorrent API: %s", req.URL.Path)
	}

	// #nosec G704 -- qbtremotego is a desktop client that intentionally talks to a
	// user-configured qBittorrent server over http(s); requests are built from the
	// validated base URL in newRequest and enforced again here before dispatch.
	resp, err := secretscrub.WrapDoer(c.scrub(), c.httpClient).Do(req)
	if err != nil {
		return nil, err
	}

	return resp, nil
}

func closeAndLog(logger *slog.Logger, closer io.Closer, action string) {
	if err := closer.Close(); err != nil && logger != nil {
		logger.Warn(action, "error", err)
	}
}
