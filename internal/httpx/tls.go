package httpx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Some government servers forget to send an intermediate certificate. These
// are the missing ones. None is trusted by itself: each is accepted only if it
// chains to a root this machine already trusts.
//
//go:embed intermediates/*.pem
var intermediateFS embed.FS

// trust is the system roots plus intermediates that verify against them.
type trust struct {
	mu    sync.RWMutex
	sys   *x509.CertPool
	inter []*x509.Certificate
	pool  *x509.CertPool
}

func newTrust() (*trust, error) {
	sys, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	t := &trust{sys: sys}
	ents, err := intermediateFS.ReadDir("intermediates")
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		b, err := intermediateFS.ReadFile("intermediates/" + e.Name())
		if err != nil {
			return nil, err
		}
		blk, _ := pem.Decode(b)
		if blk == nil {
			return nil, fmt.Errorf("%s is not PEM", e.Name())
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, err
		}
		t.inter = append(t.inter, c)
	}
	t.rebuild()
	return t, nil
}

// verifyIntermediate checks that c is a CA that chains to a system root.
func (t *trust) verifyIntermediate(c *x509.Certificate) error {
	if !c.IsCA || !c.BasicConstraintsValid {
		return errors.New("not a CA certificate")
	}
	mids := x509.NewCertPool()
	for _, x := range t.inter {
		mids.AddCert(x)
	}
	_, err := c.Verify(x509.VerifyOptions{Roots: t.sys, Intermediates: mids, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	return err
}

func (t *trust) rebuild() {
	pool := t.sys.Clone()
	for _, c := range t.inter {
		// The constraint runs on every handshake that uses c, so expiry or a
		// removed root takes effect without a restart.
		pool.AddCertWithConstraint(c, func([]*x509.Certificate) error {
			t.mu.RLock()
			defer t.mu.RUnlock()
			return t.verifyIntermediate(c)
		})
	}
	t.pool = pool
}

func (t *trust) config() *tls.Config {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return &tls.Config{RootCAs: t.pool, MinVersion: tls.VersionTLS12}
}

// learn follows the issuer addresses inside a certificate the way browsers do.
// It adds only certificates that end at a system root.
func (t *trust) learn(ctx context.Context, leaf *x509.Certificate, fetch func(context.Context, string) ([]byte, error)) error {
	var found []*x509.Certificate
	cur := leaf
	for depth := 0; depth < 4; depth++ {
		if len(cur.IssuingCertificateURL) == 0 {
			return errors.New("certificate names no issuer address")
		}
		b, err := fetch(ctx, cur.IssuingCertificateURL[0])
		if err != nil {
			return err
		}
		if blk, _ := pem.Decode(b); blk != nil {
			b = blk.Bytes
		}
		up, err := x509.ParseCertificate(b)
		if err != nil {
			return err
		}
		if err := cur.CheckSignatureFrom(up); err != nil {
			return err
		}
		found = append(found, up)
		mids := x509.NewCertPool()
		for _, x := range found {
			mids.AddCert(x)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: t.sys, Intermediates: mids}); err == nil {
			t.mu.Lock()
			t.inter = append(t.inter, found...)
			t.rebuild()
			t.mu.Unlock()
			return nil
		}
		cur = up
	}
	return errors.New("no chain to a trusted root")
}

// fetchIssuer downloads an issuer certificate. These addresses are plain HTTP
// by design; what comes back is worthless unless it verifies.
func (c *Client) fetchIssuer(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("bad issuer address")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return nil, err
	}
	hc := http.Client{Transport: &http.Transport{DialContext: c.dial, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("issuer certificate: HTTP %d", res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, 64<<10))
}
