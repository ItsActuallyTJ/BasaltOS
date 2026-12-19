package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stallingBody sends a few bytes, then nothing until the request gives up,
// like a connection that stops delivering. It needs no network, because the
// image build has none.
type stallingBody struct {
	sent bool
	req  *http.Request
}

func (b *stallingBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, "partial"), nil
	}
	<-b.req.Context().Done()
	return 0, b.req.Context().Err()
}

func (b *stallingBody) Close() error { return nil }

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadStall(t *testing.T) {
	old := stallTimeout
	stallTimeout = 200 * time.Millisecond
	defer func() { stallTimeout = old }()
	oldT := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, ContentLength: 1000, Body: &stallingBody{req: r}, Request: r}, nil
	})
	defer func() { http.DefaultTransport = oldT }()

	path := filepath.Join(t.TempDir(), "server.jar")
	start := time.Now()
	err := download(t.Context(), &Artifact{URL: "https://fill-data.papermc.io/paper.jar"}, path, nil)
	if err == nil || !strings.Contains(err.Error(), "nothing arrived from fill-data.papermc.io") {
		t.Fatalf("want a stall message, got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the stall was not noticed in time")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a partial download was left behind")
	}
}

var _ io.ReadCloser = (*stallingBody)(nil)
