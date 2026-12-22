// Package devlicense resolves DIMO developer licenses as public OAuth2 clients.
package devlicense

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/dexidp/dex/storage"
)

type clientStorage struct {
	storage.Storage
}

// WithClients makes GetClient fall back to the identity API for a client that s doesn't
// have. Licenses are read-only: every other method only sees the clients in s.
func WithClients(s storage.Storage) storage.Storage {
	return clientStorage{s}
}

func (s clientStorage) GetClient(ctx context.Context, id string) (storage.Client, error) {
	client, err := s.Storage.GetClient(ctx, id)
	if err == storage.ErrNotFound {
		return getClient(ctx, id)
	}
	return client, err
}

// getClient retrieves a developer client from the GraphQL API using the provided client ID.
//
// Parameters:
// - ctx: Bounds the API request.
// - clientID: A string representing the Ethereum address of the client.
//
// Returns:
// - A storage.Client object containing the client details, including redirect URIs.
// - storage.ErrNotFound if the client ID is not a checksummed address or has no license.
// - Any other error if the API request fails, or the response contains other errors.
func getClient(ctx context.Context, clientID string) (cli storage.Client, err error) {
	// Only a mixed-case Ethereum address can be a developer license.
	mca, err := common.NewMixedcaseAddressFromString(clientID)
	if err != nil || !mca.ValidChecksum() {
		return cli, storage.ErrNotFound
	}

	// TODO(elffjs): Handle the case of more than 100 redirects.
	// Maybe a new, singular "redirectURI" subquery?
	q := `
	query describeLicense($clientId: Address!) {
		developerLicense(by: {clientId: $clientId}) {
			redirectURIs(first: 100) { 
				nodes {
					uri
				}
			}
		}
	}
	`

	m := map[string]any{
		"query": q,
		"variables": map[string]any{
			"clientId": clientID,
		},
	}

	type Resp struct {
		Data *struct {
			DeveloperLicense struct {
				RedirectURIs struct {
					Nodes []struct {
						URI string `json:"uri"`
					} `json:"nodes"`
				} `json:"redirectURIs"`
			} `json:"developerLicense"`
		} `json:"data"`
		Errors []struct {
			Message    string `json:"message"`
			Extensions struct {
				Code string `json:"code"`
			} `json:"extensions"`
		} `json:"errors"`
	}

	// Serialize the GraphQL request payload.
	req, err := json.Marshal(m)
	if err != nil {
		return cli, fmt.Errorf("failed to marshal GraphQL request: %w", err)
	}

	// Load the GraphQL endpoint from configuration.
	endpoint := os.Getenv("IDENTITY_API_URL")

	// Check if the environment variable is set
	if endpoint == "" {
		return cli, fmt.Errorf("environment variable IDENTITY_API_URL is not set")
	}
	res, err := sendGraphQLRequestWithRetries(ctx, endpoint, req, 2, 500*time.Millisecond)
	if err != nil {
		return cli, fmt.Errorf("failed to send GraphQL request: %w", err)
	}
	defer res.Body.Close()

	// Check the HTTP status code.
	if res.StatusCode != http.StatusOK {
		return cli, fmt.Errorf("unexpected HTTP status: %d", res.StatusCode)
	}

	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		return cli, fmt.Errorf("failed to read response body: %w", err)
	}

	var r Resp
	err = json.Unmarshal(resBody, &r)
	if err != nil {
		return cli, fmt.Errorf("failed to unmarshal GraphQL response: %w", err)
	}

	if len(r.Errors) > 0 {
		if r.Errors[0].Extensions.Code == "NOT_FOUND" {
			return cli, storage.ErrNotFound
		}
		return cli, fmt.Errorf("GraphQL error: %s", r.Errors[0].Message)
	}

	// Handle cases where the GraphQL response indicates missing data.
	if r.Data == nil || r.Data.DeveloperLicense.RedirectURIs.Nodes == nil {
		return cli, storage.ErrNotFound
	}

	// Extract redirect URIs from the response.
	uris := make([]string, len(r.Data.DeveloperLicense.RedirectURIs.Nodes))
	for i, u := range r.Data.DeveloperLicense.RedirectURIs.Nodes {
		uris[i] = u.URI
	}

	return storage.Client{
		ID:           clientID,
		Name:         clientID,
		RedirectURIs: uris,
		Public:       true,
	}, nil
}

// identityAPIClient bounds each attempt at the identity API. The caller's context bounds
// all of them.
var identityAPIClient = &http.Client{Timeout: 3 * time.Second}

func sendGraphQLRequestWithRetries(ctx context.Context, endpoint string, reqBody []byte, maxRetries int, backoff time.Duration) (*http.Response, error) {
	var res *http.Response
	var err error

	for attempt := 0; attempt <= maxRetries; attempt++ {
		var req *http.Request
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")

		res, err = identityAPIClient.Do(req)
		if err == nil {
			return res, nil
		}

		// Retry if the maximum retries are not reached
		if attempt < maxRetries {
			// Wait before retrying
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			// Exponential backoff
			backoff *= 2
		} else {
			break
		}
	}

	return nil, fmt.Errorf("failed to send GraphQL request after %d retries: %w", maxRetries, err)
}
