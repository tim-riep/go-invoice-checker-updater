package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Decision is what the application says about a licence.
type Decision string

const (
	// Deny refuses the licence. Nothing is downloaded.
	Deny Decision = "deny"
	// AcceptOnce accepts the licence for one call of Fetch.
	AcceptOnce Decision = "once"
	// AcceptAlways accepts the licence from now on, as long as the same place
	// has the same text. See Answer.
	AcceptAlways Decision = "always"
)

// License is a licence that has to be accepted before a download.
type License struct {
	URL  string `json:"url"`
	SPDX string `json:"spdx,omitempty"` // empty if it has no SPDX identifier
	// Items are what would be downloaded under it.
	Items []Item `json:"items"`
	// Changed says that a text at this place was accepted before, but it is now
	// another one.
	Changed bool `json:"changed"`
}

// LicenseText is the text of a licence as it is now. It can also be a web page
// or a schema with the licence in a comment.
type LicenseText struct {
	URL         string
	SHA256      string
	ContentType string // as sent by the server
	Text        []byte
}

// Answer returns the decision about this text, for Fetch.
func (t *LicenseText) Answer(d Decision) Answer { return Answer{t.URL, t.SHA256, d} }

// Answer is a decision about the text of a licence, named by its hash. If the
// text at URL is another one by the time of the download, the answer does not
// count.
//
// AcceptAlways is remembered for the place and the hash. The place is the URL
// without the commit in it, so that a new version of the rules under the
// unchanged licence of the same repository does not ask again.
type Answer struct {
	URL      string   `json:"url"`
	SHA256   string   `json:"sha256"`
	Decision Decision `json:"decision"`
}

// LicenseRequiredError says that a download needs the consent of the
// application: show the licences, read them with LicenseText and call Fetch
// again with an Answer for each.
type LicenseRequiredError struct{ Licenses []License }

func (e *LicenseRequiredError) Error() string {
	return "these licences have to be accepted first: " + urls(e.Licenses)
}

// LicenseDeniedError says that the application refused a licence.
type LicenseDeniedError struct{ Licenses []License }

func (e *LicenseDeniedError) Error() string {
	return "these licences were refused: " + urls(e.Licenses)
}

func urls(licenses []License) string {
	var out []string
	for _, l := range licenses {
		out = append(out, l.URL)
	}
	return strings.Join(out, ", ")
}

const maxLicense = 16 << 20

// LicenseText downloads the text of a licence.
func (u *Updater) LicenseText(ctx context.Context, l License) (*LicenseText, error) {
	r, err := u.web.get(ctx, l.URL, maxLicense)
	if err != nil {
		return nil, fmt.Errorf("licence: %w", err)
	}
	if len(bytes.TrimSpace(r.body)) == 0 {
		return nil, fmt.Errorf("licence: %s is empty", l.URL)
	}
	return &LicenseText{l.URL, hash(r.body), r.contentType, r.body}, nil
}

// ForgetLicense takes back every AcceptAlways for the place of a licence. What
// has been downloaded stays in the store.
func (u *Updater) ForgetLicense(ctx context.Context, url string) error {
	u.consents.Lock()
	defer u.consents.Unlock()
	return u.saveConsent(ctx, consent{Place: place(url)})
}

// agree checks that every licence has been accepted, now or before. It returns
// an error otherwise.
func (u *Updater) agree(ctx context.Context, licenses []License, answers []Answer) error {
	var denied, open []License
	given := map[string]Answer{}
	for _, a := range answers {
		if a.Decision != Deny && a.Decision != AcceptOnce && a.Decision != AcceptAlways {
			return fmt.Errorf("unknown decision %q about %s", a.Decision, a.URL)
		}
		if old, ok := given[a.URL]; ok && old != a {
			return fmt.Errorf("two different answers about %s", a.URL)
		}
		given[a.URL] = a
	}
	for _, l := range licenses {
		if given[l.URL].Decision == Deny {
			denied = append(denied, l)
		}
	}
	if len(denied) > 0 {
		return &LicenseDeniedError{denied}
	}
	for _, l := range licenses {
		ok, err := u.accepted(ctx, &l, given[l.URL])
		if err != nil {
			return err
		}
		if !ok {
			open = append(open, l)
		}
	}
	if len(open) > 0 {
		return &LicenseRequiredError{open}
	}
	return nil
}

// accepted compares the text as it is now with the answer and earlier consents.
// Without either there is nothing to compare, and no request is made.
func (u *Updater) accepted(ctx context.Context, l *License, a Answer) (bool, error) {
	c, err := u.loadConsent(ctx, l.URL)
	if err != nil {
		return false, err
	}
	if a.Decision == "" && len(c.SHA256) == 0 {
		return false, nil
	}
	text, err := u.LicenseText(ctx, *l)
	if err != nil {
		return false, err
	}
	if slices.Contains(c.SHA256, text.SHA256) {
		return true, nil
	}
	if a.Decision == "" || a.SHA256 != text.SHA256 {
		l.Changed = true
		return false, nil
	}
	if a.Decision == AcceptAlways {
		return true, u.remember(ctx, *text)
	}
	return true, nil
}

// remember adds a text to those accepted for good.
func (u *Updater) remember(ctx context.Context, t LicenseText) error {
	u.consents.Lock()
	defer u.consents.Unlock()
	c, err := u.loadConsent(ctx, t.URL)
	if err != nil || slices.Contains(c.SHA256, t.SHA256) {
		return err
	}
	c.SHA256 = append(c.SHA256, t.SHA256)
	return u.saveConsent(ctx, c)
}

// consent are the texts accepted for good at one place.
type consent struct {
	Place  string   `json:"place"`
	SHA256 []string `json:"sha256"`
}

func (u *Updater) loadConsent(ctx context.Context, url string) (consent, error) {
	c := consent{Place: place(url)}
	data, err := u.store.Load(ctx, consentKey(c.Place))
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("load %s: %w", consentKey(c.Place), err)
	}
	var stored consent
	if err := json.Unmarshal(data, &stored); err != nil {
		return c, fmt.Errorf("%s: %w", consentKey(c.Place), err)
	}
	if stored.Place != c.Place {
		return c, fmt.Errorf("%s belongs to %s", consentKey(c.Place), stored.Place)
	}
	return stored, nil
}

func (u *Updater) saveConsent(ctx context.Context, c consent) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return u.save(ctx, consentKey(c.Place), data)
}

func consentKey(place string) string { return "license/" + hash([]byte(place)) }

var commit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// place is a URL without the full commit in its path.
func place(link string) string {
	p, err := url.Parse(link)
	if err != nil {
		return link
	}
	parts := strings.Split(p.EscapedPath(), "/")
	for i, part := range parts {
		if commit.MatchString(part) {
			parts[i] = "*"
		}
	}
	out := strings.ToLower(p.Host) + strings.Join(parts, "/")
	if p.RawQuery != "" {
		out += "?" + p.RawQuery
	}
	return out
}
