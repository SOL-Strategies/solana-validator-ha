package rpc

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	solanarpc "github.com/solana-foundation/solana-go/v2/rpc"
	"github.com/solana-foundation/solana-go/v2/rpc/jsonrpc"
)

// Provider is a resolved, priority-ordered cluster RPC endpoint.
// Label is the safe source URI for a file-backed URL, when applicable.
type Provider struct {
	Name             string
	URL              string
	Label            string
	CooldownDuration time.Duration
	HeaderKey        string
	ParseValueAs     string
}

// EndpointsCoolingError means no request was sent because every endpoint was cooling.
type EndpointsCoolingError struct{ RetryAt time.Time }

func (e *EndpointsCoolingError) Error() string {
	return fmt.Sprintf("all RPC endpoints are cooling down; earliest retry at %s", e.RetryAt.UTC().Format(time.RFC3339Nano))
}

type providerHTTPError struct {
	status  int
	headers http.Header
}

func (e *providerHTTPError) Error() string { return fmt.Sprintf("RPC HTTP status %d", e.status) }

// providerHTTPClient preserves HTTP failures before JSON-RPC decoding can discard
// their status. Providers inspect all non-200 responses; legacy cluster URLs only
// intercept their existing 403/429/503 triggers. Metadata is request-specific.
type providerHTTPClient struct {
	client   *http.Client
	provider bool
}

func (c providerHTTPClient) Do(req *http.Request) (*http.Response, error) {
	response, err := c.client.Do(req)
	if err != nil {
		return response, err
	}
	status := response.StatusCode
	if status == http.StatusOK || !c.provider && status != 403 && status != 429 && status != 503 {
		return response, nil
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if !c.provider {
		return nil, jsonrpc.NewHTTPError(status, fmt.Errorf("RPC HTTP status %d", status))
	}
	return nil, &providerHTTPError{status: status, headers: response.Header.Clone()}
}
func (c providerHTTPClient) CloseIdleConnections() { c.client.CloseIdleConnections() }

// NewProviderClient creates a client whose providers are already sorted by priority.
func NewProviderClient(logPrefix string, providers []Provider) *Client {
	c := NewClient(logPrefix)
	c.strictCooldown = true
	c.providers = make(map[string]Provider, len(providers))
	c.urlLabels = make(map[string]string)
	for _, provider := range providers {
		c.urls = append(c.urls, provider.Name)
		c.providers[provider.Name] = provider
		if provider.Label != "" {
			c.urlLabels[provider.Name] = provider.Label
		}
		c.clients[provider.Name] = newClusterRPCClient(provider.URL, true)
	}
	return c
}

// WithStrictCooldown prevents requests to cooling endpoints, including a single endpoint.
// Cluster clients enable this; local-validator clients retain their existing retry behavior.
func (c *Client) WithStrictCooldown() *Client {
	if !c.strictCooldown && c.providers == nil {
		for _, endpoint := range c.urls {
			c.clients[endpoint] = newClusterRPCClient(endpoint, false)
		}
	}
	c.strictCooldown = true
	return c
}

func newClusterRPCClient(endpoint string, provider bool) *solanarpc.Client {
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	if provider {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return solanarpc.NewWithCustomRPCClient(jsonrpc.NewClientWithOpts(endpoint, &jsonrpc.RPCClientOpts{
		HTTPClient: providerHTTPClient{client: client, provider: provider},
	}))
}

func (c *Client) fallbackCooldown(key string) time.Duration {
	if provider, ok := c.providers[key]; ok && provider.CooldownDuration > 0 {
		return provider.CooldownDuration
	}
	return c.urlCooldown
}

func (c *Client) responseCooldown(key string, response *providerHTTPError) (time.Duration, string) {
	fallback := c.fallbackCooldown(key)
	source := "global"
	provider := c.providers[key]
	if provider.CooldownDuration > 0 {
		source = "provider"
	}
	if provider.HeaderKey == "" {
		return fallback, source
	}
	values := response.headers.Values(provider.HeaderKey)
	if len(values) == 0 {
		c.logger.Warn("RPC cooldown header missing; using fallback", "provider", key, "url", c.urlLabel(key), "header", provider.HeaderKey, "status", response.status)
		return fallback, source
	}
	var delay time.Duration
	var err error
	if len(values) != 1 {
		err = errors.New("multiple header values")
	} else {
		delay, err = parseCooldown(values[0], provider.ParseValueAs, c.now())
	}
	if err != nil {
		// Never log the raw response header: servers can echo endpoint credentials.
		c.logger.Error("RPC cooldown header invalid; using fallback", "provider", key, "url", c.urlLabel(key), "header", provider.HeaderKey, "parser", provider.ParseValueAs, "status", response.status)
		return fallback, source
	}
	return delay, "header"
}

func parseCooldown(value, parser string, now time.Time) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if parser == "retry_after" {
		if value != "" && strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
			seconds, err := strconv.ParseUint(value, 10, 64)
			if err != nil || seconds > uint64(math.MaxInt64/int64(time.Second)) {
				return 0, errors.New("invalid retry delay")
			}
			return time.Duration(seconds) * time.Second, nil
		}
		date, err := http.ParseTime(value)
		if err != nil {
			return 0, errors.New("invalid HTTP retry date")
		}
		if !date.After(now) {
			return 0, nil
		}
		delay := date.Sub(now)
		if !now.Add(delay).Equal(date) {
			return 0, errors.New("retry date overflows duration")
		}
		return delay, nil
	}
	unit := time.Second
	switch parser {
	case "seconds":
	case "milliseconds", "miliseconds":
		unit = time.Millisecond
	default:
		return 0, errors.New("unsupported cooldown parser")
	}
	// Accept decimal numbers only, without exponent notation, signs, or unit suffixes.
	if value == "" || strings.Count(value, ".") > 1 || strings.IndexFunc(value, func(r rune) bool { return (r < '0' || r > '9') && r != '.' }) != -1 {
		return 0, errors.New("invalid numeric cooldown")
	}
	number, err := strconv.ParseFloat(value, 64)
	nanos := number * float64(unit)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || nanos >= float64(math.MaxInt64) {
		return 0, errors.New("cooldown overflows duration")
	}
	return time.Duration(math.Ceil(nanos)), nil
}
