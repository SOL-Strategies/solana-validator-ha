package ha

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/log"
	"github.com/sol-strategies/solana-validator-ha/internal/config"
	"github.com/stretchr/testify/require"
)

// Actual RPC failures followed by skipped polls must neither promote a standby
// nor demote a healthy active, even when old leaderless evidence reached threshold.
func TestAllClusterEndpointsCoolingCannotTriggerHA(t *testing.T) {
	for _, mode := range []string{"urls", "providers"} {
		for _, role := range []string{"passive", "active"} {
			t.Run(mode+"/"+role, func(t *testing.T) {
				cfg := createTestConfig()
				identity := cfg.Validator.Identities.PassivePubkey()
				if role == "active" {
					identity = cfg.Validator.Identities.ActivePubkey()
				}
				local := newLocalValidatorStub(t, 1000, identity)
				cfg.Validator.RPCURL = local.url
				cfg.Cluster.RPCURLCooldownDuration = time.Hour
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					w.Header().Set("Retry-After", "3600")
					http.Error(w, "rate limited", http.StatusServiceUnavailable)
				}))
				defer server.Close()
				if mode == "urls" {
					cfg.Cluster.RPCURLs = []string{server.URL}
				} else {
					cfg.Cluster.RPCURLs = nil
					cfg.Cluster.RPCProviders = map[string]config.RPCProvider{
						"primary": {URL: server.URL, Priority: new(0), RateLimitHTTPResponse: &config.RateLimitHTTPResponse{Header: &config.RPCHeader{Key: "Retry-After", ParseValueAs: "retry_after"}}},
					}
				}
				cfg.Cluster.SetDefaults()
				require.NoError(t, cfg.Cluster.Validate())
				manager := newTakeoverCandidate(t, cfg, "185.0.0.1")
				defer manager.cancel()
				manager.gossipState.SetRefreshNoOpForTest(false)
				initialCount := manager.gossipState.LeaderlessSamplesCount
				for poll := 1; poll <= cfg.Failover.LeaderlessSamplesThreshold*3; poll++ {
					// A moving local slot proves the active is healthy during the RPC outage.
					local.setSlot(uint64(1000 + poll))
					manager.ensureHAState()
					require.True(t, manager.gossipState.LastRefreshHadRPCError())
					require.Equal(t, initialCount, manager.gossipState.LeaderlessSamplesCount)
					require.Equal(t, "idle", manager.cache.GetState().FailoverStatus)
				}
				require.Equal(t, int32(1), requests.Load(), "cooling polls must send no requests")
				require.True(t, manager.cache.GetState().ClusterRPCOutage)
			})
		}
	}
}

func TestManagerFileRPCProvider(t *testing.T) {
	cfg := createTestConfig()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req struct {
			ID any `json:"id"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []any{}})
	}))
	defer server.Close()
	endpoint := server.URL + "/path-secret?api-key=query-secret"
	path := filepath.Join(t.TempDir(), "rpc")
	require.NoError(t, os.WriteFile(path, []byte(endpoint), 0600))
	source := (&url.URL{Scheme: "file", Path: path}).String()
	cfg.Cluster.RPCURLs = nil
	cfg.Cluster.RPCProviders = map[string]config.RPCProvider{"secret": {URL: source, Priority: new(0)}}
	cfg.Cluster.SetDefaults()
	require.NoError(t, cfg.Cluster.Validate())
	var logs bytes.Buffer
	previous := log.Default()
	log.SetDefault(log.NewWithOptions(&logs, log.Options{Level: log.DebugLevel}))
	defer log.SetDefault(previous)
	manager := NewManager(NewManagerOptions{Cfg: cfg, GetPublicIPFunc: mockPublicIPFunc})
	require.NoError(t, manager.initialize())
	defer manager.cancel()
	manager.gossipState.Refresh()
	require.False(t, manager.gossipState.LastRefreshHadRPCError())
	require.Positive(t, requests.Load())
	require.Contains(t, logs.String(), source)
	require.Contains(t, logs.String(), "RPC provider selected")
	for _, secret := range []string{endpoint, "path-secret", "query-secret"} {
		require.NotContains(t, logs.String(), secret)
	}
}
