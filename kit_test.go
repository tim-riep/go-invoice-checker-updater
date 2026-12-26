package updater

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"
)

// All keys are made at run time. No test key is ever stored.

var now = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

const (
	testRepo  = "Someone/checks"
	commitA   = "0123456789abcdef0123456789abcdef01234567"
	commitB   = "89abcdef0123456789abcdef0123456789abcdef"
	licenseA  = "https://raw.example/x/" + commitA + "/LICENSE"
	licenseB  = "https://raw.example/x/" + commitB + "/LICENSE"
	licenseS  = "https://schema.example/license.html"
	latestURL = "https://github.com/" + testRepo + "/releases/latest/download/" + assetName
	listURL   = "https://api.github.com/repos/" + testRepo + "/releases?per_page=100&page=1"
	rootCRL   = "https://crl.example/root.crl"
	interCRL  = "https://crl.example/intermediate.crl"
)

type memStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (s *memStore) Load(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.data[key]
	if !ok {
		return nil, fmt.Errorf("%s: %w", key, fs.ErrNotExist)
	}
	return bytes.Clone(data), nil
}

func (s *memStore) Save(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = bytes.Clone(data)
	return nil
}

// fakeWeb answers from memory and remembers what was asked for.
type fakeWeb struct {
	mu       sync.Mutex
	pages    map[string][]byte
	redirect map[string]string
	asked    []string
}

func (w *fakeWeb) RoundTrip(req *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	link := req.URL.String()
	w.asked = append(w.asked, link)
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Request: req}
	body, ok := w.pages[link]
	if to := w.redirect[link]; to != "" {
		resp.StatusCode = 302
		resp.Header.Set("Location", to)
	} else if !ok {
		resp.StatusCode = 404
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// requests returns what was asked for since the last call.
func (w *fakeWeb) requests() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.asked
	w.asked = nil
	return out
}

type cert struct {
	*x509.Certificate
	key *ecdsa.PrivateKey
}

var serial int64

func issue(t testing.TB, issuer *cert, name, crl string, ca bool, from, to time.Time) *cert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial++
	c := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: from, NotAfter: to, BasicConstraintsValid: true, IsCA: ca}
	if crl != "" {
		c.CRLDistributionPoints = []string{crl}
	}
	if ca {
		c.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	} else {
		c.KeyUsage = x509.KeyUsageDigitalSignature
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}
	}
	parent, parentKey := c, key
	if issuer != nil {
		parent, parentKey = issuer.Certificate, issuer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, c, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	if c, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	return &cert{c, key}
}

func makeCRL(t testing.TB, issuer *cert, number int64, next time.Time, revoked ...*cert) []byte {
	t.Helper()
	l := &x509.RevocationList{Number: big.NewInt(number), ThisUpdate: next.AddDate(0, -4, 0), NextUpdate: next}
	for _, r := range revoked {
		l.RevokedCertificateEntries = append(l.RevokedCertificateEntries,
			x509.RevocationListEntry{SerialNumber: r.SerialNumber, RevocationTime: now})
	}
	der, err := x509.CreateRevocationList(rand.Reader, l, issuer.Certificate, issuer.key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// sign signs a release file as the update repository does.
func sign(t testing.TB, doc string, chain ...*cert) []byte {
	t.Helper()
	d := etree.NewDocument()
	if err := d.ReadFromString(doc); err != nil {
		t.Fatal(err)
	}
	var ders [][]byte
	for _, c := range chain {
		ders = append(ders, c.Raw)
	}
	ctx, err := dsig.NewSigningContext(chain[0].key, ders)
	if err != nil {
		t.Fatal(err)
	}
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	if err := ctx.SetSignatureMethod(dsig.ECDSASHA256SignatureMethod); err != nil {
		t.Fatal(err)
	}
	signature, err := ctx.ConstructSignature(d.Root(), true)
	if err != nil {
		t.Fatal(err)
	}
	value, err := child(signature, "SignatureValue")
	if err != nil {
		t.Fatal(err)
	}
	der, _ := decodeBase64(value.Text())
	var s struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &s); err != nil {
		t.Fatal(err)
	}
	raw := append(s.R.FillBytes(make([]byte, 32)), s.S.FillBytes(make([]byte, 32))...)
	value.SetText(base64.StdEncoding.EncodeToString(raw))
	d.Root().AddChild(signature)
	out, err := d.WriteToBytes()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// kit is an instance with everything around it.
type kit struct {
	*Updater
	t                   *testing.T
	store               *memStore
	web                 *fakeWeb
	clock               *time.Time
	root, inter, signer *cert
	tags                []string
}

func newKit(t *testing.T) *kit {
	k := &kit{t: t, store: &memStore{data: map[string][]byte{}},
		web: &fakeWeb{pages: map[string][]byte{}, redirect: map[string]string{}}}
	k.root = issue(t, nil, "root", "", true, now.AddDate(-1, 0, 0), now.AddDate(9, 0, 0))
	k.inter = issue(t, k.root, "intermediate", rootCRL, true, now.AddDate(-1, 0, 0), now.AddDate(2, 0, 0))
	k.signer = issue(t, k.inter, "signer", interCRL, false, now.AddDate(0, -1, 0), now.AddDate(0, 2, 0))
	k.web.pages[rootCRL] = makeCRL(t, k.root, 1, now.AddDate(1, 0, 0))
	k.web.pages[interCRL] = makeCRL(t, k.inter, 1, now.AddDate(1, 0, 0))
	k.web.pages[licenseA] = []byte("the licence")
	k.web.pages[licenseB] = []byte("the licence")
	k.web.pages[licenseS] = []byte("<html>the licence of the schema</html>")
	clock := now
	k.clock = &clock
	k.Updater = k.instance("1.1")
	return k
}

// instance makes another Updater on the same store and web.
func (k *kit) instance(engine string) *Updater {
	k.t.Helper()
	u, err := New(Config{Store: k.store, Engine: engine, Repository: testRepo, Root: k.root.Certificate,
		HTTPClient: &http.Client{Transport: k.web}, Now: func() time.Time { return *k.clock }})
	if err != nil {
		k.t.Fatal(err)
	}
	u.web.wait = 0
	return u
}

// publish signs a release and makes it available, as the latest if asked.
func (k *kit) publish(major, number int, latest bool, doc string) {
	k.t.Helper()
	signed := sign(k.t, doc, k.signer, k.inter)
	k.tags = append(k.tags, tag(major, number))
	k.web.pages["https://github.com/"+testRepo+"/releases/download/"+tag(major, number)+"/"+assetName] = signed
	if latest {
		k.web.pages[latestURL] = signed
	}
	var list []string
	for _, t := range k.tags {
		list = append(list, fmt.Sprintf(`{"tag_name":%q,"draft":false}`, t))
	}
	k.web.pages[listURL] = []byte("[" + strings.Join(append(list, `{"tag_name":"v1.99","draft":true}`, `{"tag_name":"other"}`), ",") + "]")
}

// use publishes a first release and confirms it.
func (k *kit) use(checks string) {
	k.t.Helper()
	k.publish(1, 0, true, release(1, 0, "", checks))
	k.confirm()
}

func (k *kit) confirm() *Release {
	k.t.Helper()
	s, err := k.Update(k.t.Context())
	if err != nil {
		k.t.Fatal(err)
	}
	if s.NewMajor == nil {
		k.t.Fatal("no new major offered")
	}
	r, err := k.Confirm(k.t.Context(), *s.NewMajor)
	if err != nil {
		k.t.Fatal(err)
	}
	k.web.requests()
	return r
}

const applicationInvoice = `<application id="invoice"><name>Invoices</name><description>Test</description></application>`

const identifierCII = `<documentIdentifier path="a:Context/b:ID"><namespace prefix="a" uri="urn:a"/><namespace prefix="b" uri="urn:b"/></documentIdentifier>`

const syntaxCII = `<syntax id="cii" application="invoice" namespace="urn:cii" root="CrossIndustryInvoice"><name>CII</name>` + identifierCII + `<version id="D16B"><schema>` +
	`<file path="main/a.xsd" sha256="%s" entry="true"><url>https://schema.example/a.xsd</url></file>` +
	`<file path="common/b.xsd" sha256="%s"><url>https://dead.example/b.xsd</url><url>https://schema.example/b.xsd</url></file>` +
	`</schema><license url="` + licenseS + `"/></version></syntax>`

// release is a release file without a signature, in format 4.
func release(major, number int, attr, checks string) string {
	return fmt.Sprintf(`<updates xmlns="%s" schemaVersion="4" major="%d" number="%d" issued="%s" commit="%s" %s>%s%s%s</updates>`,
		namespace, major, number, now.Format(timeLayout), commitA, attr, applicationInvoice,
		fmt.Sprintf(syntaxCII, hash([]byte("a")), hash([]byte("b"))), checks)
}

func check(id, attr, identifier, versions string) string {
	if identifier != "" {
		identifier = `<identifier type="CORE">` + identifier + `</identifier>`
	}
	if !strings.Contains(attr, "minEngine") {
		attr += ` minEngine="1.0"`
	}
	if !strings.Contains(attr, "application") {
		attr += ` application="invoice"`
	}
	return fmt.Sprintf(`<check id="%s" %s><name>%s</name><description>Test</description>%s%s</check>`, id, attr, id, identifier, versions)
}

// version has one file as its artifact; inner comes before it.
func version(id, validFrom, attr, inner, content, license string) string {
	if !strings.Contains(attr, "status") {
		attr += ` status="active"`
	}
	return fmt.Sprintf(`<version id="%s" published="2026-01-01" validFrom="%s" %s>%s<artifact type="xslt" syntax="cii" order="1">`+
		`<download sha256="%s"><url>https://files.example/%s.xslt</url></download></artifact><license spdx="EUPL-1.2" url="%s"/></version>`,
		id, validFrom, attr, inner, hash([]byte(content)), content, license)
}

func simple(id string) string {
	return check(id, "", "urn:"+id, version("1", "2026-01-01", "", "", id+"1", licenseA))
}

type entry struct {
	name, content string
	mode          fs.FileMode
}

func archive(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		w, err := z.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func ids(checks []CheckInfo) string {
	var out []string
	for _, c := range checks {
		out = append(out, c.ID)
	}
	return strings.Join(out, " ")
}

func hasWarning(ws []Warning, code WarningCode) bool {
	return slices.ContainsFunc(ws, func(w Warning) bool { return w.Code == code })
}
