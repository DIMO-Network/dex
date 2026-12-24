package devlicense

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

const testLicense = "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3"

// identityAPI serves testLicense and counts the lookups.
func identityAPI(t *testing.T) *int {
	t.Helper()
	lookups := new(int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*lookups++
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"developerLicense": map[string]any{
					"redirectURIs": map[string]any{
						"nodes": []map[string]any{{"uri": "https://example.com/callback"}},
					},
				},
			},
		})
	}))
	t.Cleanup(server.Close)
	t.Setenv("IDENTITY_API_URL", server.URL)
	return lookups
}

type brokenStorage struct{ storage.Storage }

var errDatabase = errors.New("database down")

func (brokenStorage) GetClient(context.Context, string) (storage.Client, error) {
	return storage.Client{}, errDatabase
}

// A database failure is not a missing client: it must neither fall through to the
// identity API lookup nor come back as an empty client with no error.
func TestWithClientsReturnsDatabaseErrors(t *testing.T) {
	lookups := identityAPI(t)

	client, err := WithClients(brokenStorage{}).GetClient(t.Context(), testLicense)
	assert.ErrorIs(t, err, errDatabase)
	assert.Equal(t, storage.Client{}, client)
	assert.Zero(t, *lookups)
}

func TestWithClientsPrefersStoredClient(t *testing.T) {
	lookups := identityAPI(t)

	s := memory.New(slog.New(slog.DiscardHandler))
	stored := storage.Client{ID: testLicense, Name: "stored"}
	assert.NoError(t, s.CreateClient(t.Context(), stored))

	client, err := WithClients(s).GetClient(t.Context(), testLicense)
	assert.NoError(t, err)
	assert.Equal(t, "stored", client.Name)
	assert.Zero(t, *lookups)
}

// UpdateClient only changes the underlying storage, so it can't update a license.
func TestWithClientsLicenseIsReadOnly(t *testing.T) {
	identityAPI(t)
	s := WithClients(memory.New(slog.New(slog.DiscardHandler)))

	client, err := s.GetClient(t.Context(), testLicense)
	assert.NoError(t, err)
	assert.Equal(t, []string{"https://example.com/callback"}, client.RedirectURIs)

	err = s.UpdateClient(t.Context(), testLicense, func(old storage.Client) (storage.Client, error) {
		t.Error("updater ran for a client that isn't in the storage")
		return old, nil
	})
	assert.ErrorIs(t, err, storage.ErrNotFound)
}

func TestGetClient(t *testing.T) {
	tests := []struct {
		name           string
		clientID       string
		mockResponse   interface{}
		mockStatusCode int
		expectedClient storage.Client
		expectedError  string
	}{
		{
			name:     "Success",
			clientID: "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
			mockResponse: map[string]interface{}{
				"data": map[string]interface{}{
					"developerLicense": map[string]interface{}{
						"redirectURIs": map[string]interface{}{
							"nodes": []map[string]interface{}{
								{"uri": "https://example.com/callback"},
							},
						},
					},
				},
			},
			mockStatusCode: http.StatusOK,
			expectedClient: storage.Client{
				ID:           "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
				Name:         "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
				RedirectURIs: []string{"https://example.com/callback"},
				Public:       true,
			},
			expectedError: "",
		},
		{
			name:     "No Redirect URIs",
			clientID: "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
			mockResponse: map[string]interface{}{
				"data": map[string]interface{}{
					"developerLicense": map[string]interface{}{
						"redirectURIs": map[string]interface{}{
							"nodes": []map[string]interface{}{},
						},
					},
				},
			},
			mockStatusCode: http.StatusOK,
			expectedClient: storage.Client{
				ID:           "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
				Name:         "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
				RedirectURIs: []string{},
				Public:       true,
			},
			expectedError: "",
		},
		{
			name:          "Invalid ClientID Error",
			clientID:      "0xInvalidClientID",
			expectedError: storage.ErrNotFound.Error(),
		},
		{
			name:          "Not Checksummed",
			clientID:      "0x1549487a47332da96cc3ee18d860aae7b45e2ef3",
			expectedError: storage.ErrNotFound.Error(),
		},
		{
			name:     "Missing Data",
			clientID: "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
			mockResponse: map[string]interface{}{
				"errors": []map[string]interface{}{
					{
						"message": "No developer license with client id 0x1549487A47332Da96CC3eE18D860aAE7B45e2Ef3.",
						"path": []interface{}{
							"developerLicense",
						},
						"extensions": map[string]interface{}{
							"code": "NOT_FOUND",
						},
					},
				},
				"data": nil,
			},
			mockStatusCode: http.StatusOK,
			expectedClient: storage.Client{},
			expectedError:  storage.ErrNotFound.Error(),
		},
		{
			name:     "Other GraphQL Error",
			clientID: "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
			mockResponse: map[string]interface{}{
				"errors": []map[string]interface{}{
					{"message": "database unavailable"},
				},
				"data": nil,
			},
			mockStatusCode: http.StatusOK,
			expectedClient: storage.Client{},
			expectedError:  "GraphQL error: database unavailable",
		},
		{
			name:           "Server Error",
			clientID:       "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
			mockResponse:   map[string]interface{}{},
			mockStatusCode: http.StatusBadGateway,
			expectedClient: storage.Client{},
			expectedError:  "unexpected HTTP status: 502",
		},
		{
			name:     "Missing Data 1",
			clientID: "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3",
			mockResponse: map[string]interface{}{
				"data": map[string]interface{}{
					"developerLicense": nil,
				},
			},
			mockStatusCode: http.StatusOK,
			expectedClient: storage.Client{},
			expectedError:  storage.ErrNotFound.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock HTTP server
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.mockResponse != nil {
					w.WriteHeader(tt.mockStatusCode)
					json.NewEncoder(w).Encode(tt.mockResponse)
				}
			}))
			defer server.Close()

			// Set environment variable
			os.Setenv("IDENTITY_API_URL", server.URL)
			defer os.Unsetenv("IDENTITY_API_URL")

			// Call the function
			client, err := getClient(context.Background(), tt.clientID)

			// Validate results
			if tt.expectedError != "" {
				assert.EqualError(t, err, tt.expectedError)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedClient, client)
			}
		})
	}
}

func TestGetClientHonoursContext(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)
	t.Setenv("IDENTITY_API_URL", server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := getClient(ctx, "0x1549487A47332da96cc3EE18D860aaE7b45E2eF3")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
}
