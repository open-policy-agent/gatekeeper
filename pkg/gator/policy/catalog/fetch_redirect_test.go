package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHTTPFetcher_RejectsInsecureRedirect(t *testing.T) {
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("plain-http-body"))
	}))
	defer httpTarget.Close()

	httpsRedirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpTarget.URL+"/policy.yaml", http.StatusFound)
	}))
	defer httpsRedirect.Close()

	fetcher := NewHTTPFetcher(DefaultTimeout)
	fetcher.client.Transport = httpsRedirect.Client().Transport

	_, err := fetcher.Fetch(context.Background(), httpsRedirect.URL+"/catalog.yaml")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInsecureHTTP)

	// With insecure mode enabled, the redirect is allowed.
	fetcher.SetInsecure(true)
	body, err := fetcher.Fetch(context.Background(), httpsRedirect.URL+"/catalog.yaml")
	require.NoError(t, err)
	assert.Equal(t, "plain-http-body", string(body))
}

func TestHTTPFetcher_ValidatesResolvedBaseScheme(t *testing.T) {
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("plain-http-body"))
	}))
	defer httpTarget.Close()

	fetcher := NewHTTPFetcherWithBaseURL(DefaultTimeout, httpTarget.URL+"/catalog.yaml")
	_, err := fetcher.FetchContent(context.Background(), "template.yaml")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInsecureHTTP)
}

func TestHTTPFetcher_RejectsProtocolRelativeContentPath(t *testing.T) {
	fetcher := NewHTTPFetcherWithBaseURL(DefaultTimeout, "https://example.com/policies/catalog.yaml")
	_, err := fetcher.FetchContent(context.Background(), "//evil.example/policy.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "protocol-relative")
}
