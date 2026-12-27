package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"runtime"
	"sync"
)

// Backups are compressed on several cores (#111), so a running server's
// saving is off for less time. Each block of the archive becomes its own
// gzip member; a gzip file of several members is one file to any gzip
// reader, Go's included, so every version of BasaltOS restores it, and the
// checksum still covers the whole file as written. Some cores stay free for
// the games, and memory stays bounded: a few blocks in flight at most.

const gzipBlock = 1 << 20

// gzipWorkers is how many cores compress: half, at most four.
func gzipWorkers() int { return min(max(runtime.NumCPU()/2, 1), 4) }

// newBackupGzip is the compressor for a backup. On a machine with fewer than
// four cores there's nothing to spare for the games, and handing blocks
// around costs about a tenth, so it stays on one.
func newBackupGzip(out io.Writer) io.WriteCloser {
	if n := gzipWorkers(); n >= 2 {
		return newParallelGzip(out, gzip.BestSpeed, n)
	}
	w, _ := gzip.NewWriterLevel(out, gzip.BestSpeed)
	return &onceCloser{WriteCloser: w}
}

// onceCloser lets a Close be deferred for errors and called again at the end.
type onceCloser struct {
	io.WriteCloser
	closed bool
	err    error
}

func (c *onceCloser) Close() error {
	if !c.closed {
		c.closed, c.err = true, c.WriteCloser.Close()
	}
	return c.err
}

type parallelGzip struct {
	out     io.Writer
	level   int
	buf     []byte
	queue   chan chan *bytes.Buffer // results, in the order they must be written
	written chan struct{}           // closed when everything is written
	mu      sync.Mutex
	err     error
	any     bool
	closed  bool
	writers sync.Pool // *gzip.Writer
	outs    sync.Pool // *bytes.Buffer
}

func newParallelGzip(out io.Writer, level, workers int) *parallelGzip {
	z := &parallelGzip{out: out, level: level, buf: make([]byte, 0, gzipBlock),
		queue: make(chan chan *bytes.Buffer, workers), written: make(chan struct{})}
	go z.writeInOrder()
	return z
}

func (z *parallelGzip) failed() error {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.err
}

func (z *parallelGzip) writeInOrder() {
	defer close(z.written)
	for res := range z.queue {
		b := <-res
		if z.failed() == nil {
			if _, err := z.out.Write(b.Bytes()); err != nil {
				z.mu.Lock()
				z.err = err
				z.mu.Unlock()
			}
		}
		b.Reset()
		z.outs.Put(b)
	}
}

// send compresses the block on its own goroutine. The queue holds as many as
// there are workers, so a full queue makes the caller wait.
func (z *parallelGzip) send(block []byte) {
	res := make(chan *bytes.Buffer, 1)
	z.queue <- res
	z.any = true
	go func() {
		b, _ := z.outs.Get().(*bytes.Buffer)
		if b == nil {
			b = bytes.NewBuffer(make([]byte, 0, gzipBlock+gzipBlock/64+64))
		}
		w, _ := z.writers.Get().(*gzip.Writer)
		if w == nil {
			w, _ = gzip.NewWriterLevel(b, z.level)
		} else {
			w.Reset(b)
		}
		w.Write(block)
		w.Close()
		z.writers.Put(w) // a compressor is large to make, so they're kept
		res <- b
	}()
}

func (z *parallelGzip) Write(p []byte) (int, error) {
	if err := z.failed(); err != nil {
		return 0, err
	}
	n := len(p)
	for len(p) > 0 {
		c := copy(z.buf[len(z.buf):cap(z.buf)], p)
		z.buf, p = z.buf[:len(z.buf)+c], p[c:]
		if len(z.buf) == cap(z.buf) {
			z.send(z.buf)
			z.buf = make([]byte, 0, gzipBlock)
		}
	}
	return n, nil
}

// Close writes what's left, at least one member so even an empty archive
// is a valid gzip file, and waits until all of it is written. Closing again
// does nothing, so it can be deferred for the ways out on an error.
func (z *parallelGzip) Close() error {
	if z.closed {
		return z.failed()
	}
	z.closed = true
	if len(z.buf) > 0 || !z.any {
		z.send(z.buf)
	}
	close(z.queue)
	<-z.written
	return z.failed()
}
