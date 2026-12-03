package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// maxMessageLength caps how much of an upstream message reaches a diagnostic.
const maxMessageLength = 500

// APIError is a non-2xx answer from the Spike API.
//
// Spike has no single error envelope. Depending on the route an error body is
// {message}, {error}, {not_found:true}, a bare JSON string, plain text or HTML,
// and some 4xx errors also carry internal_server_error:true. Message holds the
// best human-readable text found.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Message    string
	// Code is the machine-readable reason Spike gives next to the message of
	// some 4xx answers, such as "TARGET_NOT_FOUND" or "TEAM_REQUIRED", so a
	// resource can tell refusals apart without matching text. Empty when the
	// body has none: most routes answer with a message alone.
	Code string
	// RouteMissing is true when the 404 came from the API's catch-all handler
	// ({page_found:false} or {valid_url:false}): the route does not exist, which
	// is a provider bug, never evidence that a resource was deleted.
	RouteMissing bool
	// Body is the raw response. Resources may decode structured error details
	// from it (e.g. the blockers listed with ESCALATION_IN_USE), but it must
	// never be logged or copied into a message wholesale: it can carry secrets.
	Body []byte
}

func (e *APIError) Error() string {
	statusText := http.StatusText(e.StatusCode)
	if e.Message == "" {
		return fmt.Sprintf("%s %s: HTTP %d %s", e.Method, e.Path, e.StatusCode, statusText)
	}
	return fmt.Sprintf("%s %s: HTTP %d %s: %s", e.Method, e.Path, e.StatusCode, statusText, e.Message)
}

// TransportError means no HTTP response arrived (DNS, TLS, timeout, reset).
type TransportError struct {
	Method string
	Path   string
	Err    error
}

func (e *TransportError) Error() string {
	return fmt.Sprintf("%s %s: could not reach the Spike API: %v", e.Method, e.Path, e.Err)
}

func (e *TransportError) Unwrap() error { return e.Err }

// StatusCode returns the HTTP status of an *APIError, or 0 for anything else.
func StatusCode(err error) int {
	var apiError *APIError
	if errors.As(err, &apiError) {
		return apiError.StatusCode
	}
	return 0
}

// IsNotFound reports a 404 that names a missing record, as opposed to a route
// the API does not have. Resources still decide what a not-found means for
// them; some Spike routes answer a missing record with 200 and an empty body.
func IsNotFound(err error) bool {
	var apiError *APIError
	return errors.As(err, &apiError) && apiError.StatusCode == http.StatusNotFound && !apiError.RouteMissing
}

// AsAPIError unwraps err into an *APIError when it is one.
func AsAPIError(err error) (*APIError, bool) {
	var apiError *APIError
	ok := errors.As(err, &apiError)
	return apiError, ok
}

func newAPIError(request Request, statusCode int, body []byte) *APIError {
	apiError := &APIError{
		Method:     request.Method,
		Path:       request.describedPath(),
		StatusCode: statusCode,
		Body:       body,
	}
	message, routeMissing := describeErrorBody(body)
	// Spike never echoes a path secret in an error body, but a proxy in front
	// of it might.
	apiError.Message, apiError.RouteMissing = request.redact(message), routeMissing
	apiError.Code = errorCodeIn(body)
	return apiError
}

// errorCodeIn reads the `code` string of a JSON object error body, or "" when
// there is none.
func errorCodeIn(body []byte) string {
	var fields struct {
		Code any `json:"code"`
	}
	if json.Unmarshal(bytes.TrimSpace(body), &fields) != nil {
		return ""
	}
	code, isText := fields.Code.(string)
	if !isText {
		return ""
	}
	return strings.TrimSpace(code)
}

// describeErrorBody extracts a readable message from any of Spike's error
// shapes and detects the catch-all "no such route" 404.
func describeErrorBody(body []byte) (message string, routeMissing bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", false
	}

	var fields map[string]any
	if json.Unmarshal(trimmed, &fields) == nil {
		if fields["page_found"] == false || fields["valid_url"] == false {
			return "the Spike API has no such route", true
		}
		for _, key := range []string{"message", "error"} {
			if text, ok := fields[key].(string); ok && strings.TrimSpace(text) != "" {
				return truncate(text), false
			}
		}
		if fields["not_found"] == true {
			return "not found", false
		}
		return "", false
	}

	var text string
	if json.Unmarshal(trimmed, &text) == nil {
		return truncate(text), false
	}

	if bytes.HasPrefix(trimmed, []byte("<")) {
		return "the Spike API answered with an HTML page instead of JSON", false
	}
	return truncate(string(trimmed)), false
}

// truncate caps text at maxMessageLength bytes without splitting a multi-byte
// character, which Terraform would otherwise render as U+FFFD.
func truncate(text string) string {
	text = strings.TrimSpace(text)
	if len(text) <= maxMessageLength {
		return text
	}
	cut := maxMessageLength
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
