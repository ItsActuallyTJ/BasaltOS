package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"math/big"
	"strings"
	"testing"
)

func sealAll(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	s, err := newSealer(key, bytes.NewReader(plain), int64(len(plain)))
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, s.Size())
	if n, err := s.ReadAt(out, 0); err != nil || int64(n) != s.Size() {
		t.Fatalf("sealing %d bytes: %d %v", len(plain), n, err)
	}
	return out
}

func TestSealRoundTrip(t *testing.T) {
	key, _, _ := newRecoveryKey()
	for _, n := range []int{0, 1, sealChunk - 1, sealChunk, sealChunk + 1, 2*sealChunk + sealChunk/2} {
		plain := make([]byte, n)
		rand.Read(plain)
		sealed := sealAll(t, key, plain)
		if int64(len(sealed)) != sealedSize(int64(n)) {
			t.Errorf("%d: size %d, sealedSize says %d", n, len(sealed), sealedSize(int64(n)))
		}
		if n > 64 && bytes.Contains(sealed, plain[:64]) {
			t.Errorf("%d: the plain bytes show through", n)
		}
		var got bytes.Buffer
		if err := unseal(key, bytes.NewReader(sealed), &got); err != nil || !bytes.Equal(got.Bytes(), plain) {
			t.Errorf("%d bytes: %v, got %d bytes back", n, err, got.Len())
		}
	}
}

// Reading any part, in any order, gives the same bytes as reading it all:
// an upload part is read once to sign and again to send.
func TestSealerReadsAnyPartTheSame(t *testing.T) {
	key, _, _ := newRecoveryKey()
	plain := make([]byte, 3*sealChunk+12345)
	rand.Read(plain)
	s, _ := newSealer(key, bytes.NewReader(plain), int64(len(plain)))
	whole := make([]byte, s.Size())
	s.ReadAt(whole, 0)
	for i := 0; i < 200; i++ {
		o, _ := rand.Int(rand.Reader, big.NewInt(s.Size()))
		l, _ := rand.Int(rand.Reader, big.NewInt(3*sealChunk))
		off := o.Int64()
		part := make([]byte, min(l.Int64()+1, s.Size()-off))
		n, err := s.ReadAt(part, off)
		if err != nil && !errors.Is(err, io.EOF) || !bytes.Equal(part[:n], whole[off:off+int64(n)]) {
			t.Fatalf("part at %d (%d bytes) differs: %v", off, len(part), err)
		}
	}
	if n, err := s.ReadAt(make([]byte, 10), s.Size()-4); n != 4 || !errors.Is(err, io.EOF) {
		t.Errorf("reading past the end: %d %v", n, err)
	}
}

func TestUnsealRefusesTampering(t *testing.T) {
	key, _, _ := newRecoveryKey()
	other, _, _ := newRecoveryKey()
	plain := make([]byte, 3*sealChunk+100)
	rand.Read(plain)
	sealed := sealAll(t, key, plain)
	c := sealChunk + sealTag
	cases := map[string][]byte{
		"wrong key":      nil,
		"a byte flipped": append([]byte{}, sealed...),
		"last chunk cut": sealed[:sealHeader+3*c],
		"cut mid chunk":  sealed[:sealHeader+c+500],
		"chunks swapped": append(append(append(append([]byte{}, sealed[:sealHeader]...), sealed[sealHeader+c:sealHeader+2*c]...), sealed[sealHeader:sealHeader+c]...), sealed[sealHeader+2*c:]...),
		"extra appended": append(append([]byte{}, sealed...), make([]byte, 40)...),
		"header only":    sealed[:sealHeader],
		"not sealed":     []byte("PK\x03\x04 a plain zip file"),
	}
	cases["a byte flipped"][sealHeader+2*c+7] ^= 1
	for name, data := range cases {
		k := key
		if name == "wrong key" {
			k, data = other, sealed
		}
		if err := unseal(k, bytes.NewReader(data), io.Discard); !errors.Is(err, errSeal) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRecoveryKeys(t *testing.T) {
	k, text, err := newRecoveryKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "BASALT-") || strings.Count(text, "-") != 14 {
		t.Errorf("format: %s", text)
	}
	for _, typed := range []string{text, strings.ToLower(text), strings.ReplaceAll(text, "-", " "), "  " + strings.TrimPrefix(text, "BASALT-") + "\n"} {
		got, err := parseRecoveryKey(typed)
		if err != nil || !bytes.Equal(got, k) {
			t.Errorf("%q: %v", typed, err)
		}
	}
	// One wrong letter is caught.
	i := len("BASALT-") + 5
	typo := text[:i] + map[bool]string{true: "B", false: "C"}[text[i] != 'B'] + text[i+1:]
	if _, err := parseRecoveryKey(typo); err == nil || !strings.Contains(err.Error(), "typo") {
		t.Errorf("typo: %v", err)
	}
	for _, bad := range []string{"", "BASALT-ABCD", text + "-AAAA", "not a key at all"} {
		if _, err := parseRecoveryKey(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
