package updater

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"
)

// RevokedError says that a certificate behind a release has been revoked. The
// release must not be used, whatever its date: who has the key can write any.
type RevokedError struct {
	Release     string // tag
	Certificate string
	At          time.Time
}

func (e *RevokedError) Error() string {
	return fmt.Sprintf("release %s: certificate %s is revoked since %s", e.Release, e.Certificate, e.At.UTC().Format(time.RFC3339))
}

// revocation looks certificates up in the lists of their issuers. The links to
// the lists stand in the certificates, which have been confirmed by then.
type revocation struct {
	u      *Updater
	online bool
	lists  map[string]found
}

type found struct {
	list *x509.RevocationList
	err  error // why the list could not be refreshed
}

func (u *Updater) revocation(online bool) *revocation {
	return &revocation{u: u, online: online, lists: map[string]found{}}
}

// check looks up every certificate of a chain that ends with the root. A list
// that is missing or out of date gives a warning; what it names is revoked all
// the same.
func (r *revocation) check(ctx context.Context, release string, chain []*x509.Certificate) (warnings []Warning, err error) {
	warn := func(format string, args ...any) {
		warnings = append(warnings, Warning{WarnRevocation, fmt.Sprintf(format, args...)})
	}
	now := r.u.now()
	for i, c := range chain[:len(chain)-1] {
		var newest found
		for _, url := range c.CRLDistributionPoints {
			f, err := r.list(ctx, url, chain[i+1])
			if err != nil {
				return warnings, err
			}
			if f.list != nil {
				for _, e := range f.list.RevokedCertificateEntries {
					if e.SerialNumber.Cmp(c.SerialNumber) == 0 {
						return warnings, &RevokedError{release, describe(c), e.RevocationTime}
					}
				}
			}
			if newest.list == nil || f.list != nil && newerList(f.list, newest.list) {
				newest = f
			}
		}
		switch {
		case newest.list == nil && newest.err != nil:
			warn("no revocation list for %s: %v", describe(c), newest.err)
		case newest.list == nil:
			warn("no revocation list for %s", describe(c))
		case now.After(newest.list.NextUpdate):
			warn("the revocation list for %s is out of date since %s", describe(c), newest.list.NextUpdate.UTC().Format(time.RFC3339))
		case newest.err != nil:
			warn("the revocation list for %s could not be refreshed: %v", describe(c), newest.err)
		}
	}
	return warnings, nil
}

// list returns the stored list, or a newer one if online. It never goes back to
// an older list, which could hide a revocation.
func (r *revocation) list(ctx context.Context, url string, issuer *x509.Certificate) (found, error) {
	key := "crl/" + hash([]byte(url))
	if f, ok := r.lists[key]; ok {
		return f, nil
	}
	var f found
	data, err := r.u.store.Load(ctx, key)
	switch {
	case err == nil:
		// A stored list that does not hold is as good as none.
		f.list, f.err = parseList(data, issuer)
	case !errors.Is(err, fs.ErrNotExist):
		return f, fmt.Errorf("load %s: %w", key, err)
	}
	if r.online {
		var fresh *x509.RevocationList
		data, err := r.u.web.get(ctx, url, maxList)
		if err == nil {
			fresh, err = parseList(data.body, issuer)
		}
		f.err = err
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return f, ctx.Err()
			}
		case f.list == nil || newerList(fresh, f.list):
			f.list = fresh
			if err := r.u.save(ctx, key, data.body); err != nil {
				return f, err
			}
		case newerList(f.list, fresh):
			f.err = errors.New("the server has an older list than the one stored")
		}
	}
	r.lists[key] = f
	return f, nil
}

const maxList = 8 << 20

func parseList(data []byte, issuer *x509.Certificate) (*x509.RevocationList, error) {
	if block, _ := pem.Decode(data); block != nil && block.Type == "X509 CRL" {
		data = block.Bytes
	}
	l, err := x509.ParseRevocationList(data)
	if err != nil {
		return nil, err
	}
	if err := l.CheckSignatureFrom(issuer); err != nil {
		return nil, err
	}
	return l, nil
}

func newerList(a, b *x509.RevocationList) bool {
	if bytes.Equal(a.RawIssuer, b.RawIssuer) && a.Number != nil && b.Number != nil {
		return a.Number.Cmp(b.Number) > 0
	}
	return a.ThisUpdate.After(b.ThisUpdate)
}

func describe(c *x509.Certificate) string {
	return fmt.Sprintf("%q (serial %s)", strings.TrimSpace(c.Subject.CommonName), c.SerialNumber.Text(16))
}
