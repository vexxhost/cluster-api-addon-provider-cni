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

package charts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"helm.sh/helm/v3/pkg/chart"
)

func buildChartArchive(t *testing.T, name, version, description string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	chartYAML := fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\ndescription: %s\n", name, version, description)
	hdr := &tar.Header{
		Name: name + "/Chart.yaml",
		Mode: 0o644,
		Size: int64(len(chartYAML)),
	}
	NewWithT(t).Expect(tw.WriteHeader(hdr)).To(Succeed())
	_, err := tw.Write([]byte(chartYAML))
	NewWithT(t).Expect(err).ToNot(HaveOccurred())
	NewWithT(t).Expect(tw.Close()).To(Succeed())
	NewWithT(t).Expect(gz.Close()).To(Succeed())
	return buf.Bytes()
}

func newChartRepoServer(t *testing.T, tls bool, name, description string, delay time.Duration) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	const version = "1.0.0"
	archive := buildChartArchive(t, name, version, description)
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/index.yaml", func(w http.ResponseWriter, _ *http.Request) {
		if delay > 0 {
			time.Sleep(delay)
		}
		_, _ = fmt.Fprintf(w, "apiVersion: v1\nentries:\n  %s:\n    - name: %s\n      version: %s\n      urls:\n        - %s-%s.tgz\n", name, name, version, name, version)
	})
	mux.HandleFunc(fmt.Sprintf("/%s-%s.tgz", name, version), func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if delay > 0 {
			time.Sleep(delay)
		}
		_, _ = w.Write(archive)
	})
	if tls {
		return httptest.NewTLSServer(mux), &hits
	}
	return httptest.NewServer(mux), &hits
}

func TestFetchChartCrossRepoIsolationAndSingleflight(t *testing.T) {
	g := NewWithT(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	srvA, hitsA := newChartRepoServer(t, false, "demo", "from-repo-a", 50*time.Millisecond)
	defer srvA.Close()
	srvB, _ := newChartRepoServer(t, false, "demo", "from-repo-b", 0)
	defer srvB.Close()

	// Concurrent fetches against the same repo deduplicate into a single
	// download, while returning distinct *chart.Chart instances to each caller.
	var wg sync.WaitGroup
	errs := make([]error, 5)
	chartsOut := make([]*chart.Chart, 5)
	for i := range 5 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ch, err := FetchChart(context.Background(), srvA.URL, "demo", "1.0.0", FetchOptions{})
			errs[idx] = err
			chartsOut[idx] = ch
		}(i)
	}
	wg.Wait()
	for i := range 5 {
		g.Expect(errs[i]).ToNot(HaveOccurred())
		g.Expect(chartsOut[i].Metadata.Description).To(Equal("from-repo-a"))
		if i > 0 {
			g.Expect(chartsOut[i]).ToNot(BeIdenticalTo(chartsOut[0]), "each caller must receive an isolated Chart instance")
		}
	}
	g.Expect(hitsA.Load()).To(Equal(int32(1)), "concurrent fetches should deduplicate")

	// A chart name containing slashes or traversal segments stays flat inside cacheDir().
	p := cachePath(srvA.URL, "../org/cilium", "1.0.0", FetchOptions{})
	g.Expect(filepath.Dir(p)).To(Equal(cacheDir()))

	// A different repository with the same chart name and version must not hit repo A's cache.
	chB, err := FetchChart(context.Background(), srvB.URL, "demo", "1.0.0", FetchOptions{})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(chB.Metadata.Description).To(Equal("from-repo-b"))
}

func TestFetchChartTLSAndTimeout(t *testing.T) {
	g := NewWithT(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	srv, _ := newChartRepoServer(t, true, "tlsdemo", "tls-ok", 0)
	defer srv.Close()

	// Default trust fails against the self-signed test server.
	_, err := FetchChart(context.Background(), srv.URL, "tlsdemo", "1.0.0", FetchOptions{})
	g.Expect(err).To(HaveOccurred())

	// Invalid CA bundle fails cleanly.
	_, err = FetchChart(context.Background(), srv.URL, "tlsdemo", "1.0.0", FetchOptions{CAData: []byte("not-a-cert")})
	g.Expect(err).To(MatchError(ContainSubstring("PEM")))

	// Providing the server's CA certificate succeeds.
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	ch, err := FetchChart(context.Background(), srv.URL, "tlsdemo", "1.0.0", FetchOptions{CAData: caPEM})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ch.Metadata.Description).To(Equal("tls-ok"))

	// Strict TLS caller must NOT hit the cache populated with a custom CA.
	_, err = FetchChart(context.Background(), srv.URL, "tlsdemo", "1.0.0", FetchOptions{})
	g.Expect(err).To(HaveOccurred(), "cache must be isolated by TLS options")

	// InsecureSkipTLSVerify also succeeds without clearing the cache dir.
	ch, err = FetchChart(context.Background(), srv.URL, "tlsdemo", "1.0.0", FetchOptions{InsecureSkipTLSVerify: true})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ch.Metadata.Description).To(Equal("tls-ok"))

	// Query parameters on repo URLs are preserved when resolving index.yaml.
	querySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/repo/index.yaml" {
			_, _ = fmt.Fprint(w, "apiVersion: v1\nentries:\n  qdemo:\n    - name: qdemo\n      version: 1.0.0\n      urls:\n        - qdemo-1.0.0.tgz\n")
			return
		}
		_, _ = w.Write(buildChartArchive(t, "qdemo", "1.0.0", "query-ok"))
	}))
	defer querySrv.Close()
	ch, err = FetchChart(context.Background(), querySrv.URL+"/repo?token=secret", "qdemo", "1.0.0", FetchOptions{})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ch.Metadata.Description).To(Equal("query-ok"))

	// Cancelling one caller must not cancel another caller waiting on singleflight.
	slow, _ := newChartRepoServer(t, false, "slow", "slow-ok", 150*time.Millisecond)
	defer slow.Close()
	cancelCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	var errCancel, errKeep error
	var chKeep *chart.Chart
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errCancel = FetchChart(cancelCtx, slow.URL, "slow", "1.0.0", FetchOptions{})
	}()
	go func() {
		defer wg.Done()
		chKeep, errKeep = FetchChart(context.Background(), slow.URL, "slow", "1.0.0", FetchOptions{})
	}()
	wg.Wait()
	g.Expect(errCancel).To(MatchError(context.DeadlineExceeded))
	g.Expect(errKeep).ToNot(HaveOccurred())
	g.Expect(chKeep.Metadata.Description).To(Equal("slow-ok"))

	// Timeout bounds stalled fetches.
	slow2, _ := newChartRepoServer(t, false, "slow2", "slow2", 500*time.Millisecond)
	defer slow2.Close()
	_, err = FetchChart(context.Background(), slow2.URL, "slow2", "1.0.0", FetchOptions{Timeout: 50 * time.Millisecond})
	g.Expect(err).To(HaveOccurred())
}

func TestCacheDirFallsBackToTempWhenReadOnly(t *testing.T) {
	g := NewWithT(t)
	// Point XDG_CACHE_HOME at a regular file so MkdirAll fails (even as root).
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	g.Expect(os.WriteFile(blocker, []byte("x"), 0o600)).To(Succeed())
	t.Setenv("XDG_CACHE_HOME", blocker)

	got := cacheDir()
	g.Expect(got).To(HavePrefix(os.TempDir()))
}

func TestCorruptResponseAndCorruptCacheRecover(t *testing.T) {
	g := NewWithT(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	valid := buildChartArchive(t, "corruptdemo", "1.0.0", "recovered")
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.yaml" {
			_, _ = fmt.Fprint(w, "apiVersion: v1\nentries:\n  corruptdemo:\n    - name: corruptdemo\n      version: 1.0.0\n      urls:\n        - corruptdemo-1.0.0.tgz\n")
			return
		}
		if attempts.Add(1) == 1 {
			_, _ = w.Write([]byte("<html>502 bad gateway</html>"))
			return
		}
		_, _ = w.Write(valid)
	}))
	defer srv.Close()

	// Attempt 1 returns invalid bytes and must fail without poisoning the cache.
	_, err := FetchChart(context.Background(), srv.URL, "corruptdemo", "1.0.0", FetchOptions{})
	g.Expect(err).To(HaveOccurred())

	// Attempt 2 re-downloads and succeeds.
	ch, err := FetchChart(context.Background(), srv.URL, "corruptdemo", "1.0.0", FetchOptions{})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ch.Metadata.Description).To(Equal("recovered"))

	// Corrupting an existing disk cache file causes eviction and re-download.
	p := cachePath(srv.URL, "corruptdemo", "1.0.0", FetchOptions{})
	g.Expect(os.WriteFile(p, []byte("corrupt"), 0o600)).To(Succeed())
	ch, err = FetchChart(context.Background(), srv.URL, "corruptdemo", "1.0.0", FetchOptions{})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ch.Metadata.Description).To(Equal("recovered"))
}
