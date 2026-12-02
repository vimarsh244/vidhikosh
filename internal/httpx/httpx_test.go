package httpx

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func client(t *testing.T, private bool) *Client {
	t.Helper()
	c, err := New(Options{UserAgent: "Vidhikosh/test", AllowPrivate: private, Delay: 50 * time.Millisecond, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOneAtATimeWithDelay(t *testing.T) {
	var now, most, n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		if r.UserAgent() != "Vidhikosh/test" {
			t.Errorf("user agent %q", r.UserAgent())
		}
		x := now.Add(1)
		for m := most.Load(); x > m && !most.CompareAndSwap(m, x); m = most.Load() {
		}
		time.Sleep(10 * time.Millisecond)
		now.Add(-1)
		n.Add(1)
	}))
	defer srv.Close()
	c := client(t, true)
	start := time.Now()
	done := make(chan error)
	for range 5 {
		go func() { _, err := c.Session().Get(context.Background(), srv.URL); done <- err }()
	}
	for range 5 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if most.Load() != 1 || n.Load() != 5 {
		t.Fatalf("%d at once, %d total", most.Load(), n.Load())
	}
	if d := time.Since(start); d < 4*60*time.Millisecond {
		t.Fatalf("too fast: %s", d)
	}
}

func TestRobots(t *testing.T) {
	r := parseRobots("User-agent: *\nDisallow: /private\nAllow: /private/open\nDisallow: /*.zip$\n\nUser-agent: other\nDisallow: /\n", "vidhikosh")
	for p, want := range map[string]bool{"/": true, "/private/x": false, "/private/open/x": true, "/a/b.zip": false, "/a/b.zip?x": true} {
		if got := r.allowed(p); got != want {
			t.Errorf("%s: %v", p, got)
		}
	}
	r = parseRobots("User-agent: *\nDisallow: /\nUser-agent: Vidhikosh\nDisallow: /x\n", "vidhikosh")
	if !r.allowed("/a") || r.allowed("/x") {
		t.Error("own group ignored")
	}
	r = parseRobots("User-agent: *\nDisallow:\nDisallow: /js\n", "vidhikosh")
	if !r.allowed("/a") || r.allowed("/js/x") {
		t.Error("empty disallow handled wrongly")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("User-agent: *\nDisallow: /no"))
		}
	}))
	defer srv.Close()
	if _, err := client(t, true).Session().Get(context.Background(), srv.URL+"/no"); !errors.Is(err, ErrRobots) {
		t.Fatal(err)
	}
}

func TestPrivateAddressesRefused(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	_, err := client(t, false).Session().Get(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("connected to loopback")
	}
	for _, a := range []string{"10.0.0.1", "127.0.0.1", "169.254.169.254", "100.64.1.1", "::1", "fe80::1", "fd00::1", "0.0.0.0", "::ffff:10.0.0.1"} {
		if PublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s counted as public", a)
		}
	}
	if !PublicAddr(netip.MustParseAddr("164.100.1.1")) {
		t.Error("public address refused")
	}
}

func cert(t *testing.T, tmpl, parent *x509.Certificate, pk, signer *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	b, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &pk.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(b)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func key() *ecdsa.PrivateKey { k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader); return k }

// A server that omits its intermediate verifies only when that intermediate
// chains to a trusted root, and never for another host name.
func TestMissingIntermediate(t *testing.T) {
	ca := func(n string) *x509.Certificate {
		return &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: n}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	}
	rk, ik, lk := key(), key(), key()
	root := cert(t, ca("root"), ca("root"), rk, rk)
	inter := cert(t, ca("inter"), root, ik, rk)
	leaf := cert(t, &x509.Certificate{SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: "leaf"}, DNSNames: []string{"good.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, inter, lk, ik)
	run := func(sys *x509.CertPool, name string) error {
		tr := &trust{sys: sys, inter: []*x509.Certificate{inter}}
		tr.rebuild()
		_, err := leaf.Verify(x509.VerifyOptions{Roots: tr.config().RootCAs, DNSName: name})
		return err
	}
	good := x509.NewCertPool()
	good.AddCert(root)
	if err := run(good, "good.test"); err != nil {
		t.Errorf("valid chain refused: %v", err)
	}
	if err := run(good, "evil.test"); err == nil {
		t.Error("wrong host name accepted")
	}
	if err := run(x509.NewCertPool(), "good.test"); err == nil {
		t.Error("intermediate acted as a root")
	}
	// Learning refuses a chain that does not end at a known root.
	tr := &trust{sys: x509.NewCertPool()}
	tr.rebuild()
	leaf.IssuingCertificateURL = []string{"x"}
	if err := tr.learn(context.Background(), leaf, func(context.Context, string) ([]byte, error) { return inter.Raw, nil }); err == nil {
		t.Error("learned an untrusted chain")
	}
	tr = &trust{sys: good}
	tr.rebuild()
	if err := tr.learn(context.Background(), leaf, func(context.Context, string) ([]byte, error) { return inter.Raw, nil }); err != nil {
		t.Errorf("did not learn a valid chain: %v", err)
	}
}

func TestSelfSignedRefused(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{}
	srv.StartTLS()
	defer srv.Close()
	_, err := client(t, true).Session().Get(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("accepted a self-signed certificate")
	}
}

func TestBundledIntermediatesChainToSystemRoots(t *testing.T) {
	tr, err := newTrust()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range tr.inter {
		if err := tr.verifyIntermediate(c); err != nil {
			t.Errorf("%s: %v", c.Subject.CommonName, err)
		}
	}
}

func TestLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/robots.txt" {
			w.Write([]byte(strings.Repeat("x", 1000)))
		}
	}))
	defer srv.Close()
	s := client(t, true).Session()
	s.Limit = 100
	if _, err := s.Get(context.Background(), srv.URL); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
}
