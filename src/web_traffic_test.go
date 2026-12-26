package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStaticFilesAreCachedAndCompressed(t *testing.T) {
	sub, _ := fs.Sub(webFiles, "web")
	static, err := loadStatic(sub)
	if err != nil {
		t.Fatal(err)
	}
	get := func(p string, hdr ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", p, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		static.ServeHTTP(w, r)
		return w
	}
	want, _ := fs.ReadFile(sub, "app.js")

	plain := get("/app.js")
	if plain.Code != 200 || !bytes.Equal(plain.Body.Bytes(), want) || plain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain: %d %q", plain.Code, plain.Header())
	}
	if plain.Header().Get("Cache-Control") != "no-cache" || plain.Header().Get("ETag") == "" || !strings.Contains(plain.Header().Get("Content-Type"), "javascript") {
		t.Errorf("headers %q", plain.Header())
	}

	zipped := get("/app.js", "Accept-Encoding", "br, gzip")
	if zipped.Header().Get("Content-Encoding") != "gzip" || zipped.Body.Len() >= len(want) || zipped.Header().Get("ETag") == plain.Header().Get("ETag") {
		t.Fatalf("gzipped: %q, %d bytes", zipped.Header(), zipped.Body.Len())
	}
	zr, err := gzip.NewReader(zipped.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(zr); !bytes.Equal(got, want) {
		t.Error("the gzipped copy isn't the file")
	}

	if w := get("/app.js", "If-None-Match", plain.Header().Get("ETag")); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Errorf("unchanged file: %d, %d bytes", w.Code, w.Body.Len())
	}
	if w := get("/app.js", "Accept-Encoding", "gzip", "If-None-Match", zipped.Header().Get("ETag")); w.Code != http.StatusNotModified {
		t.Errorf("unchanged gzipped file: %d", w.Code)
	}
	if w := get("/app.js", "Accept-Encoding", "gzip;q=0"); w.Header().Get("Content-Encoding") != "" {
		t.Error("gzip sent to a browser that refused it")
	}
	if w := get("/"); w.Code != 200 || !strings.Contains(w.Body.String(), "<script") {
		t.Errorf("index: %d", w.Code)
	}
	if w := get("/fonts/b612-latin-400-normal.woff2", "Accept-Encoding", "gzip"); w.Header().Get("Content-Type") != "font/woff2" || w.Header().Get("Content-Encoding") != "" {
		t.Errorf("font: %q", w.Header())
	}
	if w := get("/nothing.js"); w.Code != 404 {
		t.Errorf("a missing file: %d", w.Code)
	}
}

func TestChartsGetOnlyNewSamples(t *testing.T) {
	s := &Sampler{}
	add := func(k int) {
		for i := 0; i < k; i++ {
			s.n++
			for _, l := range []*[]float64{&s.box.CPU, &s.box.Memory, &s.box.NetIn, &s.box.NetOut, &s.box.DiskIn, &s.box.DiskOut} {
				push(l, float64(s.n))
			}
		}
	}
	add(10)
	h, _, _, f := s.machineSince(0, "")
	if !f.Full || len(h.CPU) != 10 || f.Seq != 10 || f.From == "" {
		t.Fatalf("first ask: %+v, %d samples", f, len(h.CPU))
	}
	add(3)
	h, _, _, f2 := s.machineSince(f.Seq, f.From)
	if f2.Full || f2.Seq != 13 || len(h.Memory) != 3 || h.Memory[0] != 11 || h.DiskOut[2] != 13 {
		t.Fatalf("new samples: %+v, %v", f2, h.Memory)
	}
	if h, _, _, f := s.machineSince(13, f.From); f.Full || len(h.CPU) != 0 {
		t.Errorf("nothing new: %+v, %v", f, h.CPU)
	}
	if _, _, _, f := s.machineSince(13, "another run"); !f.Full {
		t.Error("a page from before a restart wasn't sent everything")
	}
	if _, _, _, f := s.machineSince(99, f.From); !f.Full {
		t.Error("a page ahead of the machine wasn't sent everything")
	}
	add(400)
	h, _, _, f3 := s.machineSince(13, f.From)
	if !f3.Full || len(h.CPU) != samplesKept || h.CPU[samplesKept-1] != 413 {
		t.Errorf("a page far behind: %+v, %d samples", f3, len(h.CPU))
	}

	// A server's series starts over when its game does.
	s.servers = map[string]*serverSample{"x": {pid: 10}}
	p := s.servers["x"]
	for i := 0; i < 5; i++ {
		push(&p.s.CPU, 1)
		push(&p.s.Memory, 2)
		p.n++
	}
	_, sf := s.serverSince("x", 0, "")
	s.servers["x"] = &serverSample{pid: 11}
	if _, f := s.serverSince("x", sf.Seq, sf.From); !f.Full || f.From == sf.From {
		t.Errorf("after the game restarted: %+v", f)
	}
	if h, f := s.serverSince("gone", 3, "x"); !f.Full || len(h.CPU) != 0 {
		t.Errorf("a server not running: %+v", f)
	}
}
