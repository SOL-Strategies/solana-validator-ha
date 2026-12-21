package config

import (
	"bufio"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	solanagorpc "github.com/solana-foundation/solana-go/v2/rpc"
)

// RPCHeader describes how to read a provider's cooldown response header.
type RPCHeader struct {
	Key          string `koanf:"key"`
	ParseValueAs string `koanf:"parse_value_as"`
}

// RateLimitHTTPResponse configures cooldown header parsing on non-200 responses.
type RateLimitHTTPResponse struct {
	Header *RPCHeader `koanf:"header"`
}

// RPCProvider declares a named cluster endpoint and its cooldown policy.
type RPCProvider struct {
	URL                   string                 `koanf:"url"`
	Priority              *int                   `koanf:"priority"`
	CooldownDuration      *time.Duration         `koanf:"cooldown_duration"`
	RateLimitHTTPResponse *RateLimitHTTPResponse `koanf:"rate_limit_http_response"`
}

// NamedRPCProvider is a resolved provider together with its configuration name.
type NamedRPCProvider struct {
	Name string
	RPCProvider
}

// Cluster represents the Solana cluster configuration
type Cluster struct {
	Name                string                 `koanf:"name"`
	RPCURLs             []string               `koanf:"rpc_urls"`
	RPCProviders        map[string]RPCProvider `koanf:"rpc_providers"`
	rpcURLsPresent      bool
	rpcProvidersPresent bool
	// rpcURLLabels retains safe source URIs for endpoints loaded from files.
	rpcURLLabels map[string]string
	// RPCTimeoutDuration is the per-call timeout for cluster RPC requests.
	// Default: 5s. Lower values detect hanging endpoints faster; set higher if your RPC is slow.
	RPCTimeoutDuration time.Duration `koanf:"rpc_timeout_duration"`
	// RPCURLCooldownDuration is the fallback cooldown for cluster RPC endpoints.
	// Default: 60s. Lower values retry throttled URLs sooner.
	RPCURLCooldownDuration time.Duration `koanf:"rpc_url_cooldown_duration"`
	// Consensus is deprecated and ignored; retained only to emit a startup warning.
	Consensus Consensus `koanf:"consensus"`
}

// Validate validates the cluster configuration and resolves file-backed RPC URLs.
// Resolution is committed only on success; subsequent validation uses the loaded values.
func (c *Cluster) Validate() error {
	// cluster.name must be set; any non-empty name is accepted (including custom
	// or future clusters such as Alpenglow), since RPC URLs are validated below.
	if c.Name == "" {
		return fmt.Errorf("cluster.name must not be empty")
	}

	// Exactly one endpoint mode may be configured.
	if (c.rpcURLsPresent || c.RPCURLs != nil) && (c.rpcProvidersPresent || c.RPCProviders != nil) {
		return fmt.Errorf("cluster.rpc_urls and cluster.rpc_providers are mutually exclusive")
	}
	if (c.rpcProvidersPresent || c.RPCProviders != nil) && len(c.RPCProviders) == 0 {
		return fmt.Errorf("cluster.rpc_providers must be a non-empty map")
	}
	if len(c.RPCURLs) == 0 && len(c.RPCProviders) == 0 {
		return fmt.Errorf("cluster.rpc_urls must be a non-empty list of valid RPC URLs")
	}

	resolved := make([]string, len(c.RPCURLs))
	labels := c.RPCURLLabels()
	for i, source := range c.RPCURLs {
		endpoint, label, err := resolveRPCURL(source)
		if err != nil {
			return fmt.Errorf("cluster.rpc_urls must be a list of valid RPC URLs: cluster.rpc_urls[%d]: %w", i, err)
		}
		resolved[i] = endpoint
		if label != "" {
			labels[endpoint] = label
		}
	}

	providers := make(map[string]RPCProvider, len(c.RPCProviders))
	priorities := make(map[int]bool)
	endpoints := make(map[string]string)
	for _, named := range c.OrderedRPCProviders() {
		name, provider := named.Name, named.RPCProvider
		prefix := "cluster.rpc_providers[" + name + "]"
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("cluster.rpc_providers names must not be blank")
		}
		if provider.Priority == nil || *provider.Priority < 0 || *provider.Priority >= len(c.RPCProviders) || priorities[*provider.Priority] {
			return fmt.Errorf("%s.priority must be unique and priorities must range from 0 to %d", prefix, len(c.RPCProviders)-1)
		}
		priorities[*provider.Priority] = true
		if provider.CooldownDuration != nil && *provider.CooldownDuration <= 0 {
			return fmt.Errorf("%s.cooldown_duration must be greater than zero", prefix)
		}
		if response := provider.RateLimitHTTPResponse; response != nil {
			if response.Header == nil || !validHTTPHeaderName(response.Header.Key) {
				return fmt.Errorf("%s.rate_limit_http_response.header.key must be a valid HTTP header name", prefix)
			}
			switch response.Header.ParseValueAs {
			case "seconds", "milliseconds", "miliseconds", "retry_after":
			default:
				return fmt.Errorf("%s.rate_limit_http_response.header.parse_value_as must be seconds, milliseconds, or retry_after", prefix)
			}
		}
		endpoint, label, err := resolveRPCURL(provider.URL)
		if err != nil {
			return fmt.Errorf("%s.url: %w", prefix, err)
		}
		if previous, duplicate := endpoints[endpoint]; duplicate {
			return fmt.Errorf("%s.url duplicates the resolved URL of cluster.rpc_providers[%s]", prefix, previous)
		}
		endpoints[endpoint] = name
		provider.URL = endpoint
		providers[name] = provider
		if label != "" {
			labels[endpoint] = label
		}
	}

	if c.RPCTimeoutDuration <= 0 {
		return fmt.Errorf("cluster.rpc_timeout_duration must be greater than zero")
	}
	if c.RPCURLCooldownDuration <= 0 {
		return fmt.Errorf("cluster.rpc_url_cooldown_duration must be greater than zero")
	}

	if c.RPCProviders != nil {
		c.RPCProviders = providers
	}
	if c.RPCURLs != nil {
		c.RPCURLs = resolved
	}
	c.rpcURLLabels = labels

	return nil
}

// OrderedRPCProviders returns providers in ascending priority order.
func (c *Cluster) OrderedRPCProviders() []NamedRPCProvider {
	providers := make([]NamedRPCProvider, 0, len(c.RPCProviders))
	for name, provider := range c.RPCProviders {
		providers = append(providers, NamedRPCProvider{name, provider})
	}
	sort.Slice(providers, func(i, j int) bool {
		a, b := providers[i], providers[j]
		if a.Priority == nil && b.Priority != nil {
			return true
		}
		if b.Priority == nil && a.Priority != nil {
			return false
		}
		if a.Priority == nil {
			return a.Name < b.Name
		}
		if *a.Priority == *b.Priority {
			return a.Name < b.Name
		}
		return *a.Priority < *b.Priority
	})
	return providers
}

// ResolvedRPCURLs returns all endpoints in their configured order.
func (c *Cluster) ResolvedRPCURLs() []string {
	if c.RPCProviders == nil {
		return append([]string(nil), c.RPCURLs...)
	}
	urls := make([]string, 0, len(c.RPCProviders))
	for _, provider := range c.OrderedRPCProviders() {
		urls = append(urls, provider.URL)
	}
	return urls
}

func validHTTPHeaderName(key string) bool {
	if key == "" {
		return false
	}
	// Header names are HTTP tokens, not arbitrary strings accepted by Header.Set.
	for _, ch := range key {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", ch)) {
			return false
		}
	}
	return http.CanonicalHeaderKey(key) != ""
}

// RPCURLLabels returns a copy of the safe labels for file-backed endpoint URLs.
func (c *Cluster) RPCURLLabels() map[string]string {
	labels := maps.Clone(c.rpcURLLabels)
	if labels == nil {
		labels = make(map[string]string)
	}
	return labels
}

func resolveRPCURL(source string) (endpoint, label string, err error) {
	parsed, err := url.Parse(source)
	if err != nil {
		// url.Parse errors can embed the entire input, including credentials.
		return "", "", fmt.Errorf("invalid URL or file URI")
	}
	endpoint = source
	if parsed.Scheme == "file" {
		if !strings.HasPrefix(source, "file://") ||
			(parsed.Host != "" && parsed.Host != "localhost") ||
			parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery ||
			strings.Contains(source, "#") || parsed.Opaque != "" ||
			!filepath.IsAbs(parsed.Path) || strings.ContainsRune(parsed.Path, 0) {
			return "", "", fmt.Errorf("file URI must specify an absolute local path without credentials, query, or fragment")
		}
		endpoint, err = readRPCURLFile(parsed.Path)
		if err != nil {
			return "", "", fmt.Errorf("file %s: %w", source, err)
		}
		label = source
	}
	parsed, err = url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		if label != "" {
			return "", "", fmt.Errorf("file %s: first non-blank, non-comment line must be an HTTP/HTTPS URL with a hostname", label)
		}
		return "", "", fmt.Errorf("endpoint must be an HTTP/HTTPS URL with a hostname")
	}
	return endpoint, label, nil
}

func readRPCURLFile(path string) (string, error) {
	// Check before opening so a FIFO or device does not block startup.
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("cannot stat file")
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("must be a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("cannot open file for reading")
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("cannot read a regular file")
	}

	const maxLineBytes = 64 * 1024
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024), maxLineBytes+2)
	for scanner.Scan() {
		if len(scanner.Bytes()) > maxLineBytes {
			return "", fmt.Errorf("line exceeds 64 KiB")
		}
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			return line, nil
		}
	}
	if scanner.Err() != nil {
		return "", fmt.Errorf("cannot read file or line exceeds 64 KiB")
	}
	return "", fmt.Errorf("no non-blank, non-comment URL line")
}

// SetDefaults sets default values for the cluster configuration
func (c *Cluster) SetDefaults() {
	// if cluster.rpc_urls is empty, set it to the default RPC URLs for the cluster
	if len(c.RPCURLs) == 0 && c.RPCProviders == nil && !c.rpcProvidersPresent {
		switch c.Name {
		case solanagorpc.MainNetBeta.Name:
			c.RPCURLs = []string{solanagorpc.MainNetBeta.RPC}
		case solanagorpc.TestNet.Name:
			c.RPCURLs = []string{solanagorpc.TestNet.RPC}
		case solanagorpc.DevNet.Name:
			c.RPCURLs = []string{solanagorpc.DevNet.RPC}
		}
	}
	if c.RPCTimeoutDuration == 0 {
		c.RPCTimeoutDuration = 5 * time.Second
	}
	if c.RPCURLCooldownDuration == 0 {
		c.RPCURLCooldownDuration = 60 * time.Second
	}
}
