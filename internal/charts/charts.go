/*
Copyright 2026 VEXXHOST, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package charts reads Helm chart repositories and renders charts offline
// with the Helm SDK. The controller uses it for charts that carry CRDs,
// which it applies itself; everything else is installed by CAAPH. The catalog
// tests, the e2e fixtures and the catalog-sync tool use it too.
package charts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/repo"
)

const (
	// defaultTimeout bounds HTTP and OCI requests when FetchOptions.Timeout is zero.
	defaultTimeout = 2 * time.Minute
	// maxDownloadBytes caps chart index and archive downloads so a broken or
	// malicious chart repository cannot exhaust controller memory.
	maxDownloadBytes = 64 << 20 // 64 MiB
)

// fetchGroup deduplicates concurrent fetches for the same chart archive bytes
// and credential/TLS configuration.
var fetchGroup singleflight.Group

// FetchOptions configures authentication, TLS and timeouts for chart downloads.
type FetchOptions struct {
	// Credentials holds raw OCI registry credentials JSON (Docker config format).
	Credentials []byte
	// CAData holds a PEM-encoded CA certificate bundle for verifying TLS.
	CAData []byte
	// InsecureSkipTLSVerify disables TLS certificate verification.
	InsecureSkipTLSVerify bool
	// Timeout bounds HTTP and OCI requests. Defaults to 2 minutes.
	Timeout time.Duration
}

func (o FetchOptions) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return defaultTimeout
}

// CacheKey returns a short, deterministic digest of the authentication and TLS
// settings in o, so callers with different credentials or trust roots never
// share cached charts or singleflight results.
func (o FetchOptions) CacheKey() string {
	h := sha256.New()
	writePart := func(tag string, b []byte) {
		_, _ = fmt.Fprintf(h, "%s:%d:", tag, len(b))
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{'\n'})
	}
	writePart("creds", o.Credentials)
	writePart("ca", o.CAData)
	if o.InsecureSkipTLSVerify {
		writePart("insecure", []byte("1"))
	} else {
		writePart("insecure", []byte("0"))
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// FetchChart downloads a chart version from an HTTP(S) or OCI chart repository.
// Each caller receives its own loaded *chart.Chart instance so concurrent
// callers can render safely without sharing mutable chart state.
func FetchChart(ctx context.Context, repoURL, name, version string, opts FetchOptions) (*chart.Chart, error) {
	useDiskCache := len(opts.Credentials) == 0
	cache := ""
	if useDiskCache {
		cache = cachePath(repoURL, name, version, opts)
		if ch, err := loader.LoadFile(cache); err == nil {
			return ch, nil
		}
	}

	// Enforce the caller's own timeout independently of the shared singleflight
	// download so a short-timeout caller cannot fail a concurrent waiter.
	waitCtx := ctx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	normalizedURL := strings.TrimRight(repoURL, "/")
	key := strings.Join([]string{normalizedURL, name, version, opts.CacheKey()}, "|")
	ch := fetchGroup.DoChan(key, func() (any, error) {
		if useDiskCache {
			if data, err := readValidatedCache(cache); err == nil {
				return data, nil
			}
		}
		sharedTimeout := defaultTimeout
		if opts.Timeout > sharedTimeout {
			sharedTimeout = opts.Timeout
		}
		fetchCtx, cancel := context.WithTimeout(context.Background(), sharedTimeout)
		defer cancel()
		sharedOpts := opts
		sharedOpts.Timeout = sharedTimeout

		if strings.HasPrefix(repoURL, "oci://") {
			return fetchOCIBytes(fetchCtx, repoURL, name, version, cache, sharedOpts)
		}
		r, err := LoadRepoWithOptions(fetchCtx, repoURL, sharedOpts)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return r.fetchBytes(fetchCtx, name, version)
	})

	select {
	case <-waitCtx.Done():
		return nil, waitCtx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return loader.LoadArchive(bytes.NewReader(res.Val.([]byte)))
	}
}

func fetchOCIBytes(ctx context.Context, repoURL, name, version, cache string, opts FetchOptions) ([]byte, error) {
	hc, transport, err := newHTTPClient(opts)
	if err != nil {
		return nil, err
	}
	defer transport.CloseIdleConnections()
	hc.Transport = ctxRoundTripper{base: transport, ctx: ctx, maxBytes: maxDownloadBytes}

	clientOpts := []registry.ClientOption{
		registry.ClientOptHTTPClient(hc),
	}
	if len(opts.Credentials) > 0 {
		f, err := os.CreateTemp("", "oci-credentials-*.json")
		if err != nil {
			return nil, err
		}
		credPath := f.Name()
		defer os.Remove(credPath)
		if _, err := f.Write(opts.Credentials); err != nil {
			_ = f.Close()
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		clientOpts = append(clientOpts, registry.ClientOptCredentialsFile(credPath))
	}

	c, err := registry.NewClient(clientOpts...)
	if err != nil {
		return nil, err
	}
	ref := strings.TrimSuffix(strings.TrimPrefix(repoURL, "oci://"), "/") + "/" + name + ":" + version
	res, err := c.Pull(ref)
	if err != nil {
		return nil, fmt.Errorf("pulling %s: %w", ref, err)
	}
	if _, err := loader.LoadArchive(bytes.NewReader(res.Chart.Data)); err != nil {
		return nil, fmt.Errorf("invalid chart archive from %s: %w", ref, err)
	}
	if cache != "" {
		_ = writeFileAtomic(cache, res.Chart.Data)
	}
	return res.Chart.Data, nil
}

// Repo is a downloaded chart repository index.
type Repo struct {
	URL       string
	Index     *repo.IndexFile
	opts      FetchOptions
	client    *http.Client
	transport *http.Transport
}

// Close releases idle HTTP connections held by the repository client.
func (r *Repo) Close() {
	if r.transport != nil {
		r.transport.CloseIdleConnections()
	}
}

// LoadRepo downloads the index of the HTTP(S) chart repository at url.
func LoadRepo(url string) (*Repo, error) {
	return LoadRepoWithOptions(context.Background(), url, FetchOptions{})
}

// LoadRepoWithOptions downloads the index of the HTTP(S) chart repository at
// url using the given context, TLS settings and timeout.
func LoadRepoWithOptions(ctx context.Context, rawURL string, opts FetchOptions) (*Repo, error) {
	hc, transport, err := newHTTPClient(opts)
	if err != nil {
		return nil, err
	}
	indexURL, err := repo.ResolveReferenceURL(rawURL, "index.yaml")
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	data, err := httpGet(ctx, hc, indexURL)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("downloading the index of %s: %w", rawURL, err)
	}
	f, err := os.CreateTemp("", "chart-index-*.yaml")
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		transport.CloseIdleConnections()
		return nil, err
	}
	if err := f.Close(); err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	index, err := repo.LoadIndexFile(path)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	return &Repo{URL: rawURL, Index: index, opts: opts, client: hc, transport: transport}, nil
}

// Fetch returns a chart version from the repository. Downloads are cached on
// disk, since released charts never change.
func (r *Repo) Fetch(name, version string) (*chart.Chart, error) {
	return r.FetchContext(context.Background(), name, version)
}

// FetchContext returns a chart version from the repository, bounding the
// download by ctx.
func (r *Repo) FetchContext(ctx context.Context, name, version string) (*chart.Chart, error) {
	data, err := r.fetchBytes(ctx, name, version)
	if err != nil {
		return nil, err
	}
	return loader.LoadArchive(bytes.NewReader(data))
}

func (r *Repo) fetchBytes(ctx context.Context, name, version string) ([]byte, error) {
	useDiskCache := len(r.opts.Credentials) == 0
	cache := ""
	if useDiskCache {
		cache = cachePath(r.URL, name, version, r.opts)
		if data, err := readValidatedCache(cache); err == nil {
			return data, nil
		}
	}

	cv, err := r.Index.Get(name, version)
	if err != nil {
		return nil, fmt.Errorf("%s %s in %s: %w", name, version, r.URL, err)
	}
	if len(cv.URLs) == 0 {
		return nil, fmt.Errorf("%s %s in %s has no download URL", name, version, r.URL)
	}
	u, err := repo.ResolveReferenceURL(r.URL, cv.URLs[0])
	if err != nil {
		return nil, err
	}
	hc := r.client
	if hc == nil {
		var transport *http.Transport
		hc, transport, err = newHTTPClient(r.opts)
		if err != nil {
			return nil, err
		}
		defer transport.CloseIdleConnections()
	}
	data, err := httpGet(ctx, hc, u)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", u, err)
	}
	if _, err := loader.LoadArchive(bytes.NewReader(data)); err != nil {
		return nil, fmt.Errorf("invalid chart archive from %s: %w", u, err)
	}
	if useDiskCache {
		_ = writeFileAtomic(cache, data)
	}
	return data, nil
}

// readValidatedCache reads a cached chart archive and verifies it parses as a
// valid Helm chart; corrupt cache entries are removed so the caller re-downloads.
func readValidatedCache(path string) ([]byte, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is a fixed hash inside cacheDir()
	if err != nil {
		return nil, err
	}
	if _, err := loader.LoadArchive(bytes.NewReader(data)); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return data, nil
}

// Render renders a chart like `helm template` would, validating the values
// against the chart's schema, and returns the manifest.
func Render(ch *chart.Chart, releaseName, namespace, kubeVersion string, values map[string]any) (string, error) {
	install := action.NewInstall(&action.Configuration{Log: func(string, ...any) {}})
	install.ClientOnly = true
	install.DryRun = true
	install.Replace = true
	install.IncludeCRDs = true
	install.ReleaseName = releaseName
	install.Namespace = namespace
	if kubeVersion != "" {
		kv, err := chartutil.ParseKubeVersion(kubeVersion)
		if err != nil {
			return "", err
		}
		install.KubeVersion = kv
	}
	rel, err := install.Run(ch, values)
	if err != nil {
		return "", err
	}
	return rel.Manifest, nil
}

// ctxRoundTripper attaches a context and response-size cap to requests made by
// libraries (such as Helm's registry client) whose APIs do not accept a context.
type ctxRoundTripper struct {
	base     http.RoundTripper
	ctx      context.Context
	maxBytes int64
}

func (rt ctxRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.base.RoundTrip(req.Clone(rt.ctx))
	if err != nil || resp == nil || resp.Body == nil || rt.maxBytes <= 0 {
		return resp, err
	}
	resp.Body = &limitedReadCloser{rc: resp.Body, limit: rt.maxBytes, url: req.URL.String()}
	return resp, nil
}

type limitedReadCloser struct {
	rc    io.ReadCloser
	read  int64
	limit int64
	url   string
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	remaining := l.limit - l.read
	if remaining <= 0 {
		// Probe one byte to distinguish an exact-size body from an oversized one.
		var probe [1]byte
		n, err := l.rc.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("response from %s exceeds %d bytes", l.url, l.limit)
		}
		return 0, err
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := l.rc.Read(p)
	l.read += int64(n)
	return n, err
}

func (l *limitedReadCloser) Close() error {
	return l.rc.Close()
}

func newHTTPClient(opts FetchOptions) (*http.Client, *http.Transport, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.IdleConnTimeout = 5 * time.Second
	if len(opts.CAData) > 0 || opts.InsecureSkipTLSVerify {
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: opts.InsecureSkipTLSVerify, //nolint:gosec // configured explicitly by ClusterCNI.spec.chartTLSConfig.insecureSkipTLSVerify
		}
		if len(opts.CAData) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(opts.CAData) {
				return nil, nil, fmt.Errorf("chart TLS CA bundle contains no valid PEM certificates")
			}
			tlsCfg.RootCAs = pool
		}
		transport.TLSClientConfig = tlsCfg
	}
	return &http.Client{
		Timeout:   opts.timeout(),
		Transport: transport,
	}, transport, nil
}

func httpGet(ctx context.Context, hc *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDownloadBytes {
		return nil, fmt.Errorf("response from %s exceeds %d bytes", url, maxDownloadBytes)
	}
	return data, nil
}

// cachePath returns a sanitized flat filename inside cacheDir() derived from a
// digest of repoURL, name, version and opts so chart names containing slashes
// or relative segments cannot escape the cache directory.
func cachePath(repoURL, name, version string, opts FetchOptions) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s", strings.TrimRight(repoURL, "/"), name, version, opts.CacheKey())
	return filepath.Join(cacheDir(), hex.EncodeToString(h.Sum(nil)[:16])+".tgz")
}

func cacheDir() string {
	if dir, err := os.UserCacheDir(); err == nil {
		p := filepath.Join(dir, "cluster-api-addon-provider-cni", "charts")
		if err := os.MkdirAll(p, 0o750); err == nil {
			return p
		}
	}
	p := filepath.Join(os.TempDir(), "cluster-api-addon-provider-cni", "charts")
	_ = os.MkdirAll(p, 0o750)
	return p
}

// writeFileAtomic writes data to path via a temporary file in the same
// directory so concurrent readers never observe a partial archive.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".chart-*.tgz")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
