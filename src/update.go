package main

import (
	"cmp"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Updates over the network. A release carries the compressed system image,
// the updater (the installer, which runs from memory), and a manifest naming
// both with their checksums. The manifest is signed in the release workflow
// with a key only the project holds, and a box installs nothing whose
// manifest doesn't verify against updatePublicKey.

const (
	manifestName  = "basaltos-update.json"
	signatureName = "basaltos-update.json.sig"
)

// Machines of another architecture, such as a Raspberry Pi (#44), will
// need their own image. Their description goes under its own name, so a box
// from any release, which looks only for the names above, never sees it;
// and the description says which architecture it is for, so a box refuses
// one for another. Releases so far are for amd64 and don't say.
func manifestFor(arch string) (manifest, signature string) {
	if arch == "amd64" {
		return manifestName, signatureName
	}
	return "basaltos-update-" + arch + ".json", "basaltos-update-" + arch + ".json.sig"
}

type UpdateFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type UpdateManifest struct {
	Version string     `json:"version"`
	Arch    string     `json:"arch,omitempty"` // Go's name for it; empty means amd64
	Image   UpdateFile `json:"image"`          // the system image, compressed with zstd
	Raw     UpdateFile `json:"raw"`            // what the image unpacks to; Name unused
	Updater UpdateFile `json:"updater"`        // a UKI that boots into the updater
}

func parsePublicKey(p string) (ed25519.PublicKey, error) {
	b, _ := pem.Decode([]byte(p))
	if b == nil {
		return nil, errors.New("no update signing key is built in")
	}
	k, err := x509.ParsePKIXPublicKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	pub, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("the update signing key is not ed25519")
	}
	return pub, nil
}

// verifyManifest checks the signature and reads the manifest.
func verifyManifest(pub ed25519.PublicKey, body, sig []byte) (*UpdateManifest, error) {
	s, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || !ed25519.Verify(pub, body, s) {
		return nil, errors.New("the update's signature is not valid, so it was ignored")
	}
	var m UpdateManifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	if m.Version == "" || m.Image.Name == "" || m.Updater.Name == "" || m.Raw.Size == 0 ||
		len(m.Image.SHA256) != 64 || len(m.Updater.SHA256) != 64 || len(m.Raw.SHA256) != 64 {
		return nil, errors.New("the update's description is incomplete")
	}
	for _, n := range []string{m.Image.Name, m.Updater.Name} {
		if n != filepath.Base(n) || strings.HasPrefix(n, ".") {
			return nil, errors.New("the update names a file oddly")
		}
	}
	if arch := cmp.Or(m.Arch, "amd64"); arch != runtime.GOARCH {
		return nil, fmt.Errorf("this update is for %s machines, not this one", arch)
	}
	return &m, nil
}

// ---- Versions ------------------------------------------------------------

// newerVersion reports whether a is a later release than b. Versions look
// like 0.4.0 or 0.4.1-rc2; a test version sorts before its release.
func newerVersion(a, b string) bool { return compareVersions(a, b) > 0 }

func compareVersions(a, b string) int {
	a, b = strings.TrimPrefix(a, "v"), strings.TrimPrefix(b, "v")
	an, ap, _ := strings.Cut(a, "-")
	bn, bp, _ := strings.Cut(b, "-")
	if c := compareDotted(an, bn); c != 0 {
		return c
	}
	switch {
	case ap == bp:
		return 0
	case ap == "":
		return 1
	case bp == "":
		return -1
	}
	return compareDotted(ap, bp)
}

// compareDotted compares part by part, numbers as numbers, and a number
// inside a word too, so rc10 comes after rc9.
func compareDotted(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(as), len(bs)); i++ {
		x, y := "", ""
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		xw, xn := splitNumber(x)
		yw, yn := splitNumber(y)
		if xw != yw {
			return strings.Compare(xw, yw)
		}
		if xn != yn {
			if xn < yn {
				return -1
			}
			return 1
		}
	}
	return 0
}

func splitNumber(s string) (string, int) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(s[i:])
	return s[:i], n
}

// ---- Signing, in the release workflow -------------------------------------

// runUpdateSign writes the manifest and its signature for a release:
//
//	basalt update-sign -version 0.4.0 -image build/x.raw.zst -raw build/basaltos.raw -updater build/x.efi -out build
//
// The private key comes in BASALT_UPDATE_KEY as PEM, the way openssl writes it.
func runUpdateSign(args []string) error {
	fs := flag.NewFlagSet("update-sign", flag.ExitOnError)
	ver := fs.String("version", "", "the version being released")
	image := fs.String("image", "", "the compressed system image")
	raw := fs.String("raw", "", "the system image before compression")
	updater := fs.String("updater", "", "the updater UKI")
	out := fs.String("out", ".", "where to write the manifest and signature")
	arch := fs.String("arch", "amd64", "the machines the image is for, as Go names them")
	_ = fs.Parse(args)
	if *ver == "" || *image == "" || *raw == "" || *updater == "" {
		return errors.New("usage: basalt update-sign -version V -image F.zst -raw F.raw -updater F.efi [-out DIR]")
	}
	b, _ := pem.Decode([]byte(os.Getenv("BASALT_UPDATE_KEY")))
	if b == nil {
		return errors.New("BASALT_UPDATE_KEY holds no PEM key")
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return err
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		return errors.New("BASALT_UPDATE_KEY is not an ed25519 key")
	}
	// Boxes only trust the built-in key. Signing with another would make an
	// update nobody can install, so stop here instead.
	if pub, err := parsePublicKey(updatePublicKey); err != nil {
		return fmt.Errorf("the built-in public key: %w", err)
	} else if !pub.Equal(priv.Public()) {
		return errors.New("BASALT_UPDATE_KEY doesn't match the public key in src/update_key.go")
	}
	m := UpdateManifest{Version: *ver}
	if *arch != "amd64" {
		m.Arch = *arch // amd64 leaves it out, as every release before did
	}
	for _, f := range []struct {
		path string
		into *UpdateFile
	}{{*image, &m.Image}, {*raw, &m.Raw}, {*updater, &m.Updater}} {
		if *f.into, err = describeFile(f.path); err != nil {
			return err
		}
	}
	m.Raw.Name = ""
	body, sig := signManifest(priv, m)
	mName, sName := manifestFor(*arch)
	if err := os.WriteFile(filepath.Join(*out, mName), body, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(*out, sName), sig, 0o644)
}

func signManifest(priv ed25519.PrivateKey, m UpdateManifest) (body, sig []byte) {
	body, _ = json.MarshalIndent(m, "", "  ")
	return body, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, body)) + "\n")
}

func describeFile(path string) (UpdateFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return UpdateFile{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return UpdateFile{}, err
	}
	return UpdateFile{Name: filepath.Base(path), Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}
