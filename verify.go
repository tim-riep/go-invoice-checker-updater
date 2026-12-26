package updater

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/tim-riep/go-xslt/engine"
)

const (
	envelopedTransform = "http://www.w3.org/2000/09/xmldsig#enveloped-signature"
	exclusiveC14N      = "http://www.w3.org/2001/10/xml-exc-c14n#"
	sha256Digest       = "http://www.w3.org/2001/04/xmlenc#sha256"

	// clockSkew is how far issued may be ahead of the clock.
	clockSkew = 10 * time.Minute
)

// The schemas are copies of those in tim-riep/invoice-checker-updates.
var (
	//go:embed schema/check.xsd
	checkXSD string
	//go:embed schema/release.xsd
	releaseXSD string

	releaseSchema = sync.OnceValues(func() (*engine.Schema, error) {
		s, diags := engine.CompileSchema(engine.ValidateRequest{
			Schemas: []string{releaseXSD, checkXSD}, Version: engine.XSD11})
		if s == nil {
			return nil, fmt.Errorf("compile schema: %s", diagnostics(diags))
		}
		return s, nil
	})
)

// verifySignature checks signature, chain and schema of a release file and
// returns what was signed, never what merely stands in the file, with the
// chain from the signing certificate up to the root. Revocation is left to the
// caller.
//
// The chain has to be valid at the time of issue, not now: a release without a
// successor outlives its signing certificate.
func verifySignature(doc []byte, trusted *x509.Certificate, now time.Time) (*Release, []*x509.Certificate, error) {
	root, err := parseDocument(doc)
	if err != nil {
		return nil, nil, err
	}
	signature, err := onlySignature(root)
	if err != nil {
		return nil, nil, err
	}
	certs, err := keyInfo(signature)
	if err != nil {
		return nil, nil, err
	}
	if err := toDER(signature); err != nil {
		return nil, nil, err
	}
	// Taken from the unverified document, to be compared with the verified.
	claimed := root.SelectAttrValue("issued", "")
	issued, err := time.Parse(timeLayout, claimed)
	if err != nil {
		return nil, nil, fmt.Errorf("issued: %w", err)
	}
	if issued.After(now.Add(clockSkew)) {
		return nil, nil, fmt.Errorf("issued in the future: %s", claimed)
	}
	chain, err := verifyChain(certs, trusted, issued)
	if err != nil {
		return nil, nil, err
	}

	// goxmldsig does not check chains, so it gets only the certificate that
	// was confirmed above.
	ctx := dsig.NewDefaultValidationContext(&dsig.MemoryX509CertificateStore{Roots: chain[:1]})
	ctx.Clock = dsig.NewFakeClockAt(issued)
	signed, err := ctx.Validate(root)
	if err != nil {
		return nil, nil, fmt.Errorf("signature: %w", err)
	}

	if v := signed.SelectAttrValue("schemaVersion", ""); !knownFormat(v) {
		return nil, nil, fmt.Errorf("schemaVersion %q is unknown, this library reads up to %d", v, maxSchemaVersion)
	}
	out := etree.NewDocument()
	out.SetRoot(signed)
	content, err := out.WriteToBytes()
	if err != nil {
		return nil, nil, err
	}
	if err := validateSchema(content); err != nil {
		return nil, nil, err
	}
	r, err := parseRelease(content)
	if err != nil {
		return nil, nil, err
	}
	if r.Issued != claimed {
		return nil, nil, errors.New("issued is not the signed one")
	}
	return r, chain, nil
}

func knownFormat(s string) bool {
	v, err := strconv.Atoi(s)
	return err == nil && v >= 1 && v <= maxSchemaVersion
}

func validateSchema(content []byte) error {
	s, err := releaseSchema()
	if err != nil {
		return err
	}
	if r := s.Validate(engine.InstanceRequest{Instance: string(content)}); !r.Valid {
		return fmt.Errorf("not valid against the schema: %s", diagnostics(r.Diagnostics))
	}
	return nil
}

func diagnostics(diags []engine.Diagnostic) string {
	var out []string
	for _, d := range diags {
		if d.Severity == engine.SeverityError {
			out = append(out, fmt.Sprintf("line %d: %s", d.Line, d.Message))
		}
	}
	return strings.Join(out, "; ")
}

// parseDocument reads the document and refuses what a release never has: a
// DTD, comments, processing instructions, double attributes and a foreign root.
func parseDocument(doc []byte) (*etree.Element, error) {
	d := etree.NewDocument()
	d.ReadSettings.ValidateInput = true
	d.ReadSettings.PreserveDuplicateAttrs = true // for plain to refuse them
	if err := d.ReadFromBytes(bytes.TrimSpace(doc)); err != nil {
		return nil, err
	}
	root := d.Root()
	if root == nil || root.Tag != "updates" || root.NamespaceURI() != namespace {
		return nil, errors.New("not a release file: wrong root element")
	}
	return root, plain(&d.Element)
}

func plain(e *etree.Element) error {
	seen := map[string]bool{}
	for _, a := range e.Attr {
		if seen[a.FullKey()] {
			return fmt.Errorf("attribute %s occurs twice", a.FullKey())
		}
		seen[a.FullKey()] = true
	}
	for _, t := range e.Child {
		switch t := t.(type) {
		case *etree.Element:
			if err := plain(t); err != nil {
				return err
			}
		case *etree.Comment, *etree.Directive:
			return errors.New("comments and declarations are not allowed")
		case *etree.ProcInst:
			if t.Target != "xml" {
				return errors.New("processing instructions are not allowed")
			}
		}
	}
	return nil
}

// onlySignature returns the one signature, a child of the root that covers
// all of it with the expected algorithms.
func onlySignature(root *etree.Element) (*etree.Element, error) {
	var found []*etree.Element
	var walk func(*etree.Element)
	walk = func(e *etree.Element) {
		if e.Tag == "Signature" && e.NamespaceURI() == dsig.Namespace {
			found = append(found, e)
		}
		for _, c := range e.ChildElements() {
			walk(c)
		}
	}
	walk(root)
	if len(found) != 1 {
		return nil, fmt.Errorf("expected exactly one signature, found %d", len(found))
	}
	s := found[0]
	if s.Parent() != root {
		return nil, errors.New("the signature is not a child of the root element")
	}
	info, err := child(s, "SignedInfo")
	if err != nil {
		return nil, err
	}
	ref, err := child(info, "Reference")
	if err != nil {
		return nil, err
	}
	if uri := ref.SelectAttr("URI"); uri == nil || uri.Value != "" {
		return nil, errors.New("the signature does not cover the whole document")
	}
	transforms, err := child(ref, "Transforms")
	if err != nil {
		return nil, err
	}
	var used []string
	for _, t := range transforms.ChildElements() {
		if len(t.ChildElements()) > 0 {
			return nil, errors.New("a transform has parameters")
		}
		used = append(used, t.SelectAttrValue("Algorithm", ""))
	}
	if !slices.Equal(used, []string{envelopedTransform, exclusiveC14N}) {
		return nil, fmt.Errorf("unexpected transforms %q", used)
	}
	for _, want := range []struct {
		parent          *etree.Element
		name, algorithm string
	}{
		{info, "CanonicalizationMethod", exclusiveC14N},
		{info, "SignatureMethod", dsig.ECDSASHA256SignatureMethod},
		{ref, "DigestMethod", sha256Digest},
	} {
		e, err := child(want.parent, want.name)
		if err != nil {
			return nil, err
		}
		if a := e.SelectAttrValue("Algorithm", ""); a != want.algorithm {
			return nil, fmt.Errorf("unexpected %s %q", want.name, a)
		}
	}
	return s, nil
}

// child returns the only child with a name in the namespace of signatures.
func child(e *etree.Element, name string) (*etree.Element, error) {
	var found *etree.Element
	for _, c := range e.ChildElements() {
		if c.Tag != name || c.NamespaceURI() != dsig.Namespace {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("more than one %s", name)
		}
		found = c
	}
	if found == nil {
		return nil, fmt.Errorf("no %s", name)
	}
	return found, nil
}

func keyInfo(signature *etree.Element) ([]*x509.Certificate, error) {
	info, err := child(signature, "KeyInfo")
	if err != nil {
		return nil, err
	}
	data, err := child(info, "X509Data")
	if err != nil {
		return nil, err
	}
	var out []*x509.Certificate
	for _, e := range data.ChildElements() {
		if e.Tag != "X509Certificate" {
			return nil, fmt.Errorf("unexpected %s in KeyInfo", e.Tag)
		}
		der, err := decodeBase64(e.Text())
		if err != nil {
			return nil, err
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("no certificate in KeyInfo")
	}
	return out, nil
}

// verifyChain returns the confirmed certificates from the signing certificate
// up to the root, as valid at a time.
func verifyChain(certs []*x509.Certificate, root *x509.Certificate, at time.Time) ([]*x509.Certificate, error) {
	leaf := certs[0]
	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	switch {
	case !ok || key.Curve != elliptic.P256():
		return nil, errors.New("the signing certificate has no ECDSA P-256 key")
	case leaf.IsCA:
		return nil, errors.New("a CA certificate must not sign releases")
	case leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0:
		return nil, errors.New("the signing certificate is not made for digital signatures")
	case !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageCodeSigning):
		return nil, errors.New("the signing certificate is not made for code signing")
	}
	roots, between := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(root)
	for _, c := range certs[1:] {
		between.AddCert(c)
	}
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: between, CurrentTime: at,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	})
	if err != nil {
		return nil, fmt.Errorf("certificate chain at the time of issue: %w", err)
	}
	return chains[0], nil
}

// toDER changes the form of the signature value. XML signatures hold an ECDSA
// signature as the two numbers r and s, 32 bytes each. crypto/x509, and with it
// goxmldsig, reads ASN.1 DER instead. SignatureValue is not signed itself, so
// changing its form is safe.
func toDER(signature *etree.Element) error {
	const half = 32
	value, err := child(signature, "SignatureValue")
	if err != nil {
		return err
	}
	raw, err := decodeBase64(value.Text())
	if err != nil {
		return err
	}
	if len(raw) != 2*half {
		return fmt.Errorf("SignatureValue has %d bytes, expected %d", len(raw), 2*half)
	}
	der, err := asn1.Marshal(struct{ R, S *big.Int }{new(big.Int).SetBytes(raw[:half]), new(big.Int).SetBytes(raw[half:])})
	if err != nil {
		return err
	}
	value.SetText(base64.StdEncoding.EncodeToString(der))
	return nil
}

func decodeBase64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(strings.Join(strings.Fields(s), ""))
}
