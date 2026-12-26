package updater

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"
)

// dependent is a release where b requires a, each under its own link to the
// same licence text.
func dependent() string {
	return simple("a") + check("b", "", "urn:b",
		version("1", "2026-01-01", "", `<requires check="a" version="1"/>`, "b1", licenseB))
}

func serveFiles(k *kit, names ...string) {
	for _, n := range names {
		k.web.pages["https://files.example/"+n+".xslt"] = []byte(n)
	}
}

func required(t *testing.T, err error) []License {
	t.Helper()
	var e *LicenseRequiredError
	if !errors.As(err, &e) {
		t.Fatalf("expected a LicenseRequiredError, got %v", err)
	}
	return e.Licenses
}

func TestFetchAsksFirst(t *testing.T) {
	k := newKit(t)
	k.use(dependent())
	serveFiles(k, "a1", "b1")
	items := []Item{CheckItem("b", "1", "cii")}

	_, err := k.Fetch(t.Context(), items)
	open := required(t, err)
	if len(open) != 2 || open[0].URL != licenseA || open[0].SPDX != "EUPL-1.2" || open[0].Changed || open[0].Items[0].Check != "a" {
		t.Fatalf("got %+v", open)
	}
	if asked := k.web.requests(); len(asked) > 0 {
		t.Fatalf("asked for %v before the application agreed", asked)
	}

	var once, deny []Answer
	for _, l := range open {
		text, err := k.LicenseText(t.Context(), l)
		if err != nil || string(text.Text) != "the licence" || text.ContentType != "text/plain" {
			t.Fatalf("got %+v, %v", text, err)
		}
		once = append(once, text.Answer(AcceptOnce))
		deny = append(deny, text.Answer(Deny))
	}
	k.web.requests()

	var denied *LicenseDeniedError
	if _, err := k.Fetch(t.Context(), items, once[0], deny[1]); !errors.As(err, &denied) || denied.Licenses[0].URL != licenseB {
		t.Fatalf("got %v", err)
	}
	if asked := k.web.requests(); len(asked) > 0 {
		t.Fatalf("asked for %v although refused", asked)
	}
	_, err = k.Fetch(t.Context(), items, once[0])
	if open := required(t, err); len(open) != 1 || open[0].URL != licenseB {
		t.Fatalf("got %+v", open)
	}
	if asked := k.web.requests(); slices.ContainsFunc(asked, func(s string) bool { return strings.Contains(s, "files.") }) {
		t.Fatalf("asked for %v with one licence open", asked)
	}

	got, err := k.Fetch(t.Context(), items, once...)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Item.Check != "a" || got[1].Item.Check != "b" {
		t.Fatalf("got %+v", got)
	}
	if c := got[1].Artifacts[0]; c.Type != "xslt" || string(c.Files[c.Entry]) != "b1" {
		t.Errorf("got %+v", c)
	}

	// Now it is in the store: no question and no request, not even in another
	// instance.
	k.web.requests()
	if _, err := k.instance("1.1").Fetch(t.Context(), items); err != nil {
		t.Fatal(err)
	}
	if asked := k.web.requests(); len(asked) > 0 {
		t.Errorf("asked for %v", asked)
	}
	// "Once" does not last: without the file the question comes again.
	k.store.data[fileKey(hash([]byte("a1")))] = []byte("damaged")
	_, err = k.Fetch(t.Context(), items)
	if open := required(t, err); len(open) != 1 || open[0].URL != licenseA {
		t.Errorf("got %+v", open)
	}
}

func TestAcceptAlways(t *testing.T) {
	k := newKit(t)
	k.use(dependent())
	serveFiles(k, "a1", "b1")
	text, err := k.LicenseText(t.Context(), License{URL: licenseA})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Fetch(t.Context(), []Item{CheckItem("a", "1", "")}, text.Answer(AcceptAlways)); err != nil {
		t.Fatal(err)
	}

	// Same place but for the commit, other text: ask again.
	b := []Item{CheckItem("b", "1", "")}
	k.web.pages[licenseB] = []byte("another licence")
	_, err = k.Fetch(t.Context(), b)
	if open := required(t, err); len(open) != 1 || !open[0].Changed {
		t.Fatalf("got %+v", open)
	}
	// An answer about the old text does not count for the new one.
	_, err = k.Fetch(t.Context(), b, Answer{licenseB, text.SHA256, AcceptOnce})
	required(t, err)

	// Same text: the consent goes on, in every instance with this store.
	k.web.pages[licenseB] = []byte("the licence")
	if _, err := k.instance("1.1").Fetch(t.Context(), b); err != nil {
		t.Fatal(err)
	}

	if err := k.ForgetLicense(t.Context(), licenseA); err != nil {
		t.Fatal(err)
	}
	delete(k.store.data, fileKey(hash([]byte("b1"))))
	_, err = k.Fetch(t.Context(), b)
	if open := required(t, err); open[0].Changed {
		t.Errorf("got %+v", open)
	}
}

func TestAnswersThatMakeNoSense(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	h := hash([]byte("the licence"))
	for name, answers := range map[string][]Answer{
		"no decision": {{licenseA, h, ""}},
		"unknown":     {{licenseA, h, "yes"}},
		"two":         {{licenseA, h, AcceptOnce}, {licenseA, h, Deny}},
	} {
		if _, err := k.Fetch(t.Context(), []Item{CheckItem("a", "1", "")}, answers...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPlace(t *testing.T) {
	for link, want := range map[string]string{
		"https://Raw.example/o/r/" + commitA + "/LICENSE": "raw.example/o/r/*/LICENSE",
		"https://a.example/v1.0/LICENSE":                  "a.example/v1.0/LICENSE",
		"https://a.example/f?ref=1":                       "a.example/f?ref=1",
	} {
		if got := place(link); got != want {
			t.Errorf("%s: got %s", link, got)
		}
	}
}

func TestFetchSchema(t *testing.T) {
	k := newKit(t)
	k.use(simple("a"))
	k.web.pages["https://schema.example/a.xsd"] = []byte("a")
	k.web.pages["https://schema.example/b.xsd"] = []byte("b") // its first link is dead
	text, err := k.LicenseText(t.Context(), License{URL: licenseS})
	if err != nil {
		t.Fatal(err)
	}
	got, err := k.Fetch(t.Context(), []Item{SchemaItem("cii", "D16B")}, text.Answer(AcceptOnce))
	if err != nil {
		t.Fatal(err)
	}
	c := got[0].Artifacts[0]
	if c.Entry != "main/a.xsd" || string(c.Files["main/a.xsd"]) != "a" || string(c.Files["common/b.xsd"]) != "b" {
		t.Errorf("got %+v", c)
	}
}

func TestFetchArchive(t *testing.T) {
	for name, tt := range map[string]struct {
		content string
		ok      bool
	}{"good": {"rules", true}, "wrong file": {"other", false}} {
		data := archive(t, entry{"x/", "", fs.ModeDir | 0o755}, entry{"x/a.xsl", tt.content, 0}, entry{"x/readme", "text", 0})
		v := fmt.Sprintf(`<version id="1" published="2026-01-01" validFrom="2026-01-01" status="active"><artifact type="xslt" syntax="cii" order="1">`+
			`<archive sha256="%s"><url>https://files.example/a.zip</url></archive><file path="x/a.xsl" sha256="%s" entry="true"/></artifact>`+
			`<license url="%s"/></version>`, hash(data), hash([]byte("rules")), licenseA)
		k := newKit(t)
		k.use(check("a", "", "urn:a", v))
		k.web.pages["https://files.example/a.zip"] = data
		got, err := k.Fetch(t.Context(), []Item{CheckItem("a", "1", "cii")}, Answer{licenseA, hash([]byte("the licence")), AcceptOnce})
		if (err == nil) != tt.ok {
			t.Fatalf("%s: got %v", name, err)
		}
		if tt.ok && (got[0].Artifacts[0].Entry != "x/a.xsl" || len(got[0].Artifacts[0].Files) != 1) {
			t.Errorf("got %+v", got)
		}
		if tt.ok != (k.store.data[fileKey(hash([]byte("rules")))] != nil) {
			t.Errorf("%s: wrong content of the store", name)
		}
	}
}

func TestFetchRefuses(t *testing.T) {
	k := newKit(t)
	k.publish(1, 0, true, release(1, 0, "", simple("a")+
		check("i", `internal="true"`, "urn:i", version("1", "2026-01-01", "", "", "i1", licenseA))+
		check("new", `minEngine="2.0"`, "urn:n", version("1", "2026-01-01", "", "", "n1", licenseA))))
	k.confirm()
	yes := Answer{licenseA, hash([]byte("the licence")), AcceptOnce}
	k.web.pages["https://files.example/a1.xslt"] = []byte("something else")
	for name, item := range map[string]Item{
		"wrong hash": CheckItem("a", "1", "cii"), "internal": CheckItem("i", "1", "cii"), "engine": CheckItem("new", "1", "cii"),
		"unknown check": CheckItem("x", "1", ""), "unknown version": CheckItem("a", "2", ""), "unknown syntax": CheckItem("a", "1", "ubl"),
		"unknown schema": SchemaItem("cii", "x"),
	} {
		_, err := k.Fetch(t.Context(), []Item{item}, yes)
		var open *LicenseRequiredError
		if err == nil || errors.As(err, &open) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	for key := range k.store.data {
		if strings.HasPrefix(key, "file/") {
			t.Errorf("%s was saved", key)
		}
	}
	// Redirects stay on https.
	k.web.redirect["https://files.example/a1.xslt"] = "http://files.example/a1.xslt"
	k.web.pages["http://files.example/a1.xslt"] = []byte("a1")
	if _, err := k.Fetch(t.Context(), []Item{CheckItem("a", "1", "")}, yes); err == nil {
		t.Error("followed a redirect to http")
	}
}

func TestUnzipRefuses(t *testing.T) {
	for name, data := range map[string][]byte{
		"path that leads out": archive(t, entry{"../a", "x", 0}),
		"absolute path":       archive(t, entry{"/a", "x", 0}),
		"backslash":           archive(t, entry{`a\b`, "x", 0}),
		"same path twice":     archive(t, entry{"a", "x", 0}, entry{"a", "y", 0}),
		"link":                archive(t, entry{"a", "/etc/passwd", fs.ModeSymlink | 0o777}),
		"too large":           archive(t, entry{"a", strings.Repeat("0", maxFile+1), 0}),
		"no archive":          []byte("text"),
	} {
		if _, err := unzip(data, func(string) bool { return true }); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestConcurrentUse(t *testing.T) {
	k := newKit(t)
	k.use(dependent())
	serveFiles(k, "a1", "b1")
	h := hash([]byte("the licence"))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := k.Update(t.Context()); err != nil {
				t.Error(err)
			}
			if _, err := k.Fetch(t.Context(), []Item{CheckItem("b", "1", "")},
				Answer{licenseA, h, AcceptAlways}, Answer{licenseB, h, AcceptAlways}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}
