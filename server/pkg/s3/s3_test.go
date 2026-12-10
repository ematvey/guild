package s3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestMemoryStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket: %v", err)
	}
	if err := store.Put(ctx, "orgs/1/logo.png", []byte("png-bytes"), "image/png"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	size, ct, err := store.Head(ctx, "orgs/1/logo.png")
	if err != nil || size != 9 || ct != "image/png" {
		t.Fatalf("Head: size=%d ct=%q err=%v", size, ct, err)
	}
	got, err := store.Get(ctx, "orgs/1/logo.png")
	if err != nil || string(got) != "png-bytes" {
		t.Fatalf("Get: got=%q err=%v", got, err)
	}
	if err := store.Delete(ctx, "orgs/1/logo.png"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, "orgs/1/logo.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestSigV4HTTPClient(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	types := map[string]string{}
	var sawAuth bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=testkey/") || !strings.Contains(auth, "Signature=") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Amz-Date") == "" || r.Header.Get("X-Amz-Content-Sha256") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		sawAuth = true
		if r.URL.Path == "/guild" && r.Method == http.MethodPut {
			w.WriteHeader(http.StatusOK)
			return
		}
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objects[r.URL.Path] = b
			types[r.URL.Path] = r.Header.Get("Content-Type")
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			b, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", types[r.URL.Path])
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
		case http.MethodHead:
			b, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", types[r.URL.Path])
			w.Header().Set("Content-Length", "11")
			w.WriteHeader(http.StatusOK)
			_ = b
		case http.MethodDelete:
			delete(objects, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	client := NewClient(srv.URL, "guild", "testkey", "testsecret")
	if err := client.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket: %v", err)
	}
	if err := client.Put(ctx, "threads/abc/hello world.txt", []byte("hello world"), "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	size, ct, err := client.Head(ctx, "threads/abc/hello world.txt")
	if err != nil || size != 11 || ct != "text/plain" {
		t.Fatalf("Head: size=%d ct=%q err=%v", size, ct, err)
	}
	got, err := client.Get(ctx, "threads/abc/hello world.txt")
	if err != nil || string(got) != "hello world" {
		t.Fatalf("Get: got=%q err=%v", got, err)
	}
	if err := client.Delete(ctx, "threads/abc/hello world.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := client.Get(ctx, "threads/abc/hello world.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if !sawAuth {
		t.Fatal("expected SigV4 auth header")
	}
}
