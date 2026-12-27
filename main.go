package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type cacheServer struct {
	root        string
	upstream    []*url.URL
	client      *http.Client
	logger      *slog.Logger
	uploadToken string
}

func main() {
	addr := env("FERIX_ADDR", ":8080")
	root := env("FERIX_CACHE_DIR", "./cache")
	var upstream []*url.URL
	for _, raw := range strings.Split(env("FERIX_UPSTREAMS", "https://cache.nixos.org"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			fmt.Fprintf(os.Stderr, "invalid upstream URL %q\n", raw)
			os.Exit(2)
		}
		upstream = append(upstream, u)
	}
	if len(upstream) == 0 {
		fmt.Fprintln(os.Stderr, "FERIX_UPSTREAMS must contain at least one cache URL")
		os.Exit(2)
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		slog.Error("create cache directory", "error", err)
		os.Exit(1)
	}

	s := &cacheServer{root: root, upstream: upstream, client: &http.Client{Timeout: 30 * time.Minute}, logger: slog.Default(), uploadToken: os.Getenv("FERIX_UPLOAD_TOKEN")}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /nix-cache-info", s.cacheInfo)
	mux.HandleFunc("GET /", s.get)
	mux.HandleFunc("PUT /upload/{key...}", s.upload)
	server := &http.Server{Addr: addr, Handler: logRequests(mux, s.logger), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	s.logger.Info("ferix-cache listening", "addr", addr, "cache", root, "upstreams", len(upstream))
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		s.logger.Error("server failed", "error", err)
		os.Exit(1)
	}
}

func (s *cacheServer) upload(w http.ResponseWriter, r *http.Request) {
	if s.uploadToken == "" {
		http.Error(w, "uploads disabled", http.StatusNotFound)
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" || !constantTimeEqual(token, s.uploadToken) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	key, ok := safeKey("/" + r.PathValue("key"))
	if !ok || !(strings.HasSuffix(key, ".narinfo") || strings.HasSuffix(key, ".nar") || strings.Contains(key, ".nar.")) {
		http.Error(w, "invalid cache object path", http.StatusBadRequest)
		return
	}
	if r.ContentLength > 16<<30 {
		http.Error(w, "object too large", http.StatusRequestEntityTooLarge)
		return
	}
	path := filepath.Join(s.root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		http.Error(w, "cache write failed", http.StatusInternalServerError)
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ferix-upload-*")
	if err != nil {
		http.Error(w, "cache write failed", http.StatusInternalServerError)
		return
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, http.MaxBytesReader(w, r.Body, 16<<30))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		http.Error(w, "invalid upload", http.StatusBadRequest)
		return
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		http.Error(w, "cache publish failed", http.StatusInternalServerError)
		return
	}
	_ = n // The upload response has no body; Content-Length describes requests only.
	w.WriteHeader(http.StatusCreated)
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

func (s *cacheServer) cacheInfo(w http.ResponseWriter, r *http.Request) {
	// Store paths remain relative to the cache root, matching the upstream key space.
	w.Header().Set("Content-Type", "text/x nix-cache-info")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = io.WriteString(w, "StoreDir: /nix/store\nWantMassQuery: 1\nPriority: 40\n")
}

func (s *cacheServer) get(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		s.head(w, r)
		return
	}
	key, ok := safeKey(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.root, filepath.FromSlash(key))
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		if st, err := f.Stat(); err == nil {
			w.Header().Set("Content-Length", fmt.Sprint(st.Size()))
		}
		if strings.HasSuffix(key, ".narinfo") {
			w.Header().Set("Content-Type", "text/x-nix-narinfo")
		}
		_, _ = io.Copy(w, f)
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		http.Error(w, "cache read failed", http.StatusInternalServerError)
		return
	}

	for _, base := range s.upstream {
		target := *base
		target.Path = strings.TrimRight(base.Path, "/") + "/" + key
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target.String(), nil)
		if err != nil {
			continue
		}
		resp, err := s.client.Do(req)
		if err != nil {
			s.logger.Warn("upstream request failed", "upstream", base.Host, "key", key, "error", err)
			continue
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			s.logger.Warn("upstream returned status", "upstream", base.Host, "key", key, "status", resp.StatusCode)
			continue
		}
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.Header().Set("ETag", resp.Header.Get("ETag"))
		w.Header().Set("Last-Modified", resp.Header.Get("Last-Modified"))
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		if resp.ContentLength >= 0 {
			w.Header().Set("Content-Length", fmt.Sprint(resp.ContentLength))
		}
		// Cache to a temporary file and publish atomically. Stream the response to
		// both the requesting client and disk so large NARs need not fit in memory.
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			resp.Body.Close()
			http.Error(w, "cache write failed", http.StatusInternalServerError)
			return
		}
		tmp, err := os.CreateTemp(filepath.Dir(path), ".ferix-*")
		if err != nil {
			resp.Body.Close()
			http.Error(w, "cache write failed", http.StatusInternalServerError)
			return
		}
		tee := io.TeeReader(resp.Body, tmp)
		_, copyErr := io.Copy(w, tee)
		closeErr := tmp.Close()
		resp.Body.Close()
		if copyErr == nil && closeErr == nil {
			if err := os.Rename(tmp.Name(), path); err != nil {
				s.logger.Warn("publish cache entry", "key", key, "error", err)
				_ = os.Remove(tmp.Name())
			}
		} else {
			_ = os.Remove(tmp.Name())
			s.logger.Warn("cache stream incomplete", "key", key, "error", copyErr)
		}
		return
	}
	http.NotFound(w, r)
}

func (s *cacheServer) head(w http.ResponseWriter, r *http.Request) {
	// Nix clients primarily GET cache objects. HEAD follows the same lookup while
	// avoiding a body by issuing a lightweight local existence check or upstream HEAD.
	key, ok := safeKey(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if st, err := os.Stat(filepath.Join(s.root, filepath.FromSlash(key))); err == nil {
		w.Header().Set("Content-Length", fmt.Sprint(st.Size()))
		return
	}
	for _, base := range s.upstream {
		target := *base
		target.Path = strings.TrimRight(base.Path, "/") + "/" + key
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodHead, target.String(), nil)
		resp, err := s.client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			w.Header().Set("Content-Length", resp.Header.Get("Content-Length"))
			return
		}
	}
	http.NotFound(w, r)
}

func safeKey(p string) (string, bool) {
	key := strings.TrimPrefix(p, "/")
	if key == "" || strings.Contains(key, "\\") || strings.ContainsRune(key, 0) || strings.HasPrefix(key, "../") || filepath.IsAbs(key) {
		return "", false
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return key, true
}

func env(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}

func logRequests(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		logger.Info("request", "method", r.Method, "path", r.URL.Path, "duration", time.Since(start))
	})
}
