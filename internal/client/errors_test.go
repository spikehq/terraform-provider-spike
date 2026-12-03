package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestErrorBodiesInEverySpikeShape feeds the client each error body the Spike
// API is known to send and checks what a resource can learn from it.
func TestErrorBodiesInEverySpikeShape(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		contentType  string
		body         string
		wantMessage  string
		wantCode     string
		routeMissing bool
		notFound     bool
		wantError    string
	}{
		{
			name:   "the global error handler's {message}",
			status: http.StatusBadRequest, contentType: "application/json",
			body:        `{"message":"name is required","internal_server_error":true}`,
			wantMessage: "name is required",
			wantError:   "GET /services/65a: HTTP 400 Bad Request: name is required",
		},
		{
			name:   "a typed error's {message, code}",
			status: http.StatusNotFound, contentType: "application/json",
			body:        `{"message":"No on-call schedule 65a exists in this organisation","code":"TARGET_NOT_FOUND"}`,
			wantMessage: "No on-call schedule 65a exists in this organisation",
			wantCode:    "TARGET_NOT_FOUND",
			notFound:    true,
		},
		{
			name:   "a numeric code is no typed error's",
			status: http.StatusBadRequest, contentType: "application/json",
			body:        `{"message":"E11000 duplicate key","code":11000}`,
			wantMessage: "E11000 duplicate key",
		},
		{
			name:   "the API-key filter's 401",
			status: http.StatusUnauthorized, contentType: "application/json",
			body:        `{"message":"Unauthorized","error":true,"statusCode":401,"valid_api":false}`,
			wantMessage: "Unauthorized",
			wantError:   "GET /services/65a: HTTP 401 Unauthorized: Unauthorized",
		},
		{
			name:   "an {error} string",
			status: http.StatusUnprocessableEntity, contentType: "application/json",
			body:        `{"error":"Invalid cron expression"}`,
			wantMessage: "Invalid cron expression",
		},
		{
			name:   "a blank message falls back to {error}",
			status: http.StatusBadRequest, contentType: "application/json",
			body:        `{"message":"  ","error":"endpoint is required"}`,
			wantMessage: "endpoint is required",
		},
		{
			name:   "render404's {not_found:true}",
			status: http.StatusNotFound, contentType: "application/json",
			body:        `{"not_found":true,"need_help?":"email support@spike.sh"}`,
			wantMessage: "not found",
			notFound:    true,
			wantError:   "GET /services/65a: HTTP 404 Not Found: not found",
		},
		{
			name:   "a handler's own not-found message",
			status: http.StatusNotFound, contentType: "application/json",
			body:        `{"message":"User not found","success":false}`,
			wantMessage: "User not found",
			notFound:    true,
		},
		{
			name:   "the catch-all route 404 {page_found:false}",
			status: http.StatusNotFound, contentType: "application/json",
			body:         `{"page_found":false}`,
			wantMessage:  "the Spike API has no such route",
			routeMissing: true,
			wantError:    "GET /services/65a: HTTP 404 Not Found: the Spike API has no such route",
		},
		{
			name:   "the API_MODE catch-all route 404 {valid_url:false}",
			status: http.StatusNotFound, contentType: "application/json",
			body:         `{"valid_url":false}`,
			wantMessage:  "the Spike API has no such route",
			routeMissing: true,
		},
		{
			name:   "a bare JSON string",
			status: http.StatusUnauthorized, contentType: "application/json",
			body:        `"No authorization to access this"`,
			wantMessage: "No authorization to access this",
		},
		{
			name:   "plain text",
			status: http.StatusInternalServerError, contentType: "text/plain",
			body:        "Internal Server Error\n",
			wantMessage: "Internal Server Error",
			wantError:   "GET /services/65a: HTTP 500 Internal Server Error: Internal Server Error",
		},
		{
			name:   "an HTML page",
			status: http.StatusBadGateway, contentType: "text/html",
			body:        "\n<!DOCTYPE html><html><body><h1>502 Bad Gateway</h1></body></html>",
			wantMessage: "the Spike API answered with an HTML page instead of JSON",
		},
		{
			name:   "an empty body",
			status: http.StatusNotFound,
			body:   "",
			// An empty 404 names no route problem, so a resource may treat it
			// as "gone" if its contract says the route answers that way.
			notFound:  true,
			wantError: "GET /services/65a: HTTP 404 Not Found",
		},
		{
			name:   "a JSON object with nothing readable",
			status: http.StatusForbidden, contentType: "application/json",
			body:      `{"success":false,"name":"teams","enabled":false}`,
			wantError: "GET /services/65a: HTTP 403 Forbidden",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			api := newFakeAPI(t, answerWith(testCase.status, testCase.contentType, testCase.body))

			err := newTestClient(t, api.URL).Do(context.Background(),
				Request{Method: http.MethodGet, Path: "/services/65a"}, nil)

			apiError, ok := AsAPIError(err)
			if !ok {
				t.Fatalf("Do() error = %v (%T), want an *APIError", err, err)
			}
			if apiError.StatusCode != testCase.status || StatusCode(err) != testCase.status {
				t.Errorf("status = %d / StatusCode() = %d, want %d", apiError.StatusCode, StatusCode(err), testCase.status)
			}
			if apiError.Message != testCase.wantMessage {
				t.Errorf("Message = %q, want %q", apiError.Message, testCase.wantMessage)
			}
			if apiError.Code != testCase.wantCode {
				t.Errorf("Code = %q, want %q", apiError.Code, testCase.wantCode)
			}
			if apiError.RouteMissing != testCase.routeMissing {
				t.Errorf("RouteMissing = %v, want %v", apiError.RouteMissing, testCase.routeMissing)
			}
			if IsNotFound(err) != testCase.notFound {
				t.Errorf("IsNotFound() = %v, want %v", IsNotFound(err), testCase.notFound)
			}
			if string(apiError.Body) != testCase.body {
				t.Errorf("Body = %q, want the raw response %q", apiError.Body, testCase.body)
			}
			if testCase.wantError != "" && err.Error() != testCase.wantError {
				t.Errorf("Error() = %q, want %q", err.Error(), testCase.wantError)
			}
		})
	}
}

func TestErrorHelpersSeeThroughWrapping(t *testing.T) {
	notFound := &APIError{Method: http.MethodGet, Path: "/services/65a", StatusCode: http.StatusNotFound}
	wrapped := fmt.Errorf("reading service: %w", notFound)

	if StatusCode(wrapped) != http.StatusNotFound {
		t.Errorf("StatusCode(wrapped) = %d, want 404", StatusCode(wrapped))
	}
	if !IsNotFound(wrapped) {
		t.Errorf("IsNotFound(wrapped) = false, want true")
	}
	if unwrapped, ok := AsAPIError(wrapped); !ok || unwrapped != notFound {
		t.Errorf("AsAPIError(wrapped) = %v, %v; want the original error", unwrapped, ok)
	}

	plain := errors.New("not an API error")
	if StatusCode(plain) != 0 || IsNotFound(plain) {
		t.Errorf("a plain error reported status %d / not-found %v", StatusCode(plain), IsNotFound(plain))
	}
	if _, ok := AsAPIError(plain); ok {
		t.Errorf("AsAPIError(plain) = true, want false")
	}
	if StatusCode(nil) != 0 || IsNotFound(nil) {
		t.Errorf("nil reported as an API error")
	}
}

func TestErrorTextNamesTheDisplayPathInsteadOfTheSecretPath(t *testing.T) {
	api := newFakeAPI(t, answerJSON(http.StatusInternalServerError, map[string]any{
		"message": "Cannot read properties of undefined (reading '_id')", "internal_server_error": true,
	}))
	request := Request{
		Method:      http.MethodPost,
		Path:        "/integrations/tok_live_secret/archive",
		DisplayPath: "/integrations/{token}/archive",
	}

	err := newTestClient(t, api.URL).Do(context.Background(), request, nil)

	want := "POST /integrations/{token}/archive: HTTP 500 Internal Server Error: Cannot read properties of undefined (reading '_id')"
	if err == nil || err.Error() != want {
		t.Errorf("Error() = %v, want %q", err, want)
	}
	if received := api.requests(); len(received) != 1 || received[0].url.Path != request.Path {
		t.Errorf("the API must still receive the real path %q", request.Path)
	}
}

// Spike integration tokens are the secret half of a webhook URL. When the API
// cannot be reached at all, the error must not print them either.
func TestTransportErrorsNeverRevealTheSecretPath(t *testing.T) {
	request := Request{
		Method:      http.MethodPost,
		Path:        "/integrations/tok_live_secret/archive",
		DisplayPath: "/integrations/{token}/archive",
	}

	err := newTestClient(t, unreachableURL(t)).Do(context.Background(), request, nil)

	var transportError *TransportError
	if !errors.As(err, &transportError) {
		t.Fatalf("Do() error = %v (%T), want a *TransportError", err, err)
	}
	if strings.Contains(err.Error(), "tok_live_secret") {
		t.Errorf("Error() = %q reveals the secret path", err)
	}
	if !strings.Contains(err.Error(), "/integrations/{token}/archive") {
		t.Errorf("Error() = %q, want it to name the display path", err)
	}
}

// A proxy in front of Spike may echo the request path in its error page. The
// segment DisplayPath hides must not survive into the message.
func TestErrorMessagesThatEchoTheSecretPathAreRedacted(t *testing.T) {
	api := newFakeAPI(t, answerJSON(http.StatusBadGateway, map[string]any{
		"message": "upstream failed for /integrations/tok_live_secret/archive",
	}))
	request := Request{
		Method:      http.MethodDelete,
		Path:        "/integrations/tok_live_secret/archive",
		DisplayPath: "/integrations/{token}/archive",
	}

	err := newTestClient(t, api.URL).Do(context.Background(), request, nil)

	if err == nil || strings.Contains(err.Error(), "tok_live_secret") {
		t.Fatalf("Error() = %v, want the token redacted", err)
	}
	if !strings.Contains(err.Error(), "/integrations/[redacted]/archive") {
		t.Errorf("Error() = %q, want the echoed path kept with the token masked", err)
	}
}

func TestLongErrorMessagesAreTruncated(t *testing.T) {
	longText := strings.Repeat("validation failed; ", 200)

	cases := []struct {
		name        string
		contentType string
		body        string
	}{
		{"a long {message}", "application/json", `{"message":"` + longText + `"}`},
		{"a long {error}", "application/json", `{"error":"` + longText + `"}`},
		{"a long JSON string", "application/json", `"` + longText + `"`},
		{"long plain text", "text/plain", longText},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			api := newFakeAPI(t, answerWith(http.StatusBadRequest, testCase.contentType, testCase.body))

			err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodGet, Path: "/teams"}, nil)

			apiError, ok := AsAPIError(err)
			if !ok {
				t.Fatalf("Do() error = %v, want an *APIError", err)
			}
			if !strings.HasSuffix(apiError.Message, "…") {
				t.Errorf("Message does not end with an ellipsis: %q", apiError.Message)
			}
			if length := len(strings.TrimSuffix(apiError.Message, "…")); length > maxMessageLength {
				t.Errorf("Message keeps %d bytes of upstream text, want at most %d", length, maxMessageLength)
			}
			if len(err.Error()) > maxMessageLength+100 {
				t.Errorf("Error() is %d bytes long, want the message capped", len(err.Error()))
			}
		})
	}
}

// A message cut in the middle of a multi-byte character is not valid UTF-8.
// terraform-plugin-go replaces the broken bytes with U+FFFD before sending the
// diagnostic (tfprotov6/internal/toproto/diagnostic.go), so the practitioner
// sees a stray "�" at the cut: cosmetic, but the cut should respect runes.
func TestTruncatedErrorMessagesStayValidUTF8(t *testing.T) {
	// 499 ASCII bytes put the two-byte "é" across the 500-byte cut.
	message := strings.Repeat("a", maxMessageLength-1) + strings.Repeat("é", 50)
	api := newFakeAPI(t, answerJSON(http.StatusBadRequest, map[string]any{"message": message}))

	err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodGet, Path: "/teams"}, nil)

	apiError, ok := AsAPIError(err)
	if !ok {
		t.Fatalf("Do() error = %v, want an *APIError", err)
	}
	if !utf8.ValidString(apiError.Message) {
		t.Errorf("Message is not valid UTF-8: %q", apiError.Message[len(apiError.Message)-8:])
	}
}

// The API key is a custom header, so Go's redirect handling, which only strips
// Authorization and cookies, would forward it to wherever a redirect points.
func TestTheAPIKeyIsNeverForwardedToAnotherHost(t *testing.T) {
	elsewhere := newFakeAPI(t, answerJSON(http.StatusOK, map[string]any{}))
	elsewhereByAnotherName := strings.Replace(elsewhere.URL, "127.0.0.1", "localhost", 1)
	origin := newFakeAPI(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhereByAnotherName+r.URL.Path, http.StatusFound)
	})

	_ = newTestClient(t, origin.URL).Do(context.Background(),
		Request{Method: http.MethodPost, Path: "/services/create", Body: map[string]any{"name": "Checkout"}}, nil)

	for _, request := range elsewhere.requests() {
		if request.header.Get("x-api-key") != "" {
			t.Errorf("the API key was sent to %s after a redirect", elsewhereByAnotherName)
		}
	}
}
