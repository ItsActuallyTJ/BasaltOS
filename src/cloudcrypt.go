package main

// Encryption for cloud backups. The storage company only ever sees noise:
// each file is sealed on this machine with AES-256-GCM, under a key derived
// from the person's recovery key, before a byte leaves it.
//
// The format seals the file in chunks, so a backup of many gigabytes never
// has to fit in memory, and any chunk can be made again on its own, which is
// how an upload part can be read twice (once to sign, once to send) without
// a second copy on disk. Each chunk's nonce holds its number and whether it
// is the last, so chunks can't be swapped, dropped or cut off unnoticed.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"sync"
)

const (
	sealMagic   = "BASALTSEAL1\x00" // 12 bytes
	sealChunk   = 1 << 20           // plaintext per chunk
	sealTag     = 16
	sealSalt    = 32
	sealPrefix  = 7 // nonce bytes chosen per file; 4 more count chunks, 1 marks the last
	sealHeader  = len(sealMagic) + sealSalt + sealPrefix
	recoveryLen = 32 // bytes of key in a recovery key, before its check bytes
)

var errSeal = errors.New("this backup can't be opened with this recovery key, or it was damaged")

// sealKey derives the key for one file from the recovery key and the file's salt.
func sealKey(master, salt []byte) (cipher.AEAD, error) {
	k, err := hkdf.Key(sha256.New, master, salt, "BasaltOS backup v1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealNonce(prefix []byte, i uint32, last bool) []byte {
	n := make([]byte, 12)
	copy(n, prefix)
	binary.BigEndian.PutUint32(n[sealPrefix:], i)
	if last {
		n[11] = 1
	}
	return n
}

// sealedSize is how big a file of n bytes is once sealed.
func sealedSize(n int64) int64 {
	chunks := max((n+sealChunk-1)/sealChunk, 1)
	return int64(sealHeader) + n + chunks*sealTag
}

// sealer is a sealed view of a plain file. It is an io.ReaderAt, so any part
// of the sealed file can be read, as often as needed, and always comes out
// the same.
type sealer struct {
	plain  io.ReaderAt
	size   int64 // of the plain file
	header []byte
	aead   cipher.AEAD
	chunks int64

	mu    sync.Mutex
	at    int64 // the chunk in buf, or -1
	buf   []byte
	plbuf []byte
}

func newSealer(master []byte, plain io.ReaderAt, size int64) (*sealer, error) {
	header := make([]byte, sealHeader)
	copy(header, sealMagic)
	if _, err := rand.Read(header[len(sealMagic):]); err != nil {
		return nil, err
	}
	aead, err := sealKey(master, header[len(sealMagic):len(sealMagic)+sealSalt])
	if err != nil {
		return nil, err
	}
	if size/sealChunk >= 1<<32 {
		return nil, errors.New("this backup is too big to seal")
	}
	return &sealer{plain: plain, size: size, header: header, aead: aead, chunks: max((size+sealChunk-1)/sealChunk, 1), at: -1}, nil
}

func (s *sealer) Size() int64 { return sealedSize(s.size) }

func (s *sealer) chunk(i int64) ([]byte, error) {
	if s.at == i {
		return s.buf, nil
	}
	n := min(int64(sealChunk), s.size-i*sealChunk)
	if cap(s.plbuf) < sealChunk {
		s.plbuf = make([]byte, sealChunk)
	}
	pt := s.plbuf[:n]
	if _, err := s.plain.ReadAt(pt, i*sealChunk); err != nil && !(errors.Is(err, io.EOF) && n == 0) {
		return nil, err
	}
	nonce := sealNonce(s.header[len(sealMagic)+sealSalt:], uint32(i), i == s.chunks-1)
	s.buf = s.aead.Seal(s.buf[:0], nonce, pt, s.header)
	s.at = i
	return s.buf, nil
}

func (s *sealer) ReadAt(p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	total, n := s.Size(), 0
	for len(p) > 0 && off < total {
		var src []byte
		if off < int64(sealHeader) {
			src = s.header[off:]
		} else {
			rel := off - int64(sealHeader)
			i := rel / (sealChunk + sealTag)
			c, err := s.chunk(i)
			if err != nil {
				return n, err
			}
			src = c[rel%(sealChunk+sealTag):]
		}
		k := copy(p, src)
		p, off, n = p[k:], off+int64(k), n+k
	}
	if len(p) > 0 {
		return n, io.EOF
	}
	return n, nil
}

// unseal reads a sealed file from r and writes the plain file to w. It stops
// at the first sign of a wrong key, damage, or a file cut short.
func unseal(master []byte, r io.Reader, w io.Writer) error {
	header := make([]byte, sealHeader)
	if _, err := io.ReadFull(r, header); err != nil || string(header[:len(sealMagic)]) != sealMagic {
		return errSeal
	}
	aead, err := sealKey(master, header[len(sealMagic):len(sealMagic)+sealSalt])
	if err != nil {
		return err
	}
	prefix := header[len(sealMagic)+sealSalt:]
	buf := make([]byte, sealChunk+sealTag+1) // one byte more shows whether another chunk follows
	have := 0
	for i := uint32(0); ; i++ {
		n, err := io.ReadFull(r, buf[have:])
		have += n
		last := err != nil // short: nothing more to come
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return err
		}
		size := min(have, sealChunk+sealTag)
		if size < sealTag {
			return errSeal
		}
		pt, err := aead.Open(nil, sealNonce(prefix, i, last), buf[:size], header)
		if err != nil {
			return errSeal
		}
		if _, err := w.Write(pt); err != nil {
			return err
		}
		if last {
			return nil
		}
		have = copy(buf, buf[size:have])
		if i == ^uint32(0) {
			return errSeal
		}
	}
}

// ---- Recovery keys -----------------------------------------------------------

// A recovery key is 32 random bytes and 2 check bytes, written in groups of
// four letters and digits so a person can copy it from paper.
var recoveryEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

func newRecoveryKey() ([]byte, string, error) {
	k := make([]byte, recoveryLen)
	if _, err := rand.Read(k); err != nil {
		return nil, "", err
	}
	return k, recoveryText(k), nil
}

func recoveryText(k []byte) string {
	sum := sha256.Sum256(k)
	s := recoveryEnc.EncodeToString(append(append([]byte{}, k...), sum[:2]...))
	var groups []string
	for len(s) > 0 {
		n := min(4, len(s))
		groups = append(groups, s[:n])
		s = s[n:]
	}
	return "BASALT-" + strings.Join(groups, "-")
}

// parseRecoveryKey reads a key back as typed or pasted, in any case, with or
// without its dashes and spaces.
func parseRecoveryKey(s string) ([]byte, error) {
	s = strings.ToUpper(strings.Join(strings.Fields(s), ""))
	s = strings.TrimPrefix(strings.ReplaceAll(s, "-", ""), "BASALT")
	b, err := recoveryEnc.DecodeString(s)
	if err != nil || len(b) != recoveryLen+2 {
		return nil, errors.New("That isn't a whole recovery key. It starts with BASALT- and has 14 groups of letters and numbers.")
	}
	sum := sha256.Sum256(b[:recoveryLen])
	if b[recoveryLen] != sum[0] || b[recoveryLen+1] != sum[1] {
		return nil, errors.New("That recovery key has a typo in it. Check each group against the one you saved.")
	}
	return b[:recoveryLen], nil
}
