package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/storage"
)

const testWeb3Address = "0x00000000000000000000000000000000000000AA"

// acceptingWeb3 accepts every signature, so tests can reach what happens afterwards.
type acceptingWeb3 struct{}

func (acceptingWeb3) InfuraID() string { return "" }

func (acceptingWeb3) Verify(_, _, _ string) (connector.Identity, error) {
	return connector.Identity{UserID: testWeb3Address}, nil
}

// failingAuthRequestUpdates makes finalizeLogin fail, and counts issued auth codes.
type failingAuthRequestUpdates struct {
	storage.Storage
	fail  bool
	codes int
}

func (f *failingAuthRequestUpdates) UpdateAuthRequest(id string, updater func(storage.AuthRequest) (storage.AuthRequest, error)) error {
	if f.fail {
		return errors.New("update failed")
	}
	return f.Storage.UpdateAuthRequest(id, updater)
}

func (f *failingAuthRequestUpdates) CreateAuthCode(ctx context.Context, c storage.AuthCode) error {
	f.codes++
	return f.Storage.CreateAuthCode(ctx, c)
}

func newWeb3TestServer(t *testing.T, redirectURI string) (*Server, *failingAuthRequestUpdates) {
	t.Helper()
	ctx := t.Context()
	httpServer, s := newTestServer(ctx, t, nil)
	t.Cleanup(httpServer.Close)

	require.NoError(t, s.storage.CreateConnector(ctx, storage.Connector{ID: "web3", Type: "web3", Name: "web3", ResourceVersion: "1"}))
	s.connectors["web3"] = Connector{ResourceVersion: "1", Connector: acceptingWeb3{}}
	require.NoError(t, s.storage.CreateClient(ctx, storage.Client{ID: "app", Public: true, RedirectURIs: []string{redirectURI}}))
	require.NoError(t, s.storage.CreateAuthRequest(ctx, storage.AuthRequest{
		ID:            "req",
		ClientID:      "app",
		ConnectorID:   "web3",
		RedirectURI:   redirectURI,
		Scopes:        []string{"openid", "email"},
		ConnectorData: []byte(`{"address":"` + testWeb3Address + `","nonce":"n"}`),
		Expiry:        time.Now().Add(time.Hour),
	}))

	st := &failingAuthRequestUpdates{Storage: s.storage}
	s.storage = st
	return s, st
}

// requireSingleJSONError checks that the handler wrote one error and then stopped.
func requireSingleJSONError(t *testing.T, rr *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	require.Equal(t, status, rr.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body), "body should be one JSON object: %s", rr.Body)
	require.Equal(t, map[string]any{"status": float64(status), "message": message}, body)
}

func TestWeb3LoginStopsWhenFinalizeFails(t *testing.T) {
	const redirectURI = "https://app.example.com/callback"

	signed := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"state":"req","signed":"0x00"}`))
	}
	submit := func() *http.Request {
		form := url.Values{
			"client_id": {"app"}, "domain": {redirectURI}, "grant_type": {"authorization_code"},
			"state": {"req"}, "signature": {"0x00"},
		}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r
	}

	tests := []struct {
		name    string
		handler func(*Server) http.HandlerFunc
		request func() *http.Request
		success string
	}{
		{"verify", func(s *Server) http.HandlerFunc { return s.handleVerify }, signed, "redirect"},
		{"verify direct", func(s *Server) http.HandlerFunc { return s.handleVerifyDirect }, signed, "code"},
		{"submit challenge", func(s *Server) http.HandlerFunc { return s.handleSubmitChallenge }, submit, "access_token"},
	}
	for _, tc := range tests {
		t.Run(tc.name+"/failure", func(t *testing.T) {
			s, st := newWeb3TestServer(t, redirectURI)
			st.fail = true
			rr := httptest.NewRecorder()
			tc.handler(s)(rr, tc.request())
			requireSingleJSONError(t, rr, http.StatusInternalServerError, "Login failure.")
			require.Zero(t, st.codes, "no auth code should be issued")
		})
		t.Run(tc.name+"/success", func(t *testing.T) {
			s, _ := newWeb3TestServer(t, redirectURI)
			rr := httptest.NewRecorder()
			tc.handler(s)(rr, tc.request())
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
			require.NotEmpty(t, body[tc.success])
		})
	}
}

func TestHandleChallengeRejectsBadInput(t *testing.T) {
	challenge := func(s *Server, address string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		body := `{"state":"req","address":"` + address + `"}`
		s.handleChallenge(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return rr
	}

	t.Run("invalid address", func(t *testing.T) {
		s, _ := newWeb3TestServer(t, "https://app.example.com/callback")
		requireSingleJSONError(t, challenge(s, "nope"), http.StatusBadRequest, "Invalid Ethereum address nope.")
	})
	t.Run("invalid redirect URI", func(t *testing.T) {
		s, _ := newWeb3TestServer(t, "://bad")
		requireSingleJSONError(t, challenge(s, testWeb3Address), http.StatusBadRequest, "Invalid redirect URI")
	})
	t.Run("valid", func(t *testing.T) {
		s, _ := newWeb3TestServer(t, "https://app.example.com/callback")
		rr := challenge(s, testWeb3Address)
		require.Equal(t, http.StatusOK, rr.Code)
		require.Contains(t, rr.Body.String(), "nonce")
	})
}
