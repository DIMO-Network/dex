package web3

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

const (
	testRPCKey   = "s3cr3t-path-key"
	testRPCQuery = "apikey=s3cr3t-query-key"
	// ABI-encoded bytes4 0x1626ba7e, the ERC-1271 magic value.
	testMagicResult = "0x1626ba7e00000000000000000000000000000000000000000000000000000000"
)

// writeRPCResult answers a single JSON-RPC request with result.
func writeRPCResult(t *testing.T, w http.ResponseWriter, body []byte, result string) {
	t.Helper()
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	require.NoError(t, json.Unmarshal(body, &req))
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":"`+result+`"}`)
}

// dropConnection closes the TCP connection without an HTTP response.
func dropConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := w.(http.Hijacker).Hijack()
	require.NoError(t, err)
	conn.Close()
}

// newTestBackend dials srv with the key in the path and query, and shortens the
// timeouts so the tests run fast.
func newTestBackend(t *testing.T, srv *httptest.Server) *rpcBackend {
	t.Helper()
	b, err := dialRPC(srv.URL + "/" + testRPCKey + "?" + testRPCQuery)
	require.NoError(t, err)
	rb := b.(*rpcBackend)
	rb.callTimeout = 300 * time.Millisecond
	rb.retryBackoff = 10 * time.Millisecond
	return rb
}

func requireNoSecret(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.NotContains(t, err.Error(), testRPCKey)
	require.NotContains(t, err.Error(), "s3cr3t")
}

func TestRPCStalledServerTimesOutWithoutLeakingKey(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	var gotPath, gotQuery atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotPath.Store(r.URL.Path)
		gotQuery.Store(r.URL.RawQuery)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	b := newTestBackend(t, srv)

	start := time.Now()
	_, err := b.CallContract(context.Background(), ethereum.CallMsg{}, nil)
	elapsed := time.Since(start)

	requireNoSecret(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), srv.URL)
	// Two attempts of 300ms plus the backoff, nowhere near a hang.
	require.Less(t, elapsed, 2*time.Second)
	require.EqualValues(t, 2, calls.Load(), "a timed-out read is retried once")
	// The transport still sends the key to the configured host.
	require.Equal(t, "/"+testRPCKey, gotPath.Load())
	require.Equal(t, testRPCQuery, gotQuery.Load())
}

func TestRPCRetryUsesFreshConnection(t *testing.T) {
	// The first request stalls, and so does every later request on the same
	// connection, like a connection that died silently. The retry only succeeds
	// if it goes out on a different connection.
	release := make(chan struct{})
	var mu sync.Mutex
	stalledAddr := ""
	var addrs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		addrs = append(addrs, r.RemoteAddr)
		stall := stalledAddr == "" || stalledAddr == r.RemoteAddr
		if stall {
			stalledAddr = r.RemoteAddr
		}
		mu.Unlock()
		if stall {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		writeRPCResult(t, w, body, testMagicResult)
	}))
	defer srv.Close()
	defer close(release)

	b := newTestBackend(t, srv)

	out, err := b.CallContract(context.Background(), ethereum.CallMsg{}, nil)
	require.NoError(t, err)
	require.Equal(t, common.FromHex(testMagicResult), out)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, addrs, 2)
	require.NotEqual(t, addrs[0], addrs[1], "the retry must not reuse the stalled connection")
}

func TestRPCReadRetriedOnceAfterConnectionError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			dropConnection(t, w)
			return
		}
		writeRPCResult(t, w, body, "0x6001")
	}))
	defer srv.Close()

	b := newTestBackend(t, srv)

	code, err := b.CodeAt(context.Background(), common.Address{}, nil)
	require.NoError(t, err)
	require.Equal(t, []byte{0x60, 0x01}, code)
	require.EqualValues(t, 2, calls.Load())
}

func TestRPCWriteNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			dropConnection(t, w)
			return
		}
		writeRPCResult(t, w, body, "0x"+strings.Repeat("00", 32))
	}))
	defer srv.Close()

	b := newTestBackend(t, srv)

	tx := types.NewTx(&types.LegacyTx{Nonce: 1, Gas: 21000, GasPrice: big.NewInt(1), Value: big.NewInt(0)})
	err := b.SendTransaction(context.Background(), tx)
	requireNoSecret(t, err)
	require.EqualValues(t, 1, calls.Load(), "a write must never be retried")
}

func TestRPCNodeErrorNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"error":{"code":3,"message":"execution reverted"}}`)
	}))
	defer srv.Close()

	b := newTestBackend(t, srv)

	_, err := b.CallContract(context.Background(), ethereum.CallMsg{}, nil)
	requireNoSecret(t, err)
	require.Contains(t, err.Error(), "execution reverted")
	require.EqualValues(t, 1, calls.Load(), "an answer from the node is not retried")
}

func TestRPCConnectionRefusedRedacted(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	b := newTestBackend(t, srv)
	srv.Close()

	_, err := b.CallContract(context.Background(), ethereum.CallMsg{}, nil)
	requireNoSecret(t, err)
}

func TestRPCEndpointRedact(t *testing.T) {
	ep, err := parseRPCEndpoint("https://user:pw-secret@rpc.example.org/" + testRPCKey + "?" + testRPCQuery)
	require.NoError(t, err)
	require.Equal(t, "https://rpc.example.org", ep.String())

	msg := ep.redact(`Post "https://user:pw-secret@rpc.example.org/` + testRPCKey + "?" + testRPCQuery + `": EOF; path /` + testRPCKey)
	require.NotContains(t, msg, testRPCKey)
	require.NotContains(t, msg, "s3cr3t")
	require.NotContains(t, msg, "pw-secret")

	_, err = parseRPCEndpoint("rpc.example.org/" + testRPCKey)
	requireNoSecret(t, err)
}

func TestERC1271LoginOverHTTPRPC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		writeRPCResult(t, w, body, testMagicResult)
	}))
	defer srv.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	conn, err := (&Config{RPCURL: srv.URL + "/" + testRPCKey}).Open("web3", logger)
	require.NoError(t, err)

	pk, err := crypto.GenerateKey()
	require.NoError(t, err)
	msg := "login challenge"
	sig, err := crypto.Sign(signHash([]byte(msg)), pk)
	require.NoError(t, err)

	// The signer is not the account, so EOA recovery fails and ERC-1271 is asked.
	account := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	identity, err := conn.(*web3Connector).Verify(account.Hex(), msg, "0x"+common.Bytes2Hex(sig))
	require.NoError(t, err)
	require.Equal(t, account.Hex(), identity.UserID)
}

func TestIsRetryableRPCError(t *testing.T) {
	require.True(t, isRetryableRPCError(context.DeadlineExceeded))
	require.True(t, isRetryableRPCError(io.ErrUnexpectedEOF))
	require.False(t, isRetryableRPCError(context.Canceled))
	require.False(t, isRetryableRPCError(errors.New("execution reverted")))
}

// TestRPCTransportTLSIsHTTP1Only negotiates against an h2-enabled TLS server with
// the transport's own TLS config (only the server's certificate added), after
// http.DefaultTransport has been used, as it is in the running process. A
// transport that still offers h2 in ALPN fails here with a malformed response.
func TestRPCTransportTLSIsHTTP1Only(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Proto))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	if resp, err := http.Get(srv.URL); err == nil {
		resp.Body.Close()
	}
	tr := newRPCTransport()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr.TLSClientConfig.RootCAs = pool
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 1 {
		t.Fatalf("protocol %s, want HTTP/1.1", resp.Proto)
	}
}
