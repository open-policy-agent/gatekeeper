package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/yaml"
)

// DefaultCatalogURL is the default URL for the policy catalog.
const (
	DefaultCatalogURL = "https://raw.githubusercontent.com/open-policy-agent/gatekeeper-library/master/catalog.yaml"

	// DefaultRepository is the default repository URL for the policy catalog.
	DefaultRepository = "https://github.com/open-policy-agent/gatekeeper-library"

	// DefaultTimeout is the default timeout for HTTP requests.
	DefaultTimeout = 30 * time.Second

	// fileScheme is the URL scheme for local files.
	fileScheme = "file"
)

// ErrInsecureHTTP is returned when plain HTTP is used without the insecure flag.
var ErrInsecureHTTP = fmt.Errorf("plain HTTP is not allowed for security reasons; use HTTPS or set --insecure to override")

// Fetcher defines the interface for fetching catalog data.
type Fetcher interface {
	// Fetch retrieves the catalog from the given URL.
	Fetch(ctx context.Context, catalogURL string) ([]byte, error)
	// FetchContent retrieves content from a URL (for templates/constraints).
	FetchContent(ctx context.Context, contentURL string) ([]byte, error)
	// SetInsecure allows fetching over plain HTTP (not recommended for production).
	SetInsecure(insecure bool)
}

// HTTPFetcher implements Fetcher using HTTP and file:// protocols.
// HTTPFetcher is safe for concurrent use after creation.
type HTTPFetcher struct {
	client   *http.Client
	baseURL  string
	insecure bool
	mu       sync.RWMutex // protects baseURL and insecure
}

// NewHTTPFetcher creates a new HTTPFetcher with the given timeout.
func NewHTTPFetcher(timeout time.Duration) *HTTPFetcher {
	return NewHTTPFetcherWithBaseURL(timeout, "")
}

// NewHTTPFetcherWithBaseURL creates an HTTPFetcher with a preset base URL.
// Use this when the catalog is loaded from cache but content needs to be fetched.
func NewHTTPFetcherWithBaseURL(timeout time.Duration, baseURL string) *HTTPFetcher {
	f := &HTTPFetcher{
		baseURL: baseURL,
	}
	f.client = &http.Client{
		Timeout:       timeout,
		CheckRedirect: f.checkRedirect,
	}
	return f
}

func (f *HTTPFetcher) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return f.validateHTTPScheme(req.URL)
}

// SetInsecure allows fetching over plain HTTP (not recommended for production).
func (f *HTTPFetcher) SetInsecure(insecure bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.insecure = insecure
}

// SetBaseURL sets the base URL for resolving relative paths.
func (f *HTTPFetcher) SetBaseURL(baseURL string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.baseURL = baseURL
}

// validateScheme checks if the URL scheme is allowed.
func (f *HTTPFetcher) validateScheme(u *url.URL) error {
	if u.Scheme == fileScheme {
		return nil
	}
	return f.validateHTTPScheme(u)
}

func (f *HTTPFetcher) validateHTTPScheme(u *url.URL) error {
	f.mu.RLock()
	insecure := f.insecure
	f.mu.RUnlock()

	if u.Scheme == "https" {
		return nil
	}
	// Allow http:// only if insecure mode is enabled
	if u.Scheme == "http" {
		if insecure {
			return nil
		}
		return ErrInsecureHTTP
	}
	return fmt.Errorf("unsupported URL scheme: %s", u.Scheme)
}

// Fetch retrieves the catalog from the given URL.
func (f *HTTPFetcher) Fetch(ctx context.Context, catalogURL string) ([]byte, error) {
	u, err := url.Parse(catalogURL)
	if err != nil {
		return nil, fmt.Errorf("parsing catalog URL: %w", err)
	}

	// Validate URL scheme
	if err := f.validateScheme(u); err != nil {
		return nil, err
	}

	// Store base URL for relative path resolution
	f.mu.Lock()
	f.baseURL = catalogURL
	f.mu.Unlock()

	if u.Scheme == fileScheme {
		return os.ReadFile(u.Path)
	}

	return f.fetchHTTP(ctx, catalogURL)
}

// FetchContent retrieves content from a URL, resolving relative paths against the catalog URL.
func (f *HTTPFetcher) FetchContent(ctx context.Context, contentPath string) ([]byte, error) {
	// Security: reject traversal path segments, including percent-encoded ones,
	// without blocking filenames that legitimately contain "..".
	if containsPathTraversal(contentPath) {
		return nil, fmt.Errorf("content path contains path traversal: %s", contentPath)
	}

	// Check if it's an absolute URL
	u, err := url.Parse(contentPath)
	if err != nil {
		return nil, fmt.Errorf("parsing content path: %w", err)
	}

	// Reject protocol-relative URLs (e.g. //host/path) so relative content paths
	// cannot unexpectedly redirect requests to another host.
	if u.Scheme == "" && u.Host != "" {
		return nil, fmt.Errorf("protocol-relative content path is not allowed: %s", contentPath)
	}

	// If it has a scheme, validate and fetch directly
	if u.Scheme != "" {
		if err := f.validateScheme(u); err != nil {
			return nil, err
		}
		if u.Scheme == fileScheme {
			return os.ReadFile(u.Path)
		}
		return f.fetchHTTP(ctx, contentPath)
	}

	// Get base URL with read lock
	f.mu.RLock()
	baseURLCopy := f.baseURL
	f.mu.RUnlock()

	// Check if base URL is a file:// URL - resolve locally
	baseU, _ := url.Parse(baseURLCopy)
	if baseU != nil && baseU.Scheme == fileScheme {
		// For file:// base URLs, resolve path relative to catalog directory
		catalogDir := filepath.Dir(baseU.Path)
		fullPath := filepath.Join(catalogDir, contentPath)

		// Security: Validate the resolved path is within the catalog directory
		// to prevent path traversal attacks (e.g., ../../../etc/passwd)
		cleanPath := filepath.Clean(fullPath)
		cleanBase := filepath.Clean(catalogDir)
		relPath, err := filepath.Rel(cleanBase, cleanPath)
		if err != nil || relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("content path escapes catalog directory: %s", contentPath)
		}

		return os.ReadFile(fullPath)
	}

	// Otherwise, resolve against HTTP base URL
	contentURL, err := f.resolveContentURL(contentPath)
	if err != nil {
		return nil, err
	}
	contentU, err := url.Parse(contentURL)
	if err != nil {
		return nil, fmt.Errorf("parsing resolved content URL: %w", err)
	}
	if err := f.validateHTTPScheme(contentU); err != nil {
		return nil, err
	}

	return f.fetchHTTP(ctx, contentURL)
}

func containsPathTraversal(contentPath string) bool {
	decodedPath, err := url.PathUnescape(contentPath)
	if err != nil {
		decodedPath = contentPath
	}

	cleanedPath := path.Clean(decodedPath)
	for _, candidate := range []string{decodedPath, cleanedPath} {
		for _, segment := range strings.Split(candidate, "/") {
			if segment == ".." {
				return true
			}
		}
	}

	return false
}

func (f *HTTPFetcher) fetchHTTP(ctx context.Context, targetURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching %s: status %d", targetURL, resp.StatusCode)
	}

	return io.ReadAll(resp.Body)
}

func (f *HTTPFetcher) resolveContentURL(relativePath string) (string, error) {
	f.mu.RLock()
	baseURLCopy := f.baseURL
	f.mu.RUnlock()

	if baseURLCopy == "" {
		return "", fmt.Errorf("no base URL set for resolving relative path: %s", relativePath)
	}

	baseU, err := url.Parse(baseURLCopy)
	if err != nil {
		return "", fmt.Errorf("parsing base URL: %w", err)
	}

	// Get the directory containing the catalog file and add trailing slash
	// The trailing slash is required for url.Parse to correctly append relative paths
	// Use path.Dir (not filepath.Dir) for URL paths to ensure cross-platform compatibility
	baseU.Path = path.Dir(baseU.Path) + "/"

	// Construct content URL
	contentU, err := baseU.Parse(relativePath)
	if err != nil {
		return "", fmt.Errorf("resolving content path: %w", err)
	}

	return contentU.String(), nil
}

// LoadCatalog fetches and parses a catalog from the given URL.
func LoadCatalog(ctx context.Context, fetcher Fetcher, catalogURL string) (*PolicyCatalog, error) {
	data, err := fetcher.Fetch(ctx, catalogURL)
	if err != nil {
		return nil, fmt.Errorf("fetching catalog: %w", err)
	}

	return ParseCatalog(data)
}

// ParseCatalog parses catalog data from YAML bytes.
func ParseCatalog(data []byte) (*PolicyCatalog, error) {
	var catalog PolicyCatalog
	if err := yaml.Unmarshal(data, &catalog); err != nil {
		return nil, fmt.Errorf("parsing catalog YAML: %w", err)
	}

	// Validate required fields
	if catalog.APIVersion == "" {
		return nil, fmt.Errorf("catalog missing apiVersion")
	}
	if catalog.Kind != "PolicyCatalog" {
		return nil, fmt.Errorf("invalid catalog kind: expected PolicyCatalog, got %s", catalog.Kind)
	}
	if catalog.Metadata.Name == "" {
		return nil, fmt.Errorf("catalog missing metadata.name")
	}

	return &catalog, nil
}
