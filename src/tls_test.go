package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOwnCertificate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	now := time.Now()
	c, err := ownCertificate(dir, "basalt", now)
	if err != nil {
		t.Fatal(err)
	}
	leaf := c.Leaf
	if leaf.Subject.CommonName != "basalt.local" || !strings.Contains(strings.Join(leaf.DNSNames, " "), "basalt.local") {
		t.Errorf("names %v %v", leaf.Subject.CommonName, leaf.DNSNames)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "self.key")); fi.Mode().Perm() != 0o600 {
		t.Errorf("the key can be read by others: %v", fi.Mode())
	}
	again, err := ownCertificate(dir, "basalt", now.Add(24*time.Hour))
	if err != nil || again.Leaf.SerialNumber.Cmp(leaf.SerialNumber) != 0 {
		t.Errorf("a good certificate was replaced: %v", err)
	}
	late, err := ownCertificate(dir, "basalt", leaf.NotAfter.Add(-10*24*time.Hour))
	if err != nil || late.Leaf.SerialNumber.Cmp(leaf.SerialNumber) == 0 {
		t.Errorf("a certificate about to run out was kept: %v", err)
	}
}

// handshake connects to c over an in-memory pipe and returns the certificate
// the server presented for name.
func handshake(t *testing.T, c *Certs, name string) *x509.Certificate {
	t.Helper()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() { _ = tls.Server(b, c.tlsConfig()).Handshake() }()
	cl := tls.Client(a, &tls.Config{ServerName: name, InsecureSkipVerify: true})
	if err := cl.Handshake(); err != nil {
		t.Fatal(err)
	}
	return cl.ConnectionState().PeerCertificates[0]
}

// testCert makes a certificate for name, as Tailscale would hand out.
func testCert(t *testing.T, name string, until time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: until}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
}

func TestCertificateChoice(t *testing.T) {
	ts, _ := fakeTailscale(t)
	c, err := newCerts(ts.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := handshake(t, c, "192.168.4.60"); !strings.HasSuffix(got.Subject.CommonName, ".local") {
		t.Errorf("the network got %s", got.Subject.CommonName)
	}

	// Tailscale off: nothing is asked for.
	var tried time.Time
	now := time.Now()
	c.refreshTailscale(context.Background(), ts, &tried, now)
	if name, _ := c.secureName(); name != "" || !tried.IsZero() {
		t.Error("asked for a certificate without Tailscale")
	}

	// Connected, but HTTPS certificates are off in the tailnet.
	if err := ts.join("tskey-auth-kXYZ123-ABCDEFGHIJKLMNOP", "mc"); err != nil {
		t.Fatal(err)
	}
	waitTailscale(t, ts)
	certFail := true
	inner := ts.cli
	var asked []string
	ts.cli = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] != "cert" {
			return inner(ctx, args...)
		}
		asked = args
		if certFail {
			return []byte("500 Internal Server Error: your Tailscale account does not support getting TLS certs; HTTPS is not enabled"), errors.New("exit status 1")
		}
		cp, kp := testCert(t, "mc.tail1234.ts.net", time.Now().Add(90*24*time.Hour))
		for _, a := range args {
			if p, ok := strings.CutPrefix(a, "--cert-file="); ok {
				os.WriteFile(p, cp, 0o644)
			}
			if p, ok := strings.CutPrefix(a, "--key-file="); ok {
				os.WriteFile(p, kp, 0o600)
			}
		}
		return nil, nil
	}
	c.refreshTailscale(context.Background(), ts, &tried, now)
	if _, problem := c.secureName(); !strings.Contains(problem, "turn on HTTPS certificates") {
		t.Errorf("got %q", problem)
	}
	if asked[len(asked)-1] != "mc.tail1234.ts.net" {
		t.Errorf("asked for %v", asked)
	}
	// It doesn't ask again within the hour.
	asked = nil
	c.refreshTailscale(context.Background(), ts, &tried, now.Add(10*time.Minute))
	if asked != nil {
		t.Error("asked again too soon")
	}

	// Turned on: the ts.net name gets the real certificate, the rest the machine's own.
	certFail = false
	c.refreshTailscale(context.Background(), ts, &tried, now.Add(61*time.Minute))
	if name, problem := c.secureName(); name != "mc.tail1234.ts.net" || problem != "" {
		t.Errorf("got %q %q", name, problem)
	}
	if got := handshake(t, c, "mc.tail1234.ts.net"); got.Subject.CommonName != "mc.tail1234.ts.net" {
		t.Errorf("the ts.net name got %s", got.Subject.CommonName)
	}
	if got := handshake(t, c, "basalt.local"); !strings.HasSuffix(got.Subject.CommonName, ".local") {
		t.Errorf("basalt.local got %s", got.Subject.CommonName)
	}

	// Left Tailscale: the certificate goes too.
	if err := ts.leave(); err != nil {
		t.Fatal(err)
	}
	c.refreshTailscale(context.Background(), ts, &tried, now.Add(2*time.Hour))
	if name, _ := c.secureName(); name != "" {
		t.Errorf("still serving %s after leaving", name)
	}
}

func TestTailscaleCertNameChecked(t *testing.T) {
	ts, _ := fakeTailscale(t)
	for _, bad := range []string{"--help", "mc.example.com", "a b.ts.net", "-x.ts.net"} {
		if _, err := ts.certificate(context.Background(), bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// Joining Tailscale gets the certificate at once, not at the next check.
func TestCertificateRightAfterJoining(t *testing.T) {
	ts, f := fakeTailscale(t)
	_ = f
	c, err := newCerts(ts.cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts.changed = c.poke
	inner := ts.cli
	ts.cli = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] != "cert" {
			return inner(ctx, args...)
		}
		cp, kp := testCert(t, "mc.tail1234.ts.net", time.Now().Add(90*24*time.Hour))
		for _, a := range args {
			if p, ok := strings.CutPrefix(a, "--cert-file="); ok {
				os.WriteFile(p, cp, 0o644)
			}
			if p, ok := strings.CutPrefix(a, "--key-file="); ok {
				os.WriteFile(p, kp, 0o600)
			}
		}
		return nil, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.keepTailscaleCert(ctx, ts)
	time.Sleep(50 * time.Millisecond) // its first look finds Tailscale off
	if err := ts.join("tskey-auth-kXYZ123-ABCDEFGHIJKLMNOP", "mc"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if name, _ := c.secureName(); name == "mc.tail1234.ts.net" {
			return
		}
	}
	t.Fatal("no certificate right after joining")
}
