// Package client is the only code in this provider that talks to the Spike API.
//
// It owns every transport concern so that no resource has to remember them:
// the API key travels in the x-api-key header and never in a query string, the
// team a request acts for travels in x-team-id, bodies are JSON both ways,
// idempotent reads are retried on transient failures, writes are never retried,
// and nothing that could carry a secret (headers, bodies, token-bearing paths)
// reaches a log line or an error message.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const (
	// requestTimeout bounds a single HTTP exchange, so a slow or unresponsive
	// call cannot hang terraform indefinitely.
	requestTimeout = 60 * time.Second

	// readAttempts is how many times a GET is tried before giving up on a
	// transient failure (network error, 502, 503, 504).
	readAttempts = 3
)

// Client sends authenticated requests to one Spike API deployment.
type Client struct {
	baseURL    *url.URL
	apiKey     string
	userAgent  string
	httpClient *http.Client
	retryDelay time.Duration
}

// Config describes how to reach the Spike API.
type Config struct {
	// BaseURL is the API root, e.g. https://api.spike.sh.
	BaseURL string
	// APIKey is the organisation API key from Spike → Settings → API.
	APIKey string
	// UserAgent identifies the provider build in Spike's request logs.
	UserAgent string
	// HTTPClient overrides the default client; tests use it to shorten timeouts.
	HTTPClient *http.Client
}

// New builds a Client after checking the configuration is usable.
func New(config Config) (*Client, error) {
	if strings.TrimSpace(config.APIKey) == "" {
		return nil, errors.New("an API key is required")
	}

	baseURL, err := url.Parse(strings.TrimRight(config.BaseURL, "/"))
	if err != nil || baseURL.Scheme == "" || baseURL.Host == "" {
		return nil, fmt.Errorf("base URL %q is not an absolute http(s) URL", config.BaseURL)
	}
	if baseURL.Scheme != "http" && baseURL.Scheme != "https" {
		return nil, fmt.Errorf("base URL %q must use http or https", config.BaseURL)
	}

	httpClient := &http.Client{Timeout: requestTimeout}
	if config.HTTPClient != nil {
		copied := *config.HTTPClient
		httpClient = &copied
	}
	if httpClient.CheckRedirect == nil {
		httpClient.CheckRedirect = refuseRedirects
	}

	return &Client{
		baseURL:    baseURL,
		apiKey:     config.APIKey,
		userAgent:  config.UserAgent,
		httpClient: httpClient,
		retryDelay: time.Second,
	}, nil
}

// Request is one call to the Spike API.
type Request struct {
	// Method is the HTTP method, e.g. http.MethodGet.
	Method string
	// Path is the route below the base URL, e.g. "/escalations/create".
	Path string
	// DisplayPath replaces Path in logs and error messages. Set it whenever the
	// real path carries a secret, e.g. "/integrations/{token}/archive".
	DisplayPath string
	// Query holds query-string parameters.
	Query url.Values
	// Body is encoded as JSON when non-nil.
	Body any
	// TeamID is sent as the x-team-id header when non-empty. It must be a team
	// _id (never the uid slug) that belongs to the API key's organisation.
	TeamID string
}

func (request Request) describedPath() string {
	if request.DisplayPath != "" {
		return request.DisplayPath
	}
	return request.Path
}

// hiddenSegments returns the path segments DisplayPath masks, e.g. the token in
// "/integrations/<token>/archive" shown as "/integrations/{token}/archive".
func (request Request) hiddenSegments() []string {
	if request.DisplayPath == "" {
		return nil
	}
	realSegments := strings.Split(request.Path, "/")
	shownSegments := strings.Split(request.DisplayPath, "/")
	if len(realSegments) != len(shownSegments) {
		return []string{strings.Trim(request.Path, "/")}
	}
	var hidden []string
	for index, segment := range realSegments {
		if segment != "" && segment != shownSegments[index] {
			hidden = append(hidden, segment)
		}
	}
	return hidden
}

// redact replaces every hidden path segment in text with "[redacted]".
func (request Request) redact(text string) string {
	for _, segment := range request.hiddenSegments() {
		text = strings.ReplaceAll(text, segment, "[redacted]")
	}
	return text
}

// Do sends the request and, on a 2xx response, decodes the JSON body into
// result (pass nil to discard it, or *json.RawMessage to keep it raw).
// Any other outcome is returned as an *APIError or a transport error.
func (c *Client) Do(ctx context.Context, request Request, result any) error {
	body, err := c.send(ctx, request)
	if err != nil {
		return err
	}
	if result == nil || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, result); err != nil {
		return fmt.Errorf("%s %s: the response was not the JSON this provider expects: %w",
			request.Method, request.describedPath(), err)
	}
	return nil
}

func (c *Client) send(ctx context.Context, request Request) ([]byte, error) {
	attempts := 1
	if request.Method == http.MethodGet {
		attempts = readAttempts
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		body, err := c.sendOnce(ctx, request)
		if err == nil || !isTransient(err) || attempt == attempts {
			return body, err
		}
		lastErr = err
		tflog.Debug(ctx, "retrying Spike API read after a transient failure", map[string]any{
			"method": request.Method, "path": request.describedPath(), "attempt": attempt,
		})
		if waitErr := sleep(ctx, c.retryDelay*time.Duration(attempt)); waitErr != nil {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

func (c *Client) sendOnce(ctx context.Context, request Request) ([]byte, error) {
	httpRequest, err := c.buildHTTPRequest(ctx, request)
	if err != nil {
		return nil, err
	}

	started := time.Now()
	response, err := c.httpClient.Do(httpRequest)
	if err != nil {
		return nil, &TransportError{Method: request.Method, Path: request.describedPath(), Err: request.redactError(withoutRequestURL(err))}
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, &TransportError{Method: request.Method, Path: request.describedPath(), Err: err}
	}

	tflog.Debug(ctx, "Spike API call", map[string]any{
		"method":      request.Method,
		"path":        request.describedPath(),
		"status":      response.StatusCode,
		"duration_ms": time.Since(started).Milliseconds(),
	})

	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, newAPIError(request, response.StatusCode, body)
	}
	return body, nil
}

func (c *Client) buildHTTPRequest(ctx context.Context, request Request) (*http.Request, error) {
	target := *c.baseURL
	target.Path = c.baseURL.Path + request.Path
	target.RawQuery = request.Query.Encode()

	var bodyReader io.Reader
	if request.Body != nil {
		encoded, err := json.Marshal(request.Body)
		if err != nil {
			return nil, fmt.Errorf("%s %s: could not encode the request body: %w",
				request.Method, request.describedPath(), err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, request.Method, target.String(), bodyReader)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", request.Method, request.describedPath(), err)
	}

	httpRequest.Header.Set("x-api-key", c.apiKey)
	httpRequest.Header.Set("Accept", "application/json")
	if request.Body != nil {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	if request.TeamID != "" {
		httpRequest.Header.Set("x-team-id", request.TeamID)
	}
	if c.userAgent != "" {
		httpRequest.Header.Set("User-Agent", c.userAgent)
	}
	return httpRequest, nil
}

// refuseRedirects stops the client from following a redirect. Go strips only
// Authorization and cookies when a redirect crosses hosts, so following one
// would hand the x-api-key header to whatever host it names; a 301/302/303
// would also silently turn a write into a bodiless GET. The Spike API never
// redirects API calls, so a redirect means base_url is wrong.
func refuseRedirects(redirect *http.Request, _ []*http.Request) error {
	return fmt.Errorf("the Spike API redirected to %s://%s; set base_url to that address",
		redirect.URL.Scheme, redirect.URL.Host)
}

// redactError keeps err unchanged unless its text contains a hidden path
// segment, in which case only the text survives. Unchanged errors keep their
// type, which isTransient relies on.
func (request Request) redactError(err error) error {
	if redacted := request.redact(err.Error()); redacted != err.Error() {
		return errors.New(redacted)
	}
	return err
}

// withoutRequestURL drops the *url.Error wrapper http.Client adds, whose text
// repeats the full request URL. That URL can carry a secret (an integration
// token in the path) that Request.DisplayPath exists to keep out of messages.
func withoutRequestURL(err error) error {
	var urlError *url.Error
	if errors.As(err, &urlError) {
		return urlError.Err
	}
	return err
}

// isTransient reports whether a failed read is worth repeating: a timeout, a
// refused or reset connection, or a connection dropped mid-response. TLS,
// configuration and redirect failures fail the same way every time.
func isTransient(err error) bool {
	var transportError *TransportError
	if errors.As(err, &transportError) {
		cause := transportError.Err
		if errors.Is(cause, context.Canceled) {
			return false
		}
		var netError net.Error
		return errors.As(cause, &netError) || errors.Is(cause, io.EOF) || errors.Is(cause, io.ErrUnexpectedEOF)
	}
	switch StatusCode(err) {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
