package updater

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	store := &memStore{}
	root := issue(t, nil, "root", "", true, now, now.AddDate(1, 0, 0)).Certificate
	for name, tt := range map[string]struct {
		config Config
		ok     bool
	}{
		"default":            {Config{Store: store, Engine: "1.0"}, true},
		"other repository":   {Config{Store: store, Engine: "1.0.3", Repository: "a/b", Root: root}, true},
		"without its root":   {Config{Store: store, Engine: "1.0", Repository: "a/b"}, false},
		"no store":           {Config{Engine: "1.0"}, false},
		"no engine":          {Config{Store: store}, false},
		"engine":             {Config{Store: store, Engine: "v1.0"}, false},
		"path in repository": {Config{Store: store, Engine: "1.0", Repository: "a/b/c", Root: root}, false},
		"dots":               {Config{Store: store, Engine: "1.0", Repository: "a/..", Root: root}, false},
	} {
		if _, err := New(tt.config); (err == nil) != tt.ok {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestFirstReleaseHasToBeConfirmed(t *testing.T) {
	k := newKit(t)
	k.publish(1, 0, true, release(1, 0, "", simple("a")+check("i", `internal="true"`, "urn:i", version("1", "2026-01-01", "", "", "i1", licenseA))))
	if _, err := k.Release(t.Context()); !errors.Is(err, ErrNoRelease) {
		t.Fatalf("got %v", err)
	}
	s, err := k.Update(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.Release != nil || s.NewMajor == nil || ids(s.NewMajor.New) != "a" {
		t.Fatalf("got %+v", s)
	}
	if _, err := k.Release(t.Context()); !errors.Is(err, ErrNoRelease) {
		t.Fatalf("used without being confirmed: %v", err)
	}
	if _, err := k.Confirm(t.Context(), *s.NewMajor); err != nil {
		t.Fatal(err)
	}
	k.web.requests()
	// Another instance finds it in the store and needs no request.
	r, err := k.instance("1.1").Release(t.Context())
	if err != nil || r.Tag() != "v1.0" || len(r.Warnings) > 0 {
		t.Fatalf("got %+v, %v", r, err)
	}
	if asked := k.web.requests(); len(asked) > 0 {
		t.Errorf("Release asked for %v", asked)
	}
}

func TestUpdateWithinMajor(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	if s, err := k.Update(t.Context()); err != nil || s.Updated || s.NewMajor != nil || s.Release.Number != 0 {
		t.Fatalf("got %+v, %v", s, err)
	}
	k.publish(1, 2, true, release(1, 2, "", simple("a")))
	s, err := k.Update(t.Context())
	if err != nil || !s.Updated || s.Release.Number != 2 {
		t.Fatalf("got %+v, %v", s, err)
	}
	if slices.Contains(k.web.requests(), listURL) {
		t.Error("the list of releases was not needed")
	}
	// An old file under the latest link is not accepted.
	k.publish(1, 1, true, release(1, 1, "", simple("a")))
	if s, err := k.Update(t.Context()); err != nil || s.Updated || s.Release.Number != 2 {
		t.Fatalf("got %+v, %v", s, err)
	}
	k.publish(1, 3, true, release(1, 3, "", simple("a")+simple("b")))
	if s, err := k.Update(t.Context()); err == nil || s.Release.Number != 2 {
		t.Error("a new check without a new major was accepted")
	}
}

func TestNewMajor(t *testing.T) {
	k := newKit(t)
	k.use(simple("a") + simple("old"))
	k.publish(2, 0, true, release(2, 0, "", simple("a")+simple("b")))
	k.publish(1, 1, false, release(1, 1, `supportedUntil="2026-08-15"`, simple("a")+simple("old")))
	s, err := k.Update(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !s.Updated || s.Release.Tag() != "v1.1" || len(s.Release.Warnings) > 0 {
		t.Errorf("got %+v", s.Release)
	}
	if o := s.NewMajor; o == nil || o.Major != 2 || ids(o.New) != "b" || ids(o.Removed) != "old" || ids(o.Checks) != "a b" {
		t.Errorf("got %+v", o)
	}

	// After the last day of maintenance it goes on with a warning.
	*k.clock = now.AddDate(0, 2, 0)
	if r, err := k.Release(t.Context()); err != nil || hasWarning(r.Warnings, WarnSupportEnded) {
		t.Errorf("last day: got %v, %v", r.Warnings, err)
	}
	*k.clock = now.AddDate(0, 2, 1)
	if r, err := k.Release(t.Context()); err != nil || !hasWarning(r.Warnings, WarnSupportEnded) {
		t.Errorf("day after: got %v, %v", r.Warnings, err)
	}

	// The newest number of the major is used, but only with the checks shown.
	k.publish(2, 1, true, release(2, 1, "", simple("a")+simple("b")+simple("c")))
	if _, err := k.Confirm(t.Context(), *s.NewMajor); err == nil {
		t.Error("a check that was not offered was accepted")
	}
	k.publish(2, 2, true, release(2, 2, "", simple("a")+simple("b")))
	k.publish(3, 0, true, release(3, 0, "", simple("a")+simple("b")+simple("d")))
	r, err := k.Confirm(t.Context(), *s.NewMajor)
	if err != nil || r.Tag() != "v2.2" {
		t.Fatalf("got %v, %v", r, err)
	}
	if _, err := k.Confirm(t.Context(), Offer{Major: 1, Checks: s.NewMajor.Checks}); err == nil {
		t.Error("went back to a lower major")
	}
}

// A check that was internal has not been confirmed.
func TestInternalCheckIsNew(t *testing.T) {
	k := newKit(t)
	internal := check("i", `internal="true"`, "urn:i", version("1", "2026-01-01", "", "", "i1", licenseA))
	k.use(simple("a") + internal)
	k.publish(2, 0, true, release(2, 0, "", simple("a")+simple("i")))
	s, err := k.Update(t.Context())
	if err != nil || ids(s.NewMajor.New) != "i" {
		t.Fatalf("got %+v, %v", s, err)
	}
	k.publish(1, 1, true, release(1, 1, "", simple("a")+simple("i")))
	if _, err := k.Update(t.Context()); err == nil {
		t.Error("an internal check became public within the major")
	}
}

// A major in a newer format must not keep clients from updates of their own.
func TestUnreadableMajor(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	k.publish(2, 0, true, strings.Replace(release(2, 0, "", simple("a")), `schemaVersion="4"`, `schemaVersion="5"`, 1))
	k.publish(1, 1, false, release(1, 1, "", simple("a")))
	s, err := k.Update(t.Context())
	if err != nil || s.Release.Tag() != "v1.1" || s.NewMajor != nil || !hasWarning(s.Warnings, WarnUnreadable) {
		t.Fatalf("got %+v, %v", s, err)
	}
	if !strings.Contains(s.Warnings[0].Message, "schemaVersion") {
		t.Errorf("got %q", s.Warnings[0].Message)
	}
}

func TestOfflineKeepsRelease(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	clear(k.web.pages)
	s, err := k.Update(t.Context())
	if err == nil || s.Release == nil {
		t.Fatalf("got %+v, %v", s, err)
	}
	if !hasWarning(s.Release.Warnings, WarnRevocation) {
		t.Error("no warning that the lists could not be refreshed")
	}
	if r, err := k.Release(t.Context()); err != nil || r.Number != 0 {
		t.Errorf("got %v, %v", r, err)
	}
}

func TestRevocation(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	var revoked *RevokedError

	k.web.pages[interCRL] = makeCRL(t, k.inter, 2, now.AddDate(1, 0, 0), k.signer)
	if s, err := k.Update(t.Context()); !errors.As(err, &revoked) || s.Release != nil {
		t.Fatalf("got %+v, %v", s, err)
	}
	// The older list does not bring the certificate back.
	k.web.pages[interCRL] = makeCRL(t, k.inter, 1, now.AddDate(1, 0, 0))
	if _, err := k.Update(t.Context()); !errors.As(err, &revoked) {
		t.Fatalf("got %v", err)
	}
	if _, err := k.instance("1.1").Release(t.Context()); !errors.As(err, &revoked) {
		t.Fatalf("got %v", err)
	}
	// Signed again under the next number with a new certificate, it goes on.
	k.signer = issue(t, k.inter, "signer 2", interCRL, false, now.AddDate(0, -1, 0), now.AddDate(0, 2, 0))
	k.publish(1, 1, true, release(1, 1, "", simple("a")))
	if s, err := k.Update(t.Context()); err != nil || !s.Updated {
		t.Fatalf("got %+v, %v", s, err)
	}
}

// If the major in use is revoked and has ended, the new one is still offered.
func TestRevokedMajorWithSuccessor(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	k.web.pages[interCRL] = makeCRL(t, k.inter, 2, now.AddDate(1, 0, 0), k.signer)
	k.signer = issue(t, k.inter, "signer 2", interCRL, false, now.AddDate(0, -1, 0), now.AddDate(0, 2, 0))
	k.publish(2, 0, true, release(2, 0, "", simple("a")))
	s, err := k.Update(t.Context())
	var revoked *RevokedError
	if !errors.As(err, &revoked) || s.NewMajor == nil {
		t.Fatalf("got %+v, %v", s, err)
	}
	if r, err := k.Confirm(t.Context(), *s.NewMajor); err != nil || r.Major != 2 {
		t.Fatalf("got %v, %v", r, err)
	}
}

func TestRevocationWarnings(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	*k.clock = now.AddDate(2, 0, 0) // the signing certificate has ended, too: no matter
	r, err := k.Release(t.Context())
	if err != nil || !hasWarning(r.Warnings, WarnRevocation) || !strings.Contains(r.Warnings[0].Message, "out of date") {
		t.Errorf("got %+v, %v", r, err)
	}
	*k.clock = now
	other := issue(t, nil, "intermediate", "", true, now.AddDate(-1, 0, 0), now.AddDate(1, 0, 0))
	k.web.pages[interCRL] = makeCRL(t, other, 9, now.AddDate(1, 0, 0), k.signer)
	s, err := k.Update(t.Context())
	if err != nil || !hasWarning(s.Release.Warnings, WarnRevocation) {
		t.Errorf("a list of someone else: got %+v, %v", s, err)
	}
}

func TestInstancesAreSeparate(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	other, err := New(Config{Store: k.store, Engine: "1.0", Repository: "someone/else", Root: k.root.Certificate,
		HTTPClient: &http.Client{Transport: k.web}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Release(t.Context()); !errors.Is(err, ErrNoRelease) {
		t.Errorf("got %v", err)
	}
}

func TestVerifyRefuses(t *testing.T) {
	k := newKit(t)
	good := release(1, 0, "", simple("a"))
	signed := string(sign(t, good, k.signer, k.inter))
	verify := func(doc string) error {
		_, _, err := verifySignature([]byte(doc), k.root.Certificate, now)
		return err
	}
	if err := verify(signed); err != nil {
		t.Fatal(err)
	}

	otherRoot := issue(t, nil, "root", "", true, now.AddDate(-1, 0, 0), now.AddDate(9, 0, 0))
	otherInter := issue(t, otherRoot, "intermediate", "", true, now.AddDate(-1, 0, 0), now.AddDate(1, 0, 0))
	foreign := issue(t, otherInter, "signer", "", false, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	expired := issue(t, k.inter, "signer", "", false, now.AddDate(0, -3, 0), now.AddDate(0, 0, -1))

	start := strings.Index(signed, "<ds:Signature ")
	end := strings.LastIndex(signed, "</updates>")
	signature := signed[start:end]
	inner := strings.TrimSuffix(good[strings.Index(good, ">")+1:], "</updates>")
	bare := signed[:start] + "</updates>"

	for name, doc := range map[string]string{
		"no signature":       good,
		"changed content":    strings.Replace(signed, `<name>a</name>`, `<name>x</name>`, 1),
		"changed number":     strings.Replace(signed, `number="0"`, `number="7"`, 1),
		"foreign chain":      string(sign(t, good, foreign, otherInter)),
		"no intermediate":    string(sign(t, good, k.signer)),
		"ended before issue": string(sign(t, good, expired, k.inter)),
		"signed by a CA":     string(sign(t, good, k.inter)),
		"two signatures":     signed[:end] + signature + "</updates>",
		"wrapped":            strings.Replace(signed[:strings.Index(signed, ">")+1], `number="0"`, `number="9"`, 1) + inner + bare + signature + "</updates>",
		"DTD":                "<!DOCTYPE updates>" + signed,
		"comment":            strings.Replace(signed, "<name>", "<!-- x --><name>", 1),
		"in the future":      string(sign(t, strings.Replace(good, "2026-06-15", "2026-06-16", 1), k.signer, k.inter)),
		"unknown format":     string(sign(t, strings.Replace(good, `schemaVersion="4"`, `schemaVersion="5"`, 1), k.signer, k.inter)),
		"not in the schema":  string(sign(t, strings.Replace(good, "<name>", "<x/><name>", 1), k.signer, k.inter)),
		"cycle": string(sign(t, release(1, 0, "", check("a", "", "urn:a", version("1", "2026-01-01", "", `<requires check="b" version="1"/>`, "a", licenseA))+
			check("b", "", "urn:b", version("1", "2026-01-01", "", `<requires check="a" version="1"/>`, "b", licenseA))), k.signer, k.inter)),
		"missing requirement": string(sign(t, release(1, 0, "", check("a", "", "urn:a", version("1", "2026-01-01", "", `<requires check="b" version="1"/>`, "a", licenseA))), k.signer, k.inter)),
		"no application":      string(sign(t, strings.Replace(good, `minEngine="1.0" application="invoice"`, `minEngine="1.0"`, 1), k.signer, k.inter)),
		"application unknown": string(sign(t, strings.ReplaceAll(good, `application="invoice"`, `application="other"`), k.signer, k.inter)),
		"requires another application": string(sign(t, strings.Replace(release(1, 0, "", check("a", "", "urn:a", version("1", "2026-01-01", "", `<requires check="b" version="1"/>`, "a", licenseA))+
			strings.Replace(check("b", `application="other"`, "urn:b", version("1", "2026-01-01", "", "", "b", licenseA)), `syntax="cii"`, `syntax="form"`, 1)),
			applicationInvoice, twoApplications, 1), k.signer, k.inter)),
		"path that leads out": string(sign(t, strings.Replace(good, "common/b.xsd", "../b.xsd", 1), k.signer, k.inter)),
	} {
		if doc == signed {
			t.Errorf("%s: nothing was changed", name)
		}
		if err := verify(doc); err == nil {
			t.Errorf("%s: accepted", name)
		} else if testing.Verbose() {
			t.Logf("%s: %v", name, err)
		}
	}
}

// A second application, with a syntax of its own.
const twoApplications = applicationInvoice + `<application id="other"><name>Other</name><description>Test</description></application>` +
	`<syntax id="form" application="other" namespace="urn:form" root="Form"><name>Form</name><documentIdentifier path="f:ID"><namespace prefix="f" uri="urn:form"/></documentIdentifier><version id="1"><schema>` +
	`<file path="f.xsd" sha256="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" entry="true"><url>https://schema.example/f.xsd</url></file>` +
	`</schema><license url="` + licenseS + `"/></version></syntax>`

func TestApplications(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	// Both applications use the same identifier.
	form := strings.Replace(check("f", `application="other"`, "urn:a", version("1", "2026-01-01", "", "", "f1", licenseA)), `syntax="cii"`, `syntax="form"`, 1)
	k.publish(2, 0, true, strings.Replace(release(2, 0, "", simple("a")+form), applicationInvoice, twoApplications, 1))
	k.publish(1, 1, false, release(1, 1, "", simple("a")))
	s, err := k.Update(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n := s.NewMajor.New; len(n) != 1 || n[0].Application != "other" {
		t.Errorf("got %+v", n)
	}
	if _, err := s.Release.Select(Query{"other", "form", "urn:a", "2026-02-01", ""}); err == nil {
		t.Error("an application that is not in the release was accepted")
	}
	r, err := k.Confirm(t.Context(), *s.NewMajor)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Applications) != 2 || r.Application("other").Name != "Other" {
		t.Errorf("got %+v", r.Applications)
	}
	for _, tt := range [][3]string{{"invoice", "cii", "a 1 cii"}, {"other", "form", "f 1 form"}} {
		got, err := r.Select(Query{tt[0], tt[1], "urn:a", "2026-02-01", ""})
		if err != nil || len(got.Items) != 1 || got.Items[0].String() != tt[2] || len(got.Skipped) > 0 {
			t.Errorf("%s: got %+v, %v", tt[0], got, err)
		}
	}
	if got := r.SyntaxOf("urn:form", "Form"); got == nil || got.Application != "other" {
		t.Errorf("got %+v", got)
	}
}

// Files from before the applications belong to invoices.
func TestOlderFormats(t *testing.T) {
	format4 := release(1, 0, "", simple("a"))
	format3 := strings.NewReplacer(`schemaVersion="4"`, `schemaVersion="3"`, identifierCII, "").Replace(format4)
	format2 := strings.NewReplacer(`schemaVersion="3"`, `schemaVersion="2"`, applicationInvoice, "", ` application="invoice"`, "").Replace(format3)
	start, end := strings.Index(format2, "<syntax "), strings.Index(format2, "</syntax>")+len("</syntax>")
	format1 := strings.Replace(format2[:start]+format2[end:], `schemaVersion="2"`, `schemaVersion="1"`, 1)
	for version, doc := range []string{format1, format2, format3, format4} {
		k := newKit(t)
		k.publish(1, 0, true, doc)
		r := k.confirm()
		if r.SchemaVersion != version+1 || len(r.Applications) != 1 || r.Application(ApplicationInvoice) == nil || r.Check("a").Application != ApplicationInvoice {
			t.Errorf("format %d: got %+v", version+1, r)
		}
		if s := r.Syntax("cii"); version > 0 && s.Application != ApplicationInvoice {
			t.Errorf("format %d: got %+v", version+1, s)
		}
		if s := r.Syntax("cii"); version > 0 && (s.DocumentIdentifier != nil) != (version == 3) {
			t.Errorf("format %d: got %+v", version+1, s)
		}
		if got, err := r.Select(Query{ApplicationInvoice, "cii", "urn:a", "2026-02-01", ""}); err != nil || len(got.Items) != 1 {
			t.Errorf("format %d: got %+v, %v", version+1, got, err)
		}
	}
}

// Select adds the checks a country always wants, unless another one brings them
// along.
func TestSelectCountry(t *testing.T) {
	const country = `<country code="DE" application="invoice"><usage id="ALWAYS"><check ref="core"/></usage></country>` +
		`<country code="AT" application="invoice"><usage id="some"><name>Some</name><check ref="core"/></usage></country>`
	core := check("core", "", "urn:core", version("1", "2026-01-01", "", `<identifier type="CIUS">urn:early</identifier>`, "x", licenseA)+
		version("2", "2026-03-01", "", "", "x", licenseA))
	// Version 2 does not have the identifier urn:early, but the check applies
	// always.
	cius := check("cius", "", "urn:cius", version("7", "2026-01-01", "", `<requires check="core" version="1"/>`, "x", licenseA))
	k := newKit(t)
	k.publish(1, 0, true, release(1, 0, "", country+core+cius))
	r := k.confirm()
	for _, tt := range []struct{ identifier, country, date, want, all string }{
		{"urn:core", "DE", "2026-04-01", "core 2 cii", "core 2 cii"},
		{"urn:cius", "DE", "2026-04-01", "cius 7 cii", "core 1 cii, cius 7 cii"}, // not core 2 as well
		{"urn:other", "DE", "2026-02-01", "core 1 cii", "core 1 cii"},
		{"", "DE", "2026-04-01", "core 2 cii", "core 2 cii"},
		{"urn:early", "DE", "2026-04-01", "core 2 cii", "core 2 cii"},
		{"urn:other", "DE", "2025-01-01", "skipped core", ""},
		{"urn:other", "AT", "2026-04-01", "", ""},
		{"urn:other", "FR", "2026-04-01", "", ""},
		{"urn:other", "", "2026-04-01", "", ""},
	} {
		s, err := r.Select(Query{ApplicationInvoice, "cii", tt.identifier, tt.date, tt.country})
		if err != nil {
			t.Fatal(err)
		}
		join := func(items []Item, skipped []Skipped) string {
			var out []string
			for _, i := range items {
				out = append(out, i.String())
			}
			for _, x := range skipped {
				out = append(out, "skipped "+x.Check)
			}
			return strings.Join(out, ", ")
		}
		if got := join(s.Items, s.Skipped); got != tt.want {
			t.Errorf("%+v: got %s", tt, got)
		}
		all, err := r.Expand(s.Items)
		if got := join(all, nil); err != nil || got != tt.all {
			t.Errorf("%+v: expanded to %s, %v", tt, got, err)
		}
	}
	if _, err := r.Expand([]Item{CheckItem("core", "9", "")}); err == nil {
		t.Error("expanded an unknown version")
	}
}

func TestCountries(t *testing.T) {
	const country = `<country code="DE" application="invoice"><usage id="ALWAYS"><check ref="a"/></usage>` +
		`<usage id="public"><name>Public sector</name><check ref="a"/><check ref="b"/></usage></country>`
	k := newKit(t)
	doc := release(1, 0, "", country+simple("a")+simple("b"))
	k.publish(1, 0, true, doc)
	r := k.confirm()
	c := r.Country("DE", ApplicationInvoice)
	if c == nil || r.Country("DE", "other") != nil || r.Country("FR", ApplicationInvoice) != nil {
		t.Fatalf("got %+v", r.Countries)
	}
	if u := c.Usage(UsageAlways); u == nil || len(u.Checks) != 1 || u.Checks[0].ID != "a" {
		t.Errorf("got %+v", u)
	}
	if u := c.Usage("public"); u == nil || u.Name != "Public sector" || len(u.Checks) != 2 {
		t.Errorf("got %+v", u)
	}
	if d := r.Syntax("cii").DocumentIdentifier; d.Path != "a:Context/b:ID" || len(d.Namespaces) != 2 || d.Namespaces[1] != (NamespaceBinding{"b", "urn:b"}) {
		t.Errorf("got %+v", d)
	}
	for name, change := range map[string][2]string{
		"undefined check":  {`<check ref="b"/>`, `<check ref="x"/>`},
		"unbound prefix":   {`path="a:Context/b:ID"`, `path="a:Context/c:ID"`},
		"in an old format": {`schemaVersion="4"`, `schemaVersion="3"`},
	} {
		bad := strings.Replace(doc, change[0], change[1], 1)
		if bad == doc {
			t.Fatalf("%s: nothing was changed", name)
		}
		if _, _, err := verifySignature(sign(t, bad, k.signer, k.inter), k.root.Certificate, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSelect(t *testing.T) {
	versions := version("1", "2026-01-01", "", "", "x", licenseA) +
		version("2", "2026-03-01", `validTo="2026-05-31"`, "", "x", licenseA) +
		version("3", "2026-06-01", `status="withdrawn"`, "<reason>wrong</reason>", "x", licenseA) +
		version("4", "2026-07-01", "", `<identifier type="CIUS">urn:late</identifier>`, "x", licenseA)
	k := newKit(t)
	k.publish(1, 0, true, release(1, 0, "", check("a", "", "urn:a", versions)+
		check("new", `minEngine="2.0"`, "urn:new", version("1", "2026-01-01", "", "", "x", licenseA))+
		check("i", `internal="true"`, "urn:a", version("1", "2026-01-01", "", "", "x", licenseA))))
	r := k.confirm()
	for _, tt := range []struct{ identifier, date, syntax, want string }{
		{"urn:a", "2025-12-31", "cii", "skipped a"},
		{"urn:a", "2026-01-01", "cii", "a 1 cii"},
		{"urn:a", "2026-05-31", "cii", "a 2 cii"},
		{"urn:a", "2026-06-15", "cii", "skipped a"}, // 2 has ended, 3 is withdrawn
		{"urn:a", "2026-07-01", "cii", "a 4 cii"},
		{"urn:a", "2026-07-01", "ubl-invoice", "skipped a"},
		{"urn:late", "2026-07-01", "cii", "a 4 cii"},
		{"urn:late", "2026-02-01", "cii", "skipped a"},
		{"urn:new", "2026-02-01", "cii", "skipped new"},
		{"urn:A", "2026-07-01", "cii", ""},
	} {
		s, err := r.Select(Query{ApplicationInvoice, tt.syntax, tt.identifier, tt.date, ""})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, i := range s.Items {
			got = append(got, i.String())
		}
		for _, x := range s.Skipped {
			got = append(got, "skipped "+x.Check)
		}
		if strings.Join(got, ", ") != tt.want {
			t.Errorf("%+v: got %v", tt, got)
		}
	}
	if _, err := r.Select(Query{ApplicationInvoice, "cii", "urn:a", "20260101", ""}); err == nil {
		t.Error("a date in another form was accepted")
	}
	if got := r.SyntaxOf("urn:cii", "CrossIndustryInvoice"); got == nil || got.ID != "cii" || got.Application != "invoice" {
		t.Errorf("got %+v", got)
	}
	old := Release{SchemaVersion: 1}
	if got := old.SyntaxOf("urn:oasis:names:specification:ubl:schema:xsd:Invoice-2", "Invoice"); got == nil || got.ID != "ubl-invoice" || got.Application != "invoice" {
		t.Errorf("got %+v", got)
	}
}
