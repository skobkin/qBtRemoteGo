package magnetico

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

// ProblemError is a non-successful API response (RFC 9457 problem document).
type ProblemError struct {
	Type   string
	Title  string
	Status int
	Detail string
	// RetryAfter is how long the server asked to wait; 0 if it did not say.
	RetryAfter time.Duration
}

// Error implements error with a message that is fit to show to the user.
func (e *ProblemError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized:
		return "magnetico-web: invalid or expired API token"
	case http.StatusTooManyRequests:
		return "magnetico-web: rate limit reached" + e.retryHint()
	case http.StatusServiceUnavailable:
		return "magnetico-web: temporarily unavailable" + e.retryHint()
	}

	message := "magnetico-web: " + e.Title
	if e.Detail != "" {
		message += ": " + e.Detail
	}

	return fmt.Sprintf("%s (HTTP %d)", message, e.Status)
}

func (e *ProblemError) retryHint() string {
	if e.RetryAfter <= 0 {
		return ", try again later"
	}

	return ", try again in " + e.RetryAfter.String()
}

// problemFromResponse builds the error of a failed response. Proxies in front
// of the instance may answer with other bodies, which are not repeated.
func problemFromResponse(resp *http.Response, scrubber *secretscrub.Scrubber) error {
	var body struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	// A body that is not a problem document leaves the fields empty.
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxErrorBytes)).Decode(&body)

	problem := &ProblemError{
		Type:   scrubber.Scrub(body.Type),
		Title:  scrubber.Scrub(strings.TrimSpace(body.Title)),
		Status: resp.StatusCode,
		Detail: scrubber.Scrub(strings.TrimSpace(body.Detail)),
	}
	if problem.Title == "" {
		problem.Title = http.StatusText(resp.StatusCode)
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && seconds > 0 {
		problem.RetryAfter = time.Duration(seconds) * time.Second
	}

	return problem
}
