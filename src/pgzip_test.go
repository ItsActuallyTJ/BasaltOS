package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"math/rand"
	"testing"
	"time"
)

// What several cores write is one gzip stream to any reader, byte for byte
// what went in, whatever the size: nothing, less than a block, many blocks.
func TestParallelGzipReadsBackWhole(t *testing.T) {
	for _, n := range []int{0, 10, gzipBlock - 1, gzipBlock, 3*gzipBlock + 12345} {
		in := make([]byte, n)
		rand.New(rand.NewSource(int64(n))).Read(in[:n/2]) // half noise, half zeros
		var out bytes.Buffer
		z := newParallelGzip(&out, gzip.BestSpeed, 3)
		for p := in; len(p) > 0; { // in odd-sized pieces, as tar writes
			c := min(len(p), 7777)
			z.Write(p[:c])
			p = p[c:]
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		r, err := gzip.NewReader(&out)
		if err != nil {
			t.Fatalf("%d bytes: %v", n, err)
		}
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, in) {
			t.Errorf("%d bytes: got %d back, %v", n, len(got), err)
		}
	}
}

type failingWriter struct{ after int }

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.after--; f.after < 0 {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

// A write that fails is reported, and nothing is left waiting.
func TestParallelGzipReportsAFailedWrite(t *testing.T) {
	z := newParallelGzip(&failingWriter{after: 1}, gzip.BestSpeed, 2)
	noise := make([]byte, 5*gzipBlock)
	rand.New(rand.NewSource(1)).Read(noise)
	z.Write(noise)
	done := make(chan error, 1)
	go func() { done <- z.Close() }()
	select {
	case err := <-done:
		if err == nil || err.Error() != "disk full" {
			t.Errorf("got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close hung after a failed write")
	}
	if err := z.Close(); err == nil {
		t.Error("a second Close forgot the failure")
	}
}

// BenchmarkGzip compares one core with several, on data like a world: mostly
// region files, which are compressed already, and some text.
func BenchmarkGzip(b *testing.B) {
	data := make([]byte, 64<<20)
	rand.New(rand.NewSource(2)).Read(data[:48<<20])
	for i := 48 << 20; i < len(data); i++ {
		data[i] = "minecraft:stone level.dat players "[i%34]
	}
	b.Run("one", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		for range b.N {
			w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			w.Write(data)
			w.Close()
		}
	})
	for _, n := range []int{1, 2, 4} {
		b.Run("workers="+string(rune('0'+n)), func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			for range b.N {
				z := newParallelGzip(io.Discard, gzip.BestSpeed, n)
				for p := data; len(p) > 0; p = p[min(len(p), 32<<10):] {
					z.Write(p[:min(len(p), 32<<10)])
				}
				z.Close()
			}
		})
	}
}
