package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/log"
	"github.com/stretchr/testify/require"
)

func TestParseCooldown(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		parser, value string
		want          time.Duration
		invalid       bool
	}{
		{"seconds", " 1.5 ", 1500 * time.Millisecond, false},
		{"milliseconds", "1.5", 1500 * time.Microsecond, false},
		{"miliseconds", "1500", 1500 * time.Millisecond, false},
		{"retry_after", "120", 2 * time.Minute, false},
		{"retry_after", now.Add(time.Minute).Format(http.TimeFormat), time.Minute, false},
		{"retry_after", now.Add(-time.Minute).Format(http.TimeFormat), 0, false},
		{"retry_after", "0", 0, false},
		{"seconds", "0", 0, false},
		{"seconds", "", 0, true}, {"seconds", "-1", 0, true},
		{"seconds", "NaN", 0, true}, {"seconds", "Inf", 0, true},
		{"seconds", "1e3", 0, true}, {"seconds", "1s", 0, true},
		{"seconds", "9223372036854775807", 0, true},
		{"retry_after", "18446744073709551615", 0, true},
		{"retry_after", "1.5", 0, true},
		{"retry_after", "2026-12-21T00:01:00Z", 0, true},
		{"retry_after", "Fri, 31 Dec 9999 23:59:59 GMT", 0, true},
		{"seconds", "1, 2", 0, true}, {"unknown", "1", 0, true},
	} {
		t.Run(tc.parser+"/"+tc.value, func(t *testing.T) {
			got, err := parseCooldown(tc.value, tc.parser, now)
			if tc.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestProviderNon200Responses(t *testing.T) {
	for _, status := range []int{201, 204, 301, 302, 307, 400, 403, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("x-retry-after", "2.5")
				w.Header().Set("Location", "/must-not-follow")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":42}`))
			}))
			defer server.Close()
			c := NewProviderClient("test", []Provider{{Name: "a", URL: server.URL, HeaderKey: "X-Retry-After", ParseValueAs: "seconds"}})
			now := time.Now()
			c.now = func() time.Time { return now }
			_, err := c.GetSlot(context.Background())
			require.Error(t, err)
			require.Equal(t, now.Add(2500*time.Millisecond), c.urlCooldowns["a"])
			_, err = c.GetSlot(context.Background())
			var cooling *EndpointsCoolingError
			require.ErrorAs(t, err, &cooling)
			require.Equal(t, c.urlCooldowns["a"], cooling.RetryAt)
			require.Equal(t, int32(1), calls.Load(), "neither redirect nor cooldown may send another request")
		})
	}
}

func TestProviderCooldownFallbackAndDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name     string
		values   []string
		provider time.Duration
		key      string
		want     time.Duration
		log      string
	}{
		{"missing provider", nil, time.Minute, "Retry-After", time.Minute, "WARN"},
		{"missing global", nil, 0, "Retry-After", 5 * time.Minute, "WARN"},
		{"invalid provider", []string{"invalid-secret"}, time.Minute, "Retry-After", time.Minute, "ERRO"},
		{"invalid global", []string{"invalid-secret"}, 0, "Retry-After", 5 * time.Minute, "ERRO"},
		{"duplicate values", []string{"1", "2"}, time.Minute, "Retry-After", time.Minute, "ERRO"},
		{"no config provider", nil, time.Minute, "", time.Minute, ""},
		{"no config global", nil, 0, "", 5 * time.Minute, ""},
		{"header overrides provider", []string{"2"}, time.Minute, "Retry-After", 2 * time.Second, ""},
		{"zero overrides provider", []string{"0"}, time.Minute, "Retry-After", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, value := range tc.values {
					w.Header().Add("Retry-After", value)
				}
				http.Error(w, "body-secret", 503)
			}))
			defer server.Close()
			endpoint := server.URL + "/path-secret?api-key=query-secret"
			c := NewProviderClient("test", []Provider{{Name: "a", URL: endpoint, Label: "file:///run/secrets/rpc", HeaderKey: tc.key, ParseValueAs: "seconds", CooldownDuration: tc.provider}}).WithCooldown(5 * time.Minute)
			var logs bytes.Buffer
			c.logger = log.NewWithOptions(&logs, log.Options{Level: log.DebugLevel})
			now := time.Now()
			c.now = func() time.Time { return now }
			_, err := c.GetSlot(context.Background())
			require.Error(t, err)
			require.Equal(t, now.Add(tc.want), c.urlCooldowns["a"])
			if tc.log != "" {
				require.Contains(t, logs.String(), tc.log)
			}
			for _, secret := range []string{endpoint, "path-secret", "query-secret", "body-secret", "invalid-secret"} {
				require.NotContains(t, logs.String(), secret)
				require.NotContains(t, err.Error(), secret)
			}
		})
	}
}

func TestProviderPriorityCooldownAndRecovery(t *testing.T) {
	var firstCalls, secondCalls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalls.Add(1)
		if fail.Load() {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "limited", 429)
			return
		}
		w.Header().Set("Retry-After", "999") // Headers on HTTP 200 must be ignored.
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":41}`))
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalls.Add(1)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":42}`))
	}))
	defer second.Close()
	c := NewProviderClient("test", []Provider{{Name: "first", URL: first.URL, HeaderKey: "Retry-After", ParseValueAs: "retry_after"}, {Name: "second", URL: second.URL}})
	now := time.Now()
	c.now = func() time.Time { return now }
	for range 3 {
		slot, err := c.GetSlot(context.Background())
		require.NoError(t, err)
		require.Equal(t, uint64(42), slot)
	}
	require.Equal(t, int32(1), firstCalls.Load())
	require.Equal(t, int32(3), secondCalls.Load())
	fail.Store(false)
	now = now.Add(time.Minute)
	for range 3 {
		slot, err := c.GetSlot(context.Background())
		require.NoError(t, err)
		require.Equal(t, uint64(41), slot)
	}
	require.Equal(t, int32(4), firstCalls.Load())
	require.Equal(t, int32(3), secondCalls.Load())
	require.False(t, c.urlCooldowns["first"].After(now))
}

func TestStrictArrayCooldown(t *testing.T) {
	first, second := slotServer(t), slotServer(t)
	c := NewClient("test", first.URL, second.URL).WithStrictCooldown()
	now := time.Now()
	c.now = func() time.Time { return now }
	c.lastSuccessfulURL = first.URL
	require.Equal(t, []string{second.URL, first.URL}, c.getURLsToTry())
	c.urlCooldowns[first.URL] = now.Add(time.Minute)
	c.urlCooldowns[second.URL] = now.Add(2 * time.Minute)
	_, err := c.GetSlot(context.Background())
	var cooling *EndpointsCoolingError
	require.ErrorAs(t, err, &cooling)
	require.Equal(t, now.Add(time.Minute), cooling.RetryAt)
	now = now.Add(time.Minute)
	require.Equal(t, []string{first.URL}, c.getURLsToTry())
	_, err = c.GetSlot(context.Background())
	require.NoError(t, err)
}

func TestProviderTransportAndCallerCancellation(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	endpoint := server.URL
	server.Close()
	c := NewProviderClient("test", []Provider{{Name: "a", URL: endpoint, CooldownDuration: time.Minute}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.GetSlot(ctx)
	require.Error(t, err)
	require.Empty(t, c.urlCooldowns)
	_, err = c.GetSlot(context.Background())
	require.Error(t, err)
	require.True(t, c.urlCooldowns["a"].After(time.Now()))
	_, err = c.GetSlot(context.Background())
	var cooling *EndpointsCoolingError
	require.True(t, errors.As(err, &cooling))
}

func TestClusterURLCooldownLogsHTTPStatus(t *testing.T) {
	for _, status := range []int{403, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				// The HTTP status must survive even when the body uses an unrelated RPC code.
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"error":{"code":-32005,"message":"limited"}}`))
			}))
			defer server.Close()
			c := NewClient("test", server.URL).WithStrictCooldown()
			var logs bytes.Buffer
			c.logger = log.New(&logs)
			_, err := c.GetSlot(context.Background())
			require.Error(t, err)
			require.Contains(t, logs.String(), fmt.Sprintf("http_status=%d", status))
			_, err = c.GetSlot(context.Background())
			var cooling *EndpointsCoolingError
			require.ErrorAs(t, err, &cooling)
		})
	}
}

func TestCooldownWarningIncludesRetryDeadline(t *testing.T) {
	for _, provider := range []bool{false, true} {
		t.Run(fmt.Sprintf("provider=%t", provider), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "90")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			}))
			defer server.Close()
			var c *Client
			if provider {
				c = NewProviderClient("test", []Provider{{Name: "primary", URL: server.URL, HeaderKey: "Retry-After", ParseValueAs: "retry_after"}})
			} else {
				c = NewClient("test", server.URL).WithStrictCooldown().WithCooldown(90 * time.Second)
			}
			// Exercise UTC formatting even when the clock has a non-UTC location.
			now := time.Date(2026, 12, 21, 15, 4, 5, 123456789, time.FixedZone("AEST", 10*60*60))
			c.now = func() time.Time { return now }
			var logs bytes.Buffer
			c.logger = log.New(&logs)
			c.logger.SetFormatter(log.JSONFormatter)
			_, err := c.GetSlot(context.Background())
			require.Error(t, err)
			var entry map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &entry))
			require.Equal(t, "1m30s", entry["retry_in"])
			require.Equal(t, "2026-12-21T05:05:35.123456789Z", entry["cooldown_expires_at"])
			require.EqualValues(t, http.StatusTooManyRequests, entry["http_status"])
			key := server.URL
			if provider {
				key = "primary"
			}
			require.Equal(t, c.urlCooldowns[key].UTC().Format(time.RFC3339Nano), entry["cooldown_expires_at"])
		})
	}
}
