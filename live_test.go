package updater

import (
	"os"
	"testing"
	"time"
)

// TestLive reads the real repository: UPDATER_LIVE=1 go test -run Live -v .
func TestLive(t *testing.T) {
	if os.Getenv("UPDATER_LIVE") == "" {
		t.Skip("set UPDATER_LIVE to use the network")
	}
	store := &memStore{data: map[string][]byte{}}
	u, err := New(Config{Store: store, Engine: "1.3"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// Begin with the very first release, to see the way from there.
	first, err := u.download(ctx, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.save(ctx, u.releaseKey(), first); err != nil {
		t.Fatal(err)
	}
	s, err := u.Update(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("in use: %s, warnings %v", s.Release.Tag(), s.Release.Warnings)
	r := s.Release
	if s.NewMajor != nil {
		t.Logf("offered: %+v", *s.NewMajor)
		if r, err = u.Confirm(ctx, *s.NewMajor); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("in use: %s, warnings %v", r.Tag(), r.Warnings)

	const xrechnung = "urn:cen.eu:en16931:2017#compliant#urn:xeinkauf.de:kosit:xrechnung_3.0"
	var items []Item
	for _, syntax := range []string{"cii", "ubl-invoice", "ubl-creditnote"} {
		selected, err := r.Select(Query{ApplicationInvoice, syntax, xrechnung, time.Now().Format(dateLayout), "DE"})
		if err != nil || len(selected.Items) == 0 {
			t.Fatalf("%s: got %+v, %v", syntax, selected, err)
		}
		items = append(items, selected.Items...)
		if d := r.Syntax(syntax); d != nil {
			items = append(items, SchemaItem(syntax, d.Versions[0].ID))
		}
	}
	_, err = u.Fetch(ctx, items)
	var answers []Answer
	for _, l := range required(t, err) {
		text, err := u.LicenseText(ctx, l)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("licence %q %s (%s, %d bytes) for %v", l.SPDX, l.URL, text.ContentType, len(text.Text), l.Items)
		answers = append(answers, text.Answer(AcceptAlways))
	}
	bundles, err := u.Fetch(ctx, items, answers...)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bundles {
		for _, a := range b.Artifacts {
			t.Logf("%s: %s %s, %d files, entry has %d bytes", b.Item, a.Type, a.Entry, len(a.Files), len(a.Files[a.Entry]))
		}
	}
	// Everything is in the store now, so this needs no answers.
	if _, err := u.Fetch(ctx, items); err != nil {
		t.Error(err)
	}
}
