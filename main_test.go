package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testServer(t *testing.T, s *cacheServer) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /nix-cache-info", s.cacheInfo)
	mux.HandleFunc("GET /", s.get)
	mux.HandleFunc("PUT /upload/{key...}", s.upload)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func newTestCache(t *testing.T, root string, upstream ...*url.URL) *cacheServer {
	t.Helper()
	return &cacheServer{root: root, upstream: upstream, client: http.DefaultClient, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), uploadToken: "test-secret"}
}

func TestE2EUpstreamMissWritesThroughAndThenHitsLocal(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		if r.URL.Path != "/abc.narinfo" {
			t.Errorf("unexpected upstream path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/x-nix-narinfo")
		_, _ = io.WriteString(w, "StorePath: /nix/store/abc-package\nNarHash: sha256:abc\n")
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	root := t.TempDir()
	ferix := testServer(t, newTestCache(t, root, u))
	for i := 0; i < 2; i++ {
		resp, err := http.Get(ferix.URL + "/abc.narinfo")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "StorePath: /nix/store/abc-package") {
			t.Fatalf("unexpected response %d: %s", resp.StatusCode, body)
		}
	}
	if upstreamHits != 1 {
		t.Fatalf("upstream hit %d times, want 1", upstreamHits)
	}
	if _, err := os.Stat(filepath.Join(root, "abc.narinfo")); err != nil {
		t.Fatalf("upstream object was not cached locally: %v", err)
	}
}

func TestE2EPostBuildUploadIsVisibleToAnotherDevice(t *testing.T) {
	root := t.TempDir()
	ferix := testServer(t, newTestCache(t, root))
	objects := map[string]string{
		"local-output.narinfo": "StorePath: /nix/store/local-output\nNarURL: local-output.nar.xz\n",
		"local-output.nar.xz":  "compressed nar bytes",
	}
	for key, value := range objects {
		req, _ := http.NewRequest(http.MethodPut, ferix.URL+"/upload/"+key, strings.NewReader(value))
		req.Header.Set("Authorization", "Bearer test-secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload %s: status %d", key, resp.StatusCode)
		}
	}
	// A separate client requests the uploaded metadata and then the referenced NAR.
	for _, key := range []string{"local-output.narinfo", "local-output.nar.xz"} {
		resp, err := http.Get(ferix.URL + "/" + key)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != objects[key] {
			t.Fatalf("GET %s: status %d body %q", key, resp.StatusCode, body)
		}
	}
}

func TestE2EUploadRequiresTokenAndRejectsTraversal(t *testing.T) {
	ferix := testServer(t, newTestCache(t, t.TempDir()))
	req, _ := http.NewRequest(http.MethodPut, ferix.URL+"/upload/abc.narinfo", strings.NewReader("x"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated upload status %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPut, ferix.URL+"/upload/../outside.narinfo", strings.NewReader("x"))
	req.Header.Set("Authorization", "Bearer test-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Fatalf("traversal upload status %d", resp.StatusCode)
	}
}

func TestE2ENixCacheInfo(t *testing.T) {
	ferix := testServer(t, newTestCache(t, t.TempDir()))
	resp, err := http.Get(ferix.URL + "/nix-cache-info")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "StoreDir: /nix/store") {
		t.Fatalf("unexpected cache info %d: %q", resp.StatusCode, body)
	}
}
