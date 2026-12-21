package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/log"
	"github.com/stretchr/testify/require"
)

func captureEndpointLogs(c *Client) *bytes.Buffer {
	logs := new(bytes.Buffer)
	c.logger = log.New(logs)
	c.logger.SetFormatter(log.JSONFormatter)
	return logs
}

func endpointSelections(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var entries []map[string]any
	decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for {
		var entry map[string]any
		err := decoder.Decode(&entry)
		if err == io.EOF {
			return entries
		}
		require.NoError(t, err)
		if entry["level"] == "info" {
			entries = append(entries, entry)
		}
	}
}

func TestProviderSelectionLogging(t *testing.T) {
	var primaryDown, backupDown atomic.Bool
	primaryDown.Store(true)
	backupDown.Store(true)
	server := func(down *atomic.Bool) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if down.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":42}`))
		}))
		t.Cleanup(s.Close)
		return s
	}
	primary, backup := server(&primaryDown), server(&backupDown)
	c := NewProviderClient("test", []Provider{
		{Name: "primary", URL: primary.URL + "/primary-secret", Label: "file:///run/secrets/primary"},
		{Name: "backup", URL: backup.URL + "/backup-secret", Label: "file:///run/secrets/backup"},
	}).WithEndpointLogging()
	now := time.Now()
	c.now = func() time.Time { return now }
	logs := captureEndpointLogs(c)
	call := func(wantSuccess bool) {
		t.Helper()
		_, err := c.GetSlot(context.Background())
		if wantSuccess {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}

	call(false) // Neither a failed initial request nor a skipped poll selects a provider.
	call(false)
	require.Empty(t, endpointSelections(t, logs))
	primaryDown.Store(false)
	backupDown.Store(false)
	now = now.Add(time.Minute)
	call(true)
	call(true)
	entries := endpointSelections(t, logs)
	require.Len(t, entries, 1)
	require.Equal(t, "RPC provider selected", entries[0]["msg"])
	require.Equal(t, "primary", entries[0]["provider"])
	require.Equal(t, "file:///run/secrets/primary", entries[0]["rpc_url"])
	require.Equal(t, "GetSlot", entries[0]["method"])
	require.NotContains(t, entries[0], "previous_provider")

	primaryDown.Store(true)
	call(true) // Primary fails; backup succeeds.
	call(true) // Repeated backup success is silent.
	entries = endpointSelections(t, logs)
	require.Len(t, entries, 2)
	require.Equal(t, "RPC provider changed", entries[1]["msg"])
	require.Equal(t, "primary", entries[1]["previous_provider"])
	require.Equal(t, "backup", entries[1]["provider"])
	require.Equal(t, "file:///run/secrets/primary", entries[1]["previous_rpc_url"])
	require.Equal(t, "file:///run/secrets/backup", entries[1]["rpc_url"])

	backupDown.Store(true)
	call(false)
	call(false)
	require.Len(t, endpointSelections(t, logs), 2)
	backupDown.Store(false)
	now = now.Add(time.Minute)
	call(true) // Same provider after total outage: no duplicate selection message.
	require.Len(t, endpointSelections(t, logs), 2)

	primaryDown.Store(false)
	now = now.Add(time.Minute)
	call(true) // Preferred provider recovers.
	call(true)
	entries = endpointSelections(t, logs)
	require.Len(t, entries, 3)
	require.Equal(t, "RPC provider changed", entries[2]["msg"])
	require.Equal(t, "backup", entries[2]["previous_provider"])
	require.Equal(t, "primary", entries[2]["provider"])
	for _, secret := range []string{"primary-secret", "backup-secret"} {
		require.NotContains(t, logs.String(), secret)
	}
}

func TestArraySelectionLoggingDoesNotReportRotation(t *testing.T) {
	first, second := slotServer(t), slotServer(t)
	c := NewClient("test", first.URL, second.URL).WithStrictCooldown().WithEndpointLogging()
	logs := captureEndpointLogs(c)
	var previous string
	for range 4 {
		_, err := c.GetSlot(context.Background())
		require.NoError(t, err)
		require.NotEqual(t, previous, c.lastSuccessfulURL, "success logging must preserve normal rotation")
		previous = c.lastSuccessfulURL
	}
	entries := endpointSelections(t, logs)
	require.Len(t, entries, 1)
	require.Equal(t, "RPC endpoint selected", entries[0]["msg"])
	require.Equal(t, first.URL, entries[0]["rpc_url"])
	require.NotContains(t, entries[0], "provider")
}

func TestEndpointSelectionLoggingDisabledByDefault(t *testing.T) {
	server := slotServer(t)
	clients := []*Client{
		NewClient("test", server.URL),
		NewProviderClient("test", []Provider{{Name: "primary", URL: server.URL}}),
	}
	for _, client := range clients {
		logs := captureEndpointLogs(client)
		for range 2 {
			_, err := client.GetSlot(context.Background())
			require.NoError(t, err)
		}
		require.Empty(t, logs.String(), "local and other clients must stay quiet unless explicitly enabled")
	}
}
