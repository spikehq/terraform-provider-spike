package client

// These tests live inside package client for one reason: to shorten the
// unexported retry delay so retry scenarios run in milliseconds. Everything
// they assert is observable through the exported API.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testAPIKey    = "spike-test-key-7f3a"
	testUserAgent = "terraform-provider-spike/test (Terraform 1.16.1)"
)

// newTestClient points a Client at baseURL with a retry delay short enough
// for tests.
func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	api, err := New(Config{BaseURL: baseURL, APIKey: testAPIKey, UserAgent: testUserAgent})
	if err != nil {
		t.Fatalf("building the client: %v", err)
	}
	api.retryDelay = time.Millisecond
	return api
}

// receivedRequest is what the fake API saw of one call.
type receivedRequest struct {
	method string
	url    *url.URL
	header http.Header
	body   []byte
}

// answerFunc decides the fake API's reply. attempt counts every request the
// server has received so far, starting at 1.
type answerFunc func(attempt int, w http.ResponseWriter, r *http.Request)

// fakeAPI is an httptest server that records every request it receives.
type fakeAPI struct {
	URL string

	mutex    sync.Mutex
	received []receivedRequest
}

func newFakeAPI(t *testing.T, answer answerFunc) *fakeAPI {
	t.Helper()
	api := &fakeAPI{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		api.mutex.Lock()
		api.received = append(api.received, receivedRequest{
			method: r.Method, url: r.URL, header: r.Header.Clone(), body: body,
		})
		attempt := len(api.received)
		api.mutex.Unlock()
		answer(attempt, w, r)
	}))
	t.Cleanup(server.Close)
	api.URL = server.URL
	return api
}

func (api *fakeAPI) requests() []receivedRequest {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	return append([]receivedRequest(nil), api.received...)
}

func (api *fakeAPI) attempts() int { return len(api.requests()) }

// answerWith always replies with the same status, content type and body.
func answerWith(status int, contentType, body string) answerFunc {
	return func(_ int, w http.ResponseWriter, _ *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// answerJSON always replies with status and body encoded as JSON.
func answerJSON(status int, body any) answerFunc {
	encoded, _ := json.Marshal(body)
	return answerWith(status, "application/json; charset=utf-8", string(encoded))
}

// dropConnection closes the connection without sending a response, which is
// what a load balancer restarting mid-request looks like to the client.
func dropConnection() {
	panic(http.ErrAbortHandler)
}

// unreachableURL returns the address of a server that has already stopped,
// so connecting to it is refused.
func unreachableURL(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	address := server.URL
	server.Close()
	return address
}

// countingTransport counts round trips, including the ones that never reach a
// server because the connection is refused.
type countingTransport struct {
	roundTrips atomic.Int32
}

func (transport *countingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.roundTrips.Add(1)
	return http.DefaultTransport.RoundTrip(request)
}

func TestNewRejectsAnUnusableConfiguration(t *testing.T) {
	cases := []struct {
		name         string
		config       Config
		errorMessage string
	}{
		{"no API key", Config{BaseURL: "https://api.spike.sh"}, "an API key is required"},
		{"a blank API key", Config{BaseURL: "https://api.spike.sh", APIKey: "   "}, "an API key is required"},
		{"a base URL without a scheme", Config{BaseURL: "api.spike.sh", APIKey: testAPIKey}, "is not an absolute http(s) URL"},
		{"a base URL that does not parse", Config{BaseURL: "http://[::1", APIKey: testAPIKey}, "is not an absolute http(s) URL"},
		{"a base URL that is not http", Config{BaseURL: "ftp://api.spike.sh", APIKey: testAPIKey}, "must use http or https"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			api, err := New(testCase.config)
			if err == nil || !strings.Contains(err.Error(), testCase.errorMessage) {
				t.Fatalf("New() error = %v, want it to mention %q", err, testCase.errorMessage)
			}
			if api != nil {
				t.Errorf("New() returned a client alongside the error")
			}
		})
	}
}

func TestEveryRequestCarriesTheKeyAndIdentityHeaders(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}
	cases := []struct {
		name    string
		request Request
	}{
		{"a read for no team", Request{Method: http.MethodGet, Path: "/teams"}},
		{"a read for a team", Request{Method: http.MethodGet, Path: "/services", TeamID: "64a000000000000000000011"}},
		{"a create with a body", Request{Method: http.MethodPost, Path: "/services/create",
			Body: payload{Name: "Checkout"}, TeamID: "64a000000000000000000011"}},
		{"an update with a body and no team", Request{Method: http.MethodPut, Path: "/services/abc/update",
			Body: payload{Name: "Checkout v2"}}},
		{"an archive without a body", Request{Method: http.MethodDelete, Path: "/services/abc/archive",
			TeamID: "64a000000000000000000012"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			api := newFakeAPI(t, answerJSON(http.StatusOK, map[string]any{}))
			if err := newTestClient(t, api.URL).Do(context.Background(), testCase.request, nil); err != nil {
				t.Fatalf("Do() error = %v", err)
			}

			received := api.requests()
			if len(received) != 1 {
				t.Fatalf("the API received %d requests, want 1", len(received))
			}
			request := received[0]

			expectHeader(t, request.header, "x-api-key", testAPIKey)
			expectHeader(t, request.header, "Accept", "application/json")
			expectHeader(t, request.header, "User-Agent", testUserAgent)
			expectHeader(t, request.header, "x-team-id", testCase.request.TeamID)
			if testCase.request.Body != nil {
				expectHeader(t, request.header, "Content-Type", "application/json")
				var sent payload
				if err := json.Unmarshal(request.body, &sent); err != nil || sent != testCase.request.Body {
					t.Errorf("body = %s, want the JSON of %+v", request.body, testCase.request.Body)
				}
			} else {
				expectHeader(t, request.header, "Content-Type", "")
				if len(request.body) != 0 {
					t.Errorf("a request without a Body sent %q", request.body)
				}
			}

			if strings.Contains(request.url.String(), testAPIKey) || request.url.Query().Has("apiKey") {
				t.Errorf("the API key reached the URL: %s", request.url)
			}
		})
	}
}

func expectHeader(t *testing.T, header http.Header, name, want string) {
	t.Helper()
	if got := header.Get(name); got != want {
		t.Errorf("header %s = %q, want %q", name, got, want)
	}
}

func TestRequestsAreSentBelowTheBaseURL(t *testing.T) {
	cases := []struct {
		name         string
		basePath     string
		request      Request
		wantPath     string
		wantRawQuery string
	}{
		{"a bare host", "", Request{Method: http.MethodGet, Path: "/teams"}, "/teams", ""},
		{"a bare host with a trailing slash", "/", Request{Method: http.MethodGet, Path: "/teams"}, "/teams", ""},
		{"a path prefix", "/spike-api", Request{Method: http.MethodPost, Path: "/escalations/create", Body: map[string]any{}},
			"/spike-api/escalations/create", ""},
		{"a path prefix with a trailing slash", "/spike-api/", Request{Method: http.MethodGet, Path: "/teams"},
			"/spike-api/teams", ""},
		{"query parameters", "/spike-api", Request{Method: http.MethodGet, Path: "/incidents",
			Query: url.Values{"page": {"2"}, "search": {"db down"}}},
			"/spike-api/incidents", "page=2&search=db+down"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			api := newFakeAPI(t, answerJSON(http.StatusOK, map[string]any{}))
			if err := newTestClient(t, api.URL+testCase.basePath).Do(context.Background(), testCase.request, nil); err != nil {
				t.Fatalf("Do() error = %v", err)
			}
			request := api.requests()[0]
			if request.url.Path != testCase.wantPath {
				t.Errorf("path = %q, want %q", request.url.Path, testCase.wantPath)
			}
			if request.url.RawQuery != testCase.wantRawQuery {
				t.Errorf("query = %q, want %q", request.url.RawQuery, testCase.wantRawQuery)
			}
		})
	}
}

func TestSuccessfulResponsesAreDecoded(t *testing.T) {
	type service struct {
		ID   string `json:"_id"`
		Name string `json:"name"`
	}
	serviceJSON := `{"_id":"65a","name":"Checkout","internal":"ignored"}`

	t.Run("into a struct", func(t *testing.T) {
		api := newFakeAPI(t, answerWith(http.StatusOK, "application/json", serviceJSON))
		var decoded service
		if err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodGet, Path: "/services/65a"}, &decoded); err != nil {
			t.Fatalf("Do() error = %v", err)
		}
		if decoded != (service{ID: "65a", Name: "Checkout"}) {
			t.Errorf("decoded = %+v", decoded)
		}
	})

	t.Run("kept raw", func(t *testing.T) {
		api := newFakeAPI(t, answerWith(http.StatusOK, "application/json", serviceJSON))
		var raw json.RawMessage
		if err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodGet, Path: "/services/65a"}, &raw); err != nil {
			t.Fatalf("Do() error = %v", err)
		}
		if string(raw) != serviceJSON {
			t.Errorf("raw = %s, want %s", raw, serviceJSON)
		}
	})

	t.Run("discarded when no result is wanted, even if it is not JSON", func(t *testing.T) {
		api := newFakeAPI(t, answerWith(http.StatusOK, "text/plain", "OK"))
		if err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodDelete, Path: "/services/65a/archive"}, nil); err != nil {
			t.Fatalf("Do() error = %v", err)
		}
	})

	t.Run("an empty body leaves the result untouched", func(t *testing.T) {
		api := newFakeAPI(t, answerWith(http.StatusNoContent, "", ""))
		decoded := service{ID: "unchanged"}
		if err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodPut, Path: "/services/65a/update", Body: map[string]any{}}, &decoded); err != nil {
			t.Fatalf("Do() error = %v", err)
		}
		if decoded.ID != "unchanged" {
			t.Errorf("decoded = %+v, want it untouched", decoded)
		}
	})
}

func TestASuccessThatIsNotJSONIsAClearError(t *testing.T) {
	api := newFakeAPI(t, answerWith(http.StatusOK, "text/html", "<!DOCTYPE html><html><body>Login</body></html>"))
	request := Request{
		Method:      http.MethodGet,
		Path:        "/integrations/tok_secret/edit",
		DisplayPath: "/integrations/{token}/edit",
	}

	var decoded map[string]any
	err := newTestClient(t, api.URL).Do(context.Background(), request, &decoded)

	if err == nil {
		t.Fatal("Do() succeeded, want an error for an HTML body")
	}
	want := "GET /integrations/{token}/edit: the response was not the JSON this provider expects"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to contain %q", err, want)
	}
	if strings.Contains(err.Error(), "tok_secret") {
		t.Errorf("error = %q reveals the secret path", err)
	}
	if StatusCode(err) != 0 {
		t.Errorf("StatusCode() = %d, want 0: a 2xx is not an API error", StatusCode(err))
	}
}
