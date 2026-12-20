package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func loadProviderCluster(t *testing.T, body string) (*Cluster, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("cluster:\n  name: mainnet-beta\n"+body), 0600))
	cfg, err := New(NewConfigParams{})
	require.NoError(t, err)
	if err := cfg.LoadFromFile(path); err != nil {
		return nil, err
	}
	cfg.Cluster.SetDefaults()
	return &cfg.Cluster, cfg.Cluster.Validate()
}

func TestRPCProvidersLoadAndDefaults(t *testing.T) {
	cluster, err := loadProviderCluster(t, `  rpc_providers:
    secondary:
      url: https://secondary.example.com
      priority: 1
    primary:
      url: https://primary.example.com
      priority: 0
      cooldown_duration: 1m
      rate_limit_http_response:
        header:
          key: Retry-After
          parse_value_as: retry_after
`)
	require.NoError(t, err)
	require.Nil(t, cluster.RPCURLs)
	require.Equal(t, 60*time.Second, cluster.RPCURLCooldownDuration)
	require.Equal(t, time.Minute, *cluster.RPCProviders["primary"].CooldownDuration)
	require.Equal(t, []string{"https://primary.example.com", "https://secondary.example.com"}, cluster.ResolvedRPCURLs())
	require.NoError(t, cluster.Validate())
}

func TestRPCProvidersInvalidConfiguration(t *testing.T) {
	for name, body := range map[string]string{
		"both":                "  rpc_urls: []\n  rpc_providers: {}\n",
		"null and providers":  "  rpc_urls: null\n  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0}\n",
		"empty map":           "  rpc_providers: {}\n",
		"null map":            "  rpc_providers: null\n",
		"fractional priority": "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0.5}\n",
		"string priority":     "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: '0'}\n",
		"missing priority":    "  rpc_providers:\n    a: {url: 'https://a.example.com'}\n",
		"negative priority":   "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: -1}\n",
		"duplicate priority":  "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0}\n    b: {url: 'https://b.example.com', priority: 0}\n",
		"gap":                 "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 1}\n",
		"missing url":         "  rpc_providers:\n    a: {priority: 0}\n",
		"empty name":          "  rpc_providers:\n    ' ': {url: 'https://a.example.com', priority: 0}\n",
		"zero cooldown":       "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0, cooldown_duration: 0s}\n",
		"negative cooldown":   "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0, cooldown_duration: '-1m'}\n",
		"missing header":      "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0, rate_limit_http_response: {}}\n",
		"missing parser":      "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0, rate_limit_http_response: {header: {key: Retry-After}}}\n",
		"unknown parser":      "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0, rate_limit_http_response: {header: {key: Retry-After, parse_value_as: datetime}}}\n",
		"bad header name":     "  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0, rate_limit_http_response: {header: {key: 'not a header', parse_value_as: seconds}}}\n",
	} {
		t.Run(name, func(t *testing.T) { _, err := loadProviderCluster(t, body); require.Error(t, err) })
	}
	for _, parser := range []string{"seconds", "milliseconds", "miliseconds", "retry_after"} {
		t.Run(parser, func(t *testing.T) {
			_, err := loadProviderCluster(t, fmt.Sprintf("  rpc_providers:\n    a: {url: 'https://a.example.com', priority: 0, rate_limit_http_response: {header: {key: X-Retry, parse_value_as: %s}}}\n", parser))
			require.NoError(t, err)
		})
	}
}

func TestRPCProvidersUniqueResolvedURLs(t *testing.T) {
	endpoint := "https://rpc.example.com/path-secret?api-key=query-secret"
	first, second := rpcSecretFile(t, endpoint), rpcSecretFile(t, endpoint)
	for _, sources := range [][2]string{{endpoint, endpoint}, {endpoint, first}, {first, second}} {
		cluster := &Cluster{Name: "custom", RPCProviders: map[string]RPCProvider{
			"a": {URL: sources[0], Priority: new(0)}, "b": {URL: sources[1], Priority: new(1)},
		}}
		cluster.SetDefaults()
		err := cluster.Validate()
		require.ErrorContains(t, err, "duplicates the resolved URL")
		require.Contains(t, err.Error(), "[a]")
		require.Contains(t, err.Error(), "[b]")
		require.NotContains(t, err.Error(), "secret")
		require.Equal(t, sources[0], cluster.RPCProviders["a"].URL, "resolution must be atomic")
		require.Empty(t, cluster.RPCURLLabels())
	}
}

func TestRPCProviderFileResolutionIsRepeatable(t *testing.T) {
	endpoint := "https://rpc.example.com/?key=secret"
	source := rpcSecretFile(t, endpoint)
	cluster, err := loadProviderCluster(t, fmt.Sprintf("  rpc_providers:\n    secret: {url: %q, priority: 0}\n", source))
	require.NoError(t, err)
	require.Equal(t, endpoint, cluster.RPCProviders["secret"].URL)
	require.Equal(t, source, cluster.RPCURLLabels()[endpoint])
	// Remove the source to prove repeated validation uses already resolved values.
	parsed, err := url.Parse(source)
	require.NoError(t, err)
	path := parsed.Path
	require.NoError(t, os.Remove(path))
	require.NoError(t, cluster.Validate())
}
