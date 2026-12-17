package web3

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

const (
	// rpcCallTimeout bounds each attempt of a JSON-RPC call.
	rpcCallTimeout = 5 * time.Second
	// rpcRetryBackoff is the pause before the single retry of a read-only call.
	rpcRetryBackoff = 200 * time.Millisecond
	// loginRPCBudget bounds all RPC work done to verify one login signature,
	// retries included.
	loginRPCBudget = 11 * time.Second

	// rpcIdleConnTimeout closes pooled connections well before an AWS NAT gateway
	// forgets an idle flow (350s).
	rpcIdleConnTimeout = 90 * time.Second
	// rpcMaxIdleConnsPerHost keeps enough warm connections for concurrent logins.
	rpcMaxIdleConnsPerHost = 8
)

// rpcEndpoint is the configured RPC URL split into the part that is safe to log
// (scheme and host) and the full URL, whose path, query or user info may carry an
// API key.
type rpcEndpoint struct {
	public *url.URL
	secret *url.URL
}

func parseRPCEndpoint(raw string) (rpcEndpoint, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		// The url.Parse error quotes the input, so it is not wrapped here.
		return rpcEndpoint{}, errors.New("web3: rpcUrl is not an absolute URL")
	}
	return rpcEndpoint{
		public: &url.URL{Scheme: u.Scheme, Host: u.Host},
		secret: u,
	}, nil
}

// String returns scheme://host only.
func (e rpcEndpoint) String() string {
	return e.public.String()
}

// redact removes every secret part of the endpoint from s.
func (e rpcEndpoint) redact(s string) string {
	secrets := []string{e.secret.String()}
	if p := e.secret.EscapedPath(); len(p) > 1 {
		secrets = append(secrets, p, e.secret.Path)
	}
	if e.secret.RawQuery != "" {
		secrets = append(secrets, e.secret.RawQuery)
	}
	if e.secret.User != nil {
		secrets = append(secrets, e.secret.User.String())
	}
	for _, sec := range secrets {
		if len(sec) > 1 {
			s = strings.ReplaceAll(s, sec, "REDACTED")
		}
	}
	return s
}

// newRPCTransport returns an HTTP/1.1-only transport for the RPC endpoint.
//
// HTTP/1.1 on purpose: over HTTP/2 every request shares one connection, so a
// retry after a timeout would land on the same stalled connection, and HTTP/2
// pings cannot detect a dead connection inside the per-call budget. With
// HTTP/1.1 a request whose context ends has its connection closed, so the retry
// dials or reuses a different one. Idle connections are dropped well before a
// NAT gateway or the provider can kill them silently.
func newRPCTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	// Protocols alone isn't enough: the clone keeps ForceAttemptHTTP2, so TLS still
	// offers "h2" in ALPN, Cloudflare (rpc.dimo.org) picks it, and the HTTP/1.1
	// transport then reads HTTP/2 frames ("malformed HTTP response"). Offer only
	// http/1.1 in the handshake.
	t.ForceAttemptHTTP2 = false
	t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{}
	}
	t.TLSClientConfig.NextProtos = []string{"http/1.1"}
	t.IdleConnTimeout = rpcIdleConnTimeout
	t.MaxIdleConnsPerHost = rpcMaxIdleConnsPerHost
	return t
}

// secretURLTransport adds the secret parts of the RPC URL (path, query, user
// info) to requests for the configured scheme and host. The HTTP client itself
// only knows scheme://host, so the *url.Error values it returns, and every error
// built on them, never carry the API key.
type secretURLTransport struct {
	base   http.RoundTripper
	secret *url.URL
}

func (t *secretURLTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.secret.Scheme || req.URL.Host != t.secret.Host {
		return t.base.RoundTrip(req)
	}
	r := req.Clone(req.Context())
	r.URL.Path = t.secret.Path
	r.URL.RawPath = t.secret.RawPath
	r.URL.RawQuery = t.secret.RawQuery
	if u := t.secret.User; u != nil && r.Header.Get("Authorization") == "" {
		password, _ := u.Password()
		r.SetBasicAuth(u.Username(), password)
	}
	return t.base.RoundTrip(r)
}

// dialRPC connects to the configured JSON-RPC endpoint. HTTP(S) endpoints use a
// dedicated transport and only ever expose scheme://host in errors. Every call
// made through the returned backend is time-bounded, and read-only calls are
// retried once on timeouts and connection errors.
func dialRPC(rawURL string) (bind.ContractBackend, error) {
	ep, err := parseRPCEndpoint(rawURL)
	if err != nil {
		return nil, err
	}

	dialURL := rawURL
	var opts []rpc.ClientOption
	if ep.secret.Scheme == "http" || ep.secret.Scheme == "https" {
		dialURL = ep.public.String()
		opts = append(opts, rpc.WithHTTPClient(&http.Client{
			Transport: &secretURLTransport{base: newRPCTransport(), secret: ep.secret},
		}))
	}

	ctx, cancel := context.WithTimeout(context.Background(), rpcCallTimeout)
	defer cancel()
	c, err := rpc.DialOptions(ctx, dialURL, opts...)
	if err != nil {
		return nil, fmt.Errorf("web3: dial ethereum rpc %s: %s", ep, ep.redact(err.Error()))
	}

	return &rpcBackend{
		ContractBackend: ethclient.NewClient(c),
		endpoint:        ep,
		callTimeout:     rpcCallTimeout,
		retryBackoff:    rpcRetryBackoff,
	}, nil
}

// rpcBackend wraps a ContractBackend: each call gets its own timeout, read-only
// calls are retried once on timeouts and connection errors, writes are never
// retried, and errors name the endpoint by scheme and host only.
type rpcBackend struct {
	bind.ContractBackend
	endpoint     rpcEndpoint
	callTimeout  time.Duration
	retryBackoff time.Duration
}

// rpcError is an RPC failure whose message has the endpoint's secrets removed.
// It unwraps to the underlying error so callers can still match it.
type rpcError struct {
	msg string
	err error
}

func (e *rpcError) Error() string { return e.msg }
func (e *rpcError) Unwrap() error { return e.err }

func (b *rpcBackend) wrapErr(method string, err error) error {
	return &rpcError{
		msg: fmt.Sprintf("ethereum rpc %s to %s: %s", method, b.endpoint, b.endpoint.redact(err.Error())),
		err: err,
	}
}

func rpcCall[T any](ctx context.Context, b *rpcBackend, method string, readOnly bool, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	attempts := 1
	if readOnly {
		attempts = 2
	}

	var err error
	for i := range attempts {
		if i > 0 {
			timer := time.NewTimer(b.retryBackoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return zero, b.wrapErr(method, err)
			case <-timer.C:
			}
		}

		callCtx, cancel := context.WithTimeout(ctx, b.callTimeout)
		var v T
		v, err = fn(callCtx)
		cancel()
		if err == nil {
			return v, nil
		}
		if ctx.Err() != nil || !isRetryableRPCError(err) {
			break
		}
	}
	return zero, b.wrapErr(method, err)
}

// isRetryableRPCError reports whether err is a timeout or a connection failure,
// as opposed to an answer from the node (a JSON-RPC error such as a revert, or an
// HTTP error status).
func isRetryableRPCError(err error) bool {
	var jsonRPCErr rpc.Error
	if errors.As(err, &jsonRPCErr) {
		return false
	}
	var httpErr rpc.HTTPError
	if errors.As(err, &httpErr) {
		return false
	}

	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	// *url.Error (every failure of http.Client.Do) and *net.OpError are net.Errors.
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"connection reset", "broken pipe", "server closed idle connection"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// Read-only calls: retried once on timeouts and connection errors.

func (b *rpcBackend) CodeAt(ctx context.Context, contract common.Address, blockNumber *big.Int) ([]byte, error) {
	return rpcCall(ctx, b, "eth_getCode", true, func(ctx context.Context) ([]byte, error) {
		return b.ContractBackend.CodeAt(ctx, contract, blockNumber)
	})
}

func (b *rpcBackend) CallContract(ctx context.Context, call ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return rpcCall(ctx, b, "eth_call", true, func(ctx context.Context) ([]byte, error) {
		return b.ContractBackend.CallContract(ctx, call, blockNumber)
	})
}

func (b *rpcBackend) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	return rpcCall(ctx, b, "eth_getBlockByNumber", true, func(ctx context.Context) (*types.Header, error) {
		return b.ContractBackend.HeaderByNumber(ctx, number)
	})
}

func (b *rpcBackend) PendingCodeAt(ctx context.Context, account common.Address) ([]byte, error) {
	return rpcCall(ctx, b, "eth_getCode", true, func(ctx context.Context) ([]byte, error) {
		return b.ContractBackend.PendingCodeAt(ctx, account)
	})
}

func (b *rpcBackend) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	return rpcCall(ctx, b, "eth_getTransactionCount", true, func(ctx context.Context) (uint64, error) {
		return b.ContractBackend.PendingNonceAt(ctx, account)
	})
}

func (b *rpcBackend) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	return rpcCall(ctx, b, "eth_gasPrice", true, b.ContractBackend.SuggestGasPrice)
}

func (b *rpcBackend) SuggestGasTipCap(ctx context.Context) (*big.Int, error) {
	return rpcCall(ctx, b, "eth_maxPriorityFeePerGas", true, b.ContractBackend.SuggestGasTipCap)
}

func (b *rpcBackend) EstimateGas(ctx context.Context, call ethereum.CallMsg) (uint64, error) {
	return rpcCall(ctx, b, "eth_estimateGas", true, func(ctx context.Context) (uint64, error) {
		return b.ContractBackend.EstimateGas(ctx, call)
	})
}

func (b *rpcBackend) FilterLogs(ctx context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	return rpcCall(ctx, b, "eth_getLogs", true, func(ctx context.Context) ([]types.Log, error) {
		return b.ContractBackend.FilterLogs(ctx, query)
	})
}

// Writes: time-bounded, never retried.

func (b *rpcBackend) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	_, err := rpcCall(ctx, b, "eth_sendRawTransaction", false, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, b.ContractBackend.SendTransaction(ctx, tx)
	})
	return err
}

// SubscribeFilterLogs is a long-lived subscription, not used during login; the
// embedded backend's method is used unchanged.
