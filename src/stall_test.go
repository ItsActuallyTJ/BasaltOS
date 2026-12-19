package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDownloadStall(t *testing.T) {
	old := stallTimeout
	stallTimeout = 200 * time.Millisecond
	defer func() { stallTimeout = old }()
	stop := make(chan struct{})
	defer close(stop)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		select { // then nothing more, like a broken connection
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	oldT := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = oldT }()

	path := filepath.Join(t.TempDir(), "server.jar")
	start := time.Now()
	err := download(t.Context(), &Artifact{URL: srv.URL + "/paper.jar"}, path, nil)
	if err == nil || !strings.Contains(err.Error(), "nothing arrived from") {
		t.Fatalf("want a stall message, got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the stall was not noticed in time")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a partial download was left behind")
	}
}
