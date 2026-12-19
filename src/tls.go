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
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The web page is also served over HTTPS, so the password and the sign-in
// cookie don't cross the home network in the clear. On the network itself
// the certificate is one this machine makes, which browsers warn about once.
// Over Tailscale, with HTTPS certificates turned on for the tailnet, it is a
// real one for the machine's ts.net name, which browsers trust.

// machineDNSName is a Tailscale name, checked before it goes on a command line.
var machineDNSName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*\.ts\.net$`)

type Certs struct {
	dir string // where the machine's own certificate is kept

	mu      sync.Mutex
	self    *tls.Certificate
	ts      *tls.Certificate
	tsName  string
	tsUntil time.Time
	tsErr   string

	kick chan struct{} // look again now, for example right after joining Tailscale
}

func newCerts(cfg Config) (*Certs, error) {
	c := &Certs{dir: filepath.Join(cfg.DataDir, "system", "tls"), kick: make(chan struct{}, 1)}
	host, _ := os.Hostname()
	self, err := ownCertificate(c.dir, host, time.Now())
	if err != nil {
		return nil, err
	}
	c.self = self
	return c, nil
}

// get picks the certificate for a connection: Tailscale's for its name, the
// machine's own for everything else.
func (c *Certs) get(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ts != nil && strings.EqualFold(strings.TrimSuffix(hello.ServerName, "."), c.tsName) {
		return c.ts, nil
	}
	return c.self, nil
}

func (c *Certs) tlsConfig() *tls.Config {
	return &tls.Config{GetCertificate: c.get, MinVersion: tls.VersionTLS12}
}

// secureName is the ts.net name browsers trust, once there is a certificate
// for it, and otherwise why not.
func (c *Certs) secureName() (name, problem string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ts != nil {
		return c.tsName, ""
	}
	return "", c.tsErr
}

// ownCertificate loads the machine's own certificate, or makes a new one when
// there is none or it runs out within a month.
func ownCertificate(dir, host string, now time.Time) (*tls.Certificate, error) {
	certFile, keyFile := filepath.Join(dir, "self.crt"), filepath.Join(dir, "self.key")
	if c, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil && c.Leaf != nil && now.Add(30*24*time.Hour).Before(c.Leaf.NotAfter) {
		return &c, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if host == "" {
		host = "basalt"
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host + ".local", Organization: []string{"BasaltOS on this machine"}},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{host + ".local", host, "localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, err
	}
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	return &c, err
}

// poke makes keepTailscaleCert look again now, and ask Tailscale even if it
// asked less than an hour ago.
func (c *Certs) poke() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// keepTailscaleCert fetches a certificate for the machine's ts.net name while
// Tailscale is connected, and renews it well before it runs out.
func (c *Certs) keepTailscaleCert(ctx context.Context, ts *Tailscale) {
	if ts.cfg.Dev {
		return
	}
	// Checking is one quick question to Tailscale when nothing has changed,
	// so it runs often: right after a restart Tailscale takes a moment to connect.
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	var tried time.Time
	for {
		c.refreshTailscale(ctx, ts, &tried, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.kick:
			tried = time.Time{}
		}
	}
}

func (c *Certs) refreshTailscale(ctx context.Context, ts *Tailscale, tried *time.Time, now time.Time) {
	v := ts.status()
	c.mu.Lock()
	have, name, until := c.ts != nil, c.tsName, c.tsUntil
	c.mu.Unlock()
	if v.State != "connected" || v.DNSName == "" {
		if v.State == "off" {
			c.mu.Lock()
			c.ts, c.tsName, c.tsErr = nil, "", ""
			c.mu.Unlock()
		}
		return
	}
	if have && name == v.DNSName && now.Add(30*24*time.Hour).Before(until) {
		return
	}
	if now.Sub(*tried) < time.Hour { // asking fails the same way until the tailnet's settings change
		return
	}
	*tried = now
	cert, err := ts.certificate(ctx, v.DNSName)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.tsErr = err.Error()
		log.Printf("tailscale certificate: %v", err)
		return
	}
	c.ts, c.tsName, c.tsUntil, c.tsErr = cert, v.DNSName, cert.Leaf.NotAfter, ""
}

// certificate asks Tailscale for a certificate for the machine's ts.net name.
func (t *Tailscale) certificate(ctx context.Context, name string) (*tls.Certificate, error) {
	if !machineDNSName.MatchString(name) {
		return nil, errors.New("unexpected name " + name)
	}
	dir := filepath.Join(t.dir(), "certs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	certFile, keyFile := filepath.Join(dir, "web.crt"), filepath.Join(dir, "web.key")
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if out, err := t.cli(ctx, "cert", "--cert-file="+certFile, "--key-file="+keyFile, name); err != nil {
		if strings.Contains(strings.ToLower(string(out)), "not enabled") || strings.Contains(strings.ToLower(string(out)), "https") {
			return nil, errors.New("To get a secure address browsers trust, turn on HTTPS certificates in the Tailscale admin console, under DNS.")
		}
		return nil, explainTailscale(out, err)
	}
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return &c, nil
}
