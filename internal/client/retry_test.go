package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// failThenSucceed answers the first failures attempts with failure and every
// later attempt with a 200 JSON body.
func failThenSucceed(failures int, failure answerFunc) answerFunc {
	return func(attempt int, w http.ResponseWriter, r *http.Request) {
		if attempt <= failures {
			failure(attempt, w, r)
			return
		}
		answerJSON(http.StatusOK, map[string]any{"teams": []any{}})(attempt, w, r)
	}
}

func answerStatus(status int) answerFunc {
	return answerJSON(status, map[string]any{"message": http.StatusText(status)})
}

func answerByDroppingTheConnection(int, http.ResponseWriter, *http.Request) {
	dropConnection()
}

func TestReadsAreRetriedOnTransientFailures(t *testing.T) {
	cases := []struct {
		name    string
		failure answerFunc
	}{
		{"502 Bad Gateway", answerStatus(http.StatusBadGateway)},
		{"503 Service Unavailable", answerStatus(http.StatusServiceUnavailable)},
		{"504 Gateway Timeout", answerStatus(http.StatusGatewayTimeout)},
		{"a dropped connection", answerByDroppingTheConnection},
	}
	for _, testCase := range cases {
		t.Run(testCase.name+" then success", func(t *testing.T) {
			api := newFakeAPI(t, failThenSucceed(readAttempts-1, testCase.failure))

			var teams struct {
				Teams []any `json:"teams"`
			}
			err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodGet, Path: "/teams"}, &teams)

			if err != nil {
				t.Fatalf("Do() error = %v, want success on attempt %d", err, readAttempts)
			}
			if api.attempts() != readAttempts {
				t.Errorf("attempts = %d, want %d", api.attempts(), readAttempts)
			}
			if teams.Teams == nil {
				t.Errorf("the successful attempt's body was not decoded")
			}
		})

		t.Run(testCase.name+" every time", func(t *testing.T) {
			api := newFakeAPI(t, testCase.failure)

			err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodGet, Path: "/teams"}, nil)

			if err == nil {
				t.Fatal("Do() succeeded, want the last failure")
			}
			if api.attempts() != readAttempts {
				t.Errorf("attempts = %d, want the client to give up after %d", api.attempts(), readAttempts)
			}
		})
	}
}

func TestReadsGiveUpOnAnUnreachableAPIAfterThreeAttempts(t *testing.T) {
	transport := &countingTransport{}
	api, err := New(Config{
		BaseURL:    unreachableURL(t),
		APIKey:     testAPIKey,
		HTTPClient: &http.Client{Transport: transport, Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	api.retryDelay = time.Millisecond

	err = api.Do(context.Background(), Request{Method: http.MethodGet, Path: "/orgs/info"}, nil)

	var transportError *TransportError
	if !errors.As(err, &transportError) {
		t.Fatalf("Do() error = %v (%T), want a *TransportError", err, err)
	}
	if transportError.Method != http.MethodGet || transportError.Path != "/orgs/info" {
		t.Errorf("transport error names %s %s, want GET /orgs/info", transportError.Method, transportError.Path)
	}
	if got := transport.roundTrips.Load(); got != readAttempts {
		t.Errorf("round trips = %d, want %d", got, readAttempts)
	}
}

func TestReadsAreNotRetriedOnPermanentFailures(t *testing.T) {
	for _, status := range []int{
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusConflict, http.StatusTooManyRequests, http.StatusInternalServerError,
	} {
		t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
			api := newFakeAPI(t, answerStatus(status))

			err := newTestClient(t, api.URL).Do(context.Background(), Request{Method: http.MethodGet, Path: "/teams"}, nil)

			if StatusCode(err) != status {
				t.Errorf("StatusCode() = %d, want %d", StatusCode(err), status)
			}
			if api.attempts() != 1 {
				t.Errorf("attempts = %d, want 1", api.attempts())
			}
		})
	}
}

// A write that failed may still have been applied: retrying it could create a
// duplicate record, so writes are sent exactly once whatever happens.
func TestWritesAreNeverRetried(t *testing.T) {
	failures := []struct {
		name   string
		answer answerFunc
	}{
		{"503 Service Unavailable", answerStatus(http.StatusServiceUnavailable)},
		{"502 Bad Gateway", answerStatus(http.StatusBadGateway)},
		{"a dropped connection", answerByDroppingTheConnection},
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, failure := range failures {
			t.Run(method+" after "+failure.name, func(t *testing.T) {
				api := newFakeAPI(t, failThenSucceed(1, failure.answer))

				err := newTestClient(t, api.URL).Do(context.Background(),
					Request{Method: method, Path: "/services/create", Body: map[string]any{"name": "Checkout"}}, nil)

				if err == nil {
					t.Fatal("Do() succeeded, which means the write was sent twice")
				}
				if api.attempts() != 1 {
					t.Errorf("attempts = %d, want exactly 1", api.attempts())
				}
			})
		}
	}
}

func TestCancellingTheContextStopsRetries(t *testing.T) {
	t.Run("while waiting to retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		api := newFakeAPI(t, func(attempt int, w http.ResponseWriter, r *http.Request) {
			cancel()
			answerStatus(http.StatusServiceUnavailable)(attempt, w, r)
		})
		client := newTestClient(t, api.URL)
		client.retryDelay = time.Hour

		started := time.Now()
		err := client.Do(ctx, Request{Method: http.MethodGet, Path: "/teams"}, nil)

		if err == nil {
			t.Fatal("Do() succeeded, want the failure that preceded the cancellation")
		}
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Errorf("Do() took %s, want it to stop waiting as soon as the context is cancelled", elapsed)
		}
		if api.attempts() != 1 {
			t.Errorf("attempts = %d, want 1", api.attempts())
		}
		// The cancellation can land before or after the 503 is read; either
		// failure is acceptable, a success or a second attempt is not.
		if StatusCode(err) != http.StatusServiceUnavailable && !errors.Is(err, context.Canceled) {
			t.Errorf("Do() error = %v, want the 503 or context.Canceled", err)
		}
	})

	t.Run("before the first attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		api := newFakeAPI(t, answerStatus(http.StatusServiceUnavailable))

		err := newTestClient(t, api.URL).Do(ctx, Request{Method: http.MethodGet, Path: "/teams"}, nil)

		if !errors.Is(err, context.Canceled) {
			t.Errorf("Do() error = %v, want context.Canceled", err)
		}
		if api.attempts() != 0 {
			t.Errorf("attempts = %d, want nothing sent", api.attempts())
		}
	})
}
