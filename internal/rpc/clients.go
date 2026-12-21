package rpc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/sol-strategies/solana-validator-ha/internal/logging"
	"github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/rpc"
	"github.com/solana-foundation/solana-go/v2/rpc/jsonrpc"
)

// defaultTimeout is the default per-call RPC timeout.
const defaultTimeout = 5 * time.Second

// defaultURLCooldown is the default duration a URL that returned a permanent HTTP error
// (403/429/503) or failed at the transport level (timeout, refused connection, DNS failure) is
// deprioritised before being retried again.
const defaultURLCooldown = 60 * time.Second

// Client represents an RPC client that can handle multiple URLs
type Client struct {
	strictCooldown bool
	providers      map[string]Provider
	now            func() time.Time
	// urls contains endpoint identifiers: URLs in legacy mode, names in provider mode.
	urls []string
	// urlLabels substitutes safe source URIs in diagnostics for secret endpoints.
	urlLabels map[string]string
	// clients is keyed by endpoint identifier.
	clients map[string]*rpc.Client
	// lastSuccessfulURL tracks the last URL that succeeded to avoid it for throttling protection
	lastSuccessfulURL string
	// Success diagnostics are enabled only on the shared cluster client.
	logEndpointSuccess bool
	lastLoggedEndpoint string
	// urlCooldowns tracks when rate-limited / access-forbidden / unreachable URLs may be retried again
	urlCooldowns map[string]time.Time
	timeout      time.Duration
	urlCooldown  time.Duration
	logger       *log.Logger
}

// NewClient creates a new RPC client with one or more URLs
func NewClient(logPrefix string, urls ...string) *Client {
	clients := make(map[string]*rpc.Client)
	for _, url := range urls {
		clients[url] = rpc.New(url)
	}
	return &Client{
		now:               time.Now,
		logger:            logging.New(logPrefix, "rpc_client"),
		urls:              urls,
		clients:           clients,
		lastSuccessfulURL: "",
		urlCooldowns:      make(map[string]time.Time),
		timeout:           defaultTimeout,
		urlCooldown:       defaultURLCooldown,
	}
}

// WithURLLabels sets safe diagnostic labels for secret endpoints, copying the map.
// Errors from labelled endpoints expose only a category, never server/transport text.
func (c *Client) WithURLLabels(labels map[string]string) *Client {
	c.urlLabels = maps.Clone(labels)
	return c
}

// WithEndpointLogging reports the first successful endpoint and provider changes.
// Legacy URL arrays report only the first success because they rotate normally.
func (c *Client) WithEndpointLogging() *Client {
	c.logEndpointSuccess = true
	return c
}

func (c *Client) logSuccessfulEndpoint(endpoint, method string) {
	if !c.logEndpointSuccess || endpoint == c.lastLoggedEndpoint ||
		(c.providers == nil && c.lastLoggedEndpoint != "") {
		return
	}
	message := "RPC endpoint selected"
	fields := []any{"method", method, "rpc_url", c.urlLabel(endpoint)}
	if c.providers != nil {
		message = "RPC provider selected"
		fields = append(fields, "provider", endpoint)
		if c.lastLoggedEndpoint != "" {
			message = "RPC provider changed"
			fields = append(fields, "previous_provider", c.lastLoggedEndpoint,
				"previous_rpc_url", c.urlLabel(c.lastLoggedEndpoint))
		}
	}
	c.logger.Info(message, fields...)
	c.lastLoggedEndpoint = endpoint
}

func (c *Client) urlLabel(endpoint string) string {
	if label, ok := c.urlLabels[endpoint]; ok {
		return label
	}
	if provider, ok := c.providers[endpoint]; ok {
		return provider.URL
	}
	return endpoint
}

func (c *Client) diagnosticError(endpoint string, err error) error {
	if _, protected := c.urlLabels[endpoint]; !protected {
		return err
	}
	var netErr net.Error
	var rpcErr *jsonrpc.RPCError
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.As(err, &netErr) && netErr.Timeout():
		return fmt.Errorf("RPC timeout")
	case isTransportError(err):
		return fmt.Errorf("RPC transport failure")
	case errors.As(err, &rpcErr) && rpcErr.Code == methodNotFoundCode:
		return ErrMethodNotFound
	default:
		return fmt.Errorf("RPC failure")
	}
}

// WithTimeout sets the per-call RPC timeout and returns the client for chaining.
func (c *Client) WithTimeout(d time.Duration) *Client {
	c.timeout = d
	return c
}

// WithCooldown sets how long a throttled/forbidden URL is deprioritised and returns the client for chaining.
func (c *Client) WithCooldown(d time.Duration) *Client {
	c.urlCooldown = d
	return c
}

// withTimeout executes a function with the client's timeout
func (c *Client) withTimeout(ctx context.Context, fn func(context.Context) error) error {
	timeoutCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return fn(timeoutCtx)
}

// rpcOperation represents a generic RPC operation
type rpcOperation[T any] struct {
	name    string
	execute func(*rpc.Client, context.Context) (T, error)
}

// getURLsToTry returns endpoint identifiers. Strict cluster clients exclude cooling
// endpoints; providers retain priority order. Other clients use the legacy order:
//
//  1. Active URLs (not lastSuccessfulURL, not in cooldown) — tried first to spread load
//  2. lastSuccessfulURL (if not in cooldown) — known-good, used as fallback
//  3. Cooling-down URLs (403/429/503, timeouts, connection errors) — tried last, after all healthy options are exhausted
func (c *Client) getURLsToTry() []string {
	if c.strictCooldown {
		active := make([]string, 0, len(c.urls))
		last := ""
		for _, key := range c.urls {
			if c.urlCooldowns[key].After(c.now()) {
				continue
			}
			if c.providers == nil && key == c.lastSuccessfulURL {
				last = key
			} else {
				active = append(active, key)
			}
		}
		if last != "" {
			active = append(active, last)
		}
		return active
	}
	if len(c.urls) <= 1 {
		return c.urls
	}

	now := c.now()
	activeURLs := make([]string, 0, len(c.urls))
	coolingURLs := make([]string, 0)
	lastSuccessfulInCooldown := false

	for _, url := range c.urls {
		inCooldown := c.urlCooldowns[url].After(now)
		if url == c.lastSuccessfulURL {
			lastSuccessfulInCooldown = inCooldown
			continue // placed explicitly below
		}
		if inCooldown {
			coolingURLs = append(coolingURLs, url)
		} else {
			activeURLs = append(activeURLs, url)
		}
	}

	result := activeURLs
	if c.lastSuccessfulURL != "" {
		if lastSuccessfulInCooldown {
			coolingURLs = append(coolingURLs, c.lastSuccessfulURL)
		} else {
			result = append(result, c.lastSuccessfulURL)
		}
	}
	return append(result, coolingURLs...)
}

// coolDown deprioritises url for the client's cooldown and warns once per cooldown window.
func (c *Client) coolDown(url, method, msg string, err error) {
	var fields []any
	var httpErr *jsonrpc.HTTPError
	var rpcErr *jsonrpc.RPCError
	switch {
	case errors.As(err, &httpErr):
		fields = append(fields, "http_status", httpErr.Code)
	case errors.As(err, &rpcErr):
		fields = append(fields, "rpc_code", rpcErr.Code)
	}
	c.coolDownFor(url, method, msg, c.fallbackCooldown(url), "fallback", fields...)
}

func (c *Client) coolDownFor(url, method, msg string, duration time.Duration, source string, details ...any) {
	now := c.now()
	alreadyCooling := c.urlCooldowns[url].After(now)
	expiresAt := now.Add(duration)
	c.urlCooldowns[url] = expiresAt
	if !alreadyCooling {
		fields := []any{
			"method", method, "url", c.urlLabel(url),
			"cooldown", duration, "cooldown_source", source,
			"cooldown_expires_at", expiresAt.UTC().Format(time.RFC3339Nano),
			"retry_in", duration.String(),
		}
		if c.providers != nil {
			fields = append(fields, "provider", url)
		}
		c.logger.Warn(msg, append(fields, details...)...)
	}
}

// executeWithRetry executes an RPC method, trying URLs in throttling-optimized order
func executeWithRetry[T any](c *Client, ctx context.Context, op rpcOperation[T]) (T, error) {
	attemptedURLs := []string{}
	callErrors := []error{}
	diagnosticErrors := []error{}

	// No eligible endpoints is an RPC failure, never an empty successful result.
	urls := c.getURLsToTry()
	if len(urls) == 0 && len(c.urls) > 0 {
		var earliest time.Time
		for _, key := range c.urls {
			until := c.urlCooldowns[key]
			if earliest.IsZero() || until.Before(earliest) {
				earliest = until
			}
		}
		var zero T
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return zero, &EndpointsCoolingError{RetryAt: earliest}
	}
	for _, url := range urls {
		client, exists := c.clients[url]
		if !exists {
			continue
		}

		attemptedURLs = append(attemptedURLs, c.urlLabel(url))

		var result T
		err := c.withTimeout(ctx, func(timeoutCtx context.Context) error {
			var err error
			result, err = op.execute(client, timeoutCtx)
			return err
		})

		if err != nil {
			// A caller-side cancellation or deadline says nothing about the endpoint.
			if ctx.Err() == nil {
				var response *providerHTTPError
				switch {
				case errors.As(err, &response):
					duration, source := c.responseCooldown(url, response)
					c.coolDownFor(url, op.name, "RPC provider returned non-200 response, cooling down", duration, source, "http_status", response.status)
				case isPermanentHTTPError(err):
					c.coolDown(url, op.name, "RPC endpoint rate-limited or access forbidden, cooling down", err)
				case isTransportError(err):
					c.coolDown(url, op.name, "RPC endpoint unreachable or timed out, cooling down", err)
				}
			}
			safeErr := c.diagnosticError(url, err)
			c.logger.Debug("method call failed", "method", op.name, "error", safeErr, "rpc_url", c.urlLabel(url))
			callErrors = append(callErrors, err)
			diagnosticErrors = append(diagnosticErrors, safeErr)
			continue
		}

		// Success! Update the last successful URL
		c.logSuccessfulEndpoint(url, op.name)
		c.lastSuccessfulURL = url
		return result, nil
	}

	var zero T
	if len(callErrors) > 0 && allMethodNotFound(callErrors) {
		return zero, fmt.Errorf("%s on %v: %w", op.name, attemptedURLs, ErrMethodNotFound)
	}
	return zero, fmt.Errorf("method call failed on all RPC endpoints method: %s, attempted_urls: %v, errors: %v", op.name, attemptedURLs, diagnosticErrors)
}

// GetVoteAccounts gets the vote accounts from the first working RPC client

func (c *Client) GetVoteAccounts(ctx context.Context, opts *rpc.GetVoteAccountsOpts) (*rpc.GetVoteAccountsResult, error) {
	return executeWithRetry(c, ctx, rpcOperation[*rpc.GetVoteAccountsResult]{
		name: "GetVoteAccounts",
		execute: func(client *rpc.Client, ctx context.Context) (*rpc.GetVoteAccountsResult, error) {
			return client.GetVoteAccounts(ctx, opts)
		},
	})
}

// GetSlot gets the current slot from the first working RPC client
func (c *Client) GetSlot(ctx context.Context) (uint64, error) {
	return executeWithRetry(c, ctx, rpcOperation[uint64]{
		name: "GetSlot",
		execute: func(client *rpc.Client, ctx context.Context) (uint64, error) {
			return client.GetSlot(ctx, rpc.CommitmentProcessed)
		},
	})
}

// GetClusterNodes tries each RPC client in order and returns the first successful response
func (c *Client) GetClusterNodes(ctx context.Context) ([]*rpc.GetClusterNodesResult, error) {
	return executeWithRetry(c, ctx, rpcOperation[[]*rpc.GetClusterNodesResult]{
		name: "GetClusterNodes",
		execute: func(client *rpc.Client, ctx context.Context) ([]*rpc.GetClusterNodesResult, error) {
			return client.GetClusterNodes(ctx)
		},
	})
}

// GetIdentity gets the identity from the first working RPC client
func (c *Client) GetIdentity(ctx context.Context) (*rpc.GetIdentityResult, error) {
	return executeWithRetry(c, ctx, rpcOperation[*rpc.GetIdentityResult]{
		name: "GetIdentity",
		execute: func(client *rpc.Client, ctx context.Context) (*rpc.GetIdentityResult, error) {
			return client.GetIdentity(ctx)
		},
	})
}

// GetHealth gets the health from the first working RPC client
func (c *Client) GetHealth(ctx context.Context) (string, error) {
	result, err := executeWithRetry(c, ctx, rpcOperation[string]{
		name: "GetHealth",
		execute: func(client *rpc.Client, ctx context.Context) (string, error) {
			return client.GetHealth(ctx)
		},
	})

	if err != nil {
		// Return just the error message, not the full error
		return "", errors.New(extractErrorMessage(err))
	}

	return result, nil
}

// GetSlotWithCommitment gets the slot at the given commitment from the first working RPC client.
func (c *Client) GetSlotWithCommitment(ctx context.Context, commitment rpc.CommitmentType) (uint64, error) {
	return executeWithRetry(c, ctx, rpcOperation[uint64]{
		name: "GetSlotWithCommitment",
		execute: func(client *rpc.Client, ctx context.Context) (uint64, error) {
			return client.GetSlot(ctx, commitment)
		},
	})
}

// VoteLag is a vote account's last vote together with the processed slot, both read from the
// same RPC node so the difference between them is meaningful.
type VoteLag struct {
	// Found is false when the node returned no vote account for the requested pubkey.
	Found          bool
	LastVote       uint64
	ActivatedStake uint64
	ProcessedSlot  uint64
}

// Slots returns how many slots the last vote is behind the processed slot.
func (v VoteLag) Slots() uint64 {
	if v.LastVote >= v.ProcessedSlot {
		return 0
	}
	return v.ProcessedSlot - v.LastVote
}

// GetVoteLag reads a vote account and the processed slot from one RPC node. Unstaked and
// delinquent accounts are included, so Found is false only when the node knows no such account.
func (c *Client) GetVoteLag(ctx context.Context, votePubkey solana.PublicKey) (VoteLag, error) {
	return executeWithRetry(c, ctx, rpcOperation[VoteLag]{
		name: "GetVoteLag",
		execute: func(client *rpc.Client, ctx context.Context) (VoteLag, error) {
			keepUnstakedDelinquents := true
			accounts, err := client.GetVoteAccounts(ctx, &rpc.GetVoteAccountsOpts{
				Commitment:              rpc.CommitmentProcessed,
				VotePubkey:              &votePubkey,
				KeepUnstakedDelinquents: &keepUnstakedDelinquents,
			})
			if err != nil {
				return VoteLag{}, err
			}
			// Read the slot after the vote accounts so it is never older than the bank lastVote came from.
			processedSlot, err := client.GetSlot(ctx, rpc.CommitmentProcessed)
			if err != nil {
				return VoteLag{}, err
			}
			lag := VoteLag{ProcessedSlot: processedSlot}
			for _, account := range slices.Concat(accounts.Current, accounts.Delinquent) {
				if account.VotePubkey.Equals(votePubkey) {
					lag.Found = true
					lag.LastVote = account.LastVote
					lag.ActivatedStake = account.ActivatedStake
					break
				}
			}
			return lag, nil
		},
	})
}

// BLSPubkey is a compressed BLS public key, as stored in a vote account.
type BLSPubkey [48]byte

// The BLS pubkey's place in a vote account, from Agave's VoteStateV4 layout: a u32 version, four
// pubkeys, two u16 commissions and a u64, then an Option<[u8; 48]>.
const (
	voteStateVersionV4    = 3
	blsPubkeyOptionOffset = 4 + 4*32 + 2 + 2 + 8
	blsPubkeySliceLength  = blsPubkeyOptionOffset + 1 + len(BLSPubkey{})
	// maxMultipleAccounts is the most accounts getMultipleAccounts accepts in one call.
	maxMultipleAccounts = 100
)

// GetVoteAccountBLSPubkeys returns the BLS pubkeys of the given vote accounts. Only the bytes up
// to the key are fetched. Accounts that are missing, use an older vote state version or have no
// BLS pubkey are left out of the result.
func (c *Client) GetVoteAccountBLSPubkeys(ctx context.Context, votePubkeys []solana.PublicKey) (map[solana.PublicKey]BLSPubkey, error) {
	offset, length := uint64(0), uint64(blsPubkeySliceLength)
	opts := &rpc.GetMultipleAccountsOpts{
		Encoding:   solana.EncodingBase64,
		Commitment: rpc.CommitmentProcessed,
		DataSlice:  &rpc.DataSlice{Offset: &offset, Length: &length},
	}
	keys := make(map[solana.PublicKey]BLSPubkey, len(votePubkeys))
	for batch := range slices.Chunk(votePubkeys, maxMultipleAccounts) {
		accounts, err := executeWithRetry(c, ctx, rpcOperation[[]*rpc.Account]{
			name: "GetMultipleAccounts",
			execute: func(client *rpc.Client, ctx context.Context) ([]*rpc.Account, error) {
				result, err := client.GetMultipleAccountsWithOpts(ctx, batch, opts)
				if err != nil {
					return nil, err
				}
				if len(result.Value) != len(batch) {
					return nil, fmt.Errorf("getMultipleAccounts returned %d accounts for %d pubkeys", len(result.Value), len(batch))
				}
				return result.Value, nil
			},
		})
		if err != nil {
			return nil, err
		}
		for i, account := range accounts {
			if account == nil {
				continue
			}
			if key, ok := decodeVoteBLSPubkey(account.Data.GetBinary()); ok {
				keys[batch[i]] = key
			}
		}
	}
	return keys, nil
}

// decodeVoteBLSPubkey reads the BLS pubkey from the start of a vote account's data. ok is false
// unless the data is a VoteStateV4 with the key set.
func decodeVoteBLSPubkey(data []byte) (key BLSPubkey, ok bool) {
	if len(data) < blsPubkeySliceLength || binary.LittleEndian.Uint32(data) != voteStateVersionV4 || data[blsPubkeyOptionOffset] != 1 {
		return BLSPubkey{}, false
	}
	copy(key[:], data[blsPubkeyOptionOffset+1:])
	return key, true
}

// ErrMethodNotFound is wrapped by errors from methods that no configured endpoint implements.
var ErrMethodNotFound = errors.New("RPC method not implemented by any endpoint")

// methodNotFoundCode is the JSON-RPC 2.0 error code for an unknown method.
const methodNotFoundCode = -32601

// allMethodNotFound reports whether every error is a JSON-RPC "method not found" response.
func allMethodNotFound(errs []error) bool {
	for _, err := range errs {
		var rpcErr *jsonrpc.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != methodNotFoundCode {
			return false
		}
	}
	return true
}

// isPermanentHTTPError returns true when the error signals that the endpoint actively
// refused the request (403 Forbidden, 429 Too Many Requests, 503 Service Unavailable).
// These are distinct from transient network errors: they won't resolve by immediately
// retrying the same URL, so the caller should impose a cooldown before trying it again.
//
// The library surfaces two concrete error types for this:
//   - *jsonrpc.RPCError  — server responded with a JSON-RPC error body (Code is the RPC code)
//   - *jsonrpc.HTTPError — server returned a non-JSON 4xx/5xx (Code is the HTTP status)
func isPermanentHTTPError(err error) bool {
	var rpcErr *jsonrpc.RPCError
	if errors.As(err, &rpcErr) {
		return rpcErr.Code == 403 || rpcErr.Code == 429 || rpcErr.Code == 503
	}
	var httpErr *jsonrpc.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Code == 403 || httpErr.Code == 429 || httpErr.Code == 503
	}
	return false
}

// isTransportError returns true when the endpoint could not be reached or did not answer in
// time (timeout, refused/reset connection, DNS failure, truncated response) as opposed to
// answering with an error. Without a cooldown such an endpoint is retried first on every call
// and costs a full timeout each time.
func isTransportError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

// extractErrorMessage extracts just the message from an RPC error
func extractErrorMessage(err error) string {
	if err == nil {
		return ""
	}

	// First, try to use reflection to find the Message field directly
	// This works if the error is an RPCError or directly contains it
	v := reflect.ValueOf(err)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}

	if v.Kind() == reflect.Struct {
		messageField := v.FieldByName("Message")
		if messageField.IsValid() && messageField.Kind() == reflect.String {
			message := messageField.String()
			if message != "" {
				return message
			}
		}
	}

	// If reflection didn't work, the error might be wrapped by fmt.Errorf
	// Parse the error string to extract the message from RPCError formatted by spew
	// Format: Message: (string) (len=17) "Node is unhealthy",
	errStr := err.Error()

	// Look for "Message:" followed by a quoted string
	msgIdx := strings.Index(errStr, "Message:")
	if msgIdx != -1 {
		// Find the quoted string after "Message:"
		// Skip past "Message:" and any type information like "(string) (len=17)"
		afterMsg := errStr[msgIdx+len("Message:"):]
		// Find the first quote
		quoteStart := strings.Index(afterMsg, `"`)
		if quoteStart != -1 {
			// Find the closing quote
			quoteEnd := strings.Index(afterMsg[quoteStart+1:], `"`)
			if quoteEnd != -1 {
				return afterMsg[quoteStart+1 : quoteStart+1+quoteEnd]
			}
		}
	}

	// Fall back to error string if we can't extract the message
	return errStr
}
