// Package updater reads the signed directory of checks that
// github.com/tim-riep/invoice-checker-updates publishes, or another repository
// of the same form.
//
// It finds and verifies releases, asks the application before a new major and
// before anything under a licence is downloaded, and keeps a cache. It never
// writes anything itself: all that has to last goes through [Store], which the
// application provides.
package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultRepository publishes the checks unless Config names another.
const DefaultRepository = "tim-riep/invoice-checker-updates"

//go:embed root.crt
var defaultRoot []byte

// Store keeps data for the library. It can be shared by several instances, and
// it has to be safe for concurrent use.
//
// Keys are made of the characters a-z, 0-9, ".", "_", "-" and "/", never start
// or end with "/" and have no empty, "." or ".." parts, so they can be used as
// relative paths.
//
//	release/<owner>/<repository>   the release in use, also the memory of which major was confirmed
//	license/<sha256>               lasting consents
//	crl/<sha256>                   revocation lists
//	file/<sha256>                  downloaded files; may be deleted at any time
type Store interface {
	// Load returns what was last saved under key, or an error that wraps
	// fs.ErrNotExist.
	Load(ctx context.Context, key string) ([]byte, error)
	// Save replaces what is stored under key, completely or not at all.
	Save(ctx context.Context, key string, data []byte) error
}

// Config sets up an [Updater]. Store and Engine are required.
type Config struct {
	Store Store
	// Engine is the version of the application, such as "1.3". Checks with a
	// higher minEngine are not used.
	Engine string

	// Repository on GitHub, owner/name. Empty means DefaultRepository.
	Repository string
	// Root is the root certificate that releases of Repository lead to. It is
	// required for a repository other than the default, and must be left out
	// for the default to use the built-in one.
	Root *x509.Certificate

	// HTTPClient is used for all requests, for example with a proxy. Redirects
	// are followed over https only, whatever it says. Empty means a client with
	// timeouts.
	HTTPClient *http.Client
	// Now is the clock. Empty means time.Now.
	Now func() time.Time
}

// Updater reads the releases of one repository. It is safe for concurrent use.
type Updater struct {
	store  Store
	engine engineVersion
	repo   string
	root   *x509.Certificate
	now    func() time.Time
	web    *web

	updating sync.Mutex // held by Update and Confirm
	consents sync.Mutex // held while a consent is read and written back

	parsed sync.Mutex // guards last
	last   verified
}

// verified is a release whose signature holds, kept to save the work.
type verified struct {
	doc     []byte
	release *Release
	chain   []*x509.Certificate
}

var repository = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// New returns an Updater. It makes no requests.
func New(c Config) (*Updater, error) {
	if c.Store == nil {
		return nil, errors.New("updater: no Store")
	}
	engine, err := parseEngine(c.Engine)
	if err != nil {
		return nil, fmt.Errorf("updater: Engine: %w", err)
	}
	if c.Repository == "" {
		c.Repository = DefaultRepository
	}
	if !repository.MatchString(c.Repository) || strings.HasSuffix(c.Repository, "/.") || strings.HasSuffix(c.Repository, "/..") {
		return nil, fmt.Errorf("updater: Repository %q is not of the form owner/name", c.Repository)
	}
	if c.Root == nil {
		if !strings.EqualFold(c.Repository, DefaultRepository) {
			return nil, fmt.Errorf("updater: Repository %s needs its Root certificate", c.Repository)
		}
		if c.Root, err = ParseCertificate(defaultRoot); err != nil {
			return nil, fmt.Errorf("updater: built-in root: %w", err)
		}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &Updater{store: c.Store, engine: engine, repo: c.Repository, root: c.Root, now: c.Now, web: newWeb(c.HTTPClient)}, nil
}

// ParseCertificate reads a certificate in PEM, for Config.Root.
func ParseCertificate(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("not a certificate in PEM")
	}
	return x509.ParseCertificate(block.Bytes)
}

// ErrNoRelease means that no major has been confirmed yet: call Update, show
// its NewMajor and call Confirm.
var ErrNoRelease = errors.New("no release has been confirmed yet")

// WarningCode says what a Warning is about.
type WarningCode string

const (
	// WarnSupportEnded: the major is no longer maintained. Checks go on with
	// the last state.
	WarnSupportEnded WarningCode = "support-ended"
	// WarnRevocation: a revocation list is missing, out of date or could not be
	// refreshed.
	WarnRevocation WarningCode = "revocation"
	// WarnUnreadable: the newest major cannot be used by this version of the
	// library, for example because its format is newer.
	WarnUnreadable WarningCode = "unreadable"
)

// Warning is something to show that does not stop a check.
type Warning struct {
	Code    WarningCode `json:"code"`
	Message string      `json:"message"`
}

// CheckInfo describes a check for people.
type CheckInfo struct {
	ID          string `json:"id"`
	Application string `json:"application"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Offer is a new major. It is used only once the application has passed it to
// Confirm. It can be stored as JSON until someone has decided.
type Offer struct {
	Major   int         `json:"major"`
	Number  int         `json:"number"`
	Checks  []CheckInfo `json:"checks"`  // all of it
	New     []CheckInfo `json:"new"`     // not in the major in use
	Removed []CheckInfo `json:"removed"` // only in the major in use
}

// Status is the result of an update.
type Status struct {
	// Release is the one in use, nil if none has been confirmed yet.
	Release *Release
	// Updated says that Release is newer than before.
	Updated bool
	// NewMajor is set if there is a major that has not been confirmed.
	NewMajor *Offer
	// Warnings are about the update. Those of Release are there.
	Warnings []Warning
}

// Release returns the release in use, verified again but without any request.
// The error is ErrNoRelease if there is none, and a *RevokedError if its
// certificate has been revoked.
func (u *Updater) Release(ctx context.Context) (*Release, error) {
	return u.stored(ctx, u.revocation(false))
}

// stored returns the release in the store. If it has been revoked it is
// returned with the error, for its number.
func (u *Updater) stored(ctx context.Context, rev *revocation) (*Release, error) {
	doc, err := u.store.Load(ctx, u.releaseKey())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoRelease
	}
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", u.releaseKey(), err)
	}
	r, err := u.verify(ctx, doc, rev)
	if err != nil {
		return r, fmt.Errorf("stored release: %w", err)
	}
	return r, nil
}

func (u *Updater) releaseKey() string { return "release/" + strings.ToLower(u.repo) }

// verify checks a release file completely. A revoked release is returned with
// a *RevokedError.
func (u *Updater) verify(ctx context.Context, doc []byte, rev *revocation) (*Release, error) {
	u.parsed.Lock()
	v := u.last
	u.parsed.Unlock()
	if v.release == nil || !bytes.Equal(v.doc, doc) {
		r, chain, err := verifySignature(doc, u.root, u.now())
		if err != nil {
			return nil, err
		}
		v = verified{bytes.Clone(doc), r, chain}
		u.parsed.Lock()
		u.last = v
		u.parsed.Unlock()
	}
	r := *v.release
	r.engine = u.engine
	warnings, err := rev.check(ctx, r.Tag(), v.chain)
	if r.supportEnded(u.now()) {
		warnings = append(warnings, Warning{WarnSupportEnded,
			fmt.Sprintf("major %d is maintained until %s only, there is a newer one", r.Major, r.SupportedUntil)})
	}
	r.Warnings = warnings
	return &r, err
}

// Update looks for newer releases. Within the major in use it changes to the
// newest one at once; a new major is only offered.
//
// If it fails, the release in use stays, and Release goes on returning it. The
// Status then holds what was found out until then, if it is not nil: when the
// release in use has been revoked, NewMajor may be the way out.
func (u *Updater) Update(ctx context.Context) (*Status, error) {
	u.updating.Lock()
	defer u.updating.Unlock()

	rev := u.revocation(true)
	current, currentErr := u.stored(ctx, rev)
	var revoked *RevokedError
	if currentErr != nil && !errors.Is(currentErr, ErrNoRelease) && !errors.As(currentErr, &revoked) {
		return nil, currentErr
	}

	status := &Status{}
	if currentErr == nil {
		status.Release = current
	}
	doc, err := u.latest(ctx)
	if err != nil {
		return status, err
	}
	newest, newestErr := u.verify(ctx, doc, rev)
	if newestErr != nil && (current == nil || ctx.Err() != nil) {
		return status, fmt.Errorf("latest release: %w", newestErr)
	}
	if newestErr != nil {
		status.Warnings = append(status.Warnings, Warning{WarnUnreadable, "latest release: " + newestErr.Error()})
	} else if current == nil || newest.Major > current.Major {
		status.NewMajor = offer(current, newest)
	}
	if current == nil {
		return status, nil // ErrNoRelease is no error here
	}

	if newestErr != nil || newest.Major != current.Major {
		// The latest release is of another major, so look for our own.
		newest = nil
		number, err := u.highest(ctx, current.Major)
		if err != nil {
			return status, err
		}
		if number > current.Number {
			if doc, err = u.download(ctx, current.Major, number); err != nil {
				return status, err
			}
			if newest, err = u.verify(ctx, doc, rev); err != nil {
				return status, fmt.Errorf("release %s: %w", tag(current.Major, number), err)
			}
			if newest.Major != current.Major || newest.Number != number {
				return status, fmt.Errorf("release %s holds %s", tag(current.Major, number), newest.Tag())
			}
		}
	}
	// Only a higher number is accepted, so that nobody can bring back an old
	// file.
	if newest != nil && newest.Number > current.Number {
		if added := missing(newest.publicChecks(), current.publicChecks()); len(added) > 0 {
			return status, fmt.Errorf("release %s adds the check %s without a new major", newest.Tag(), added[0].ID)
		}
		if err := u.save(ctx, u.releaseKey(), doc); err != nil {
			return status, err
		}
		status.Release, status.Updated = newest, true
		return status, nil
	}
	return status, currentErr // revoked, if nothing replaces it yet
}

func offer(current, newest *Release) *Offer {
	o := &Offer{Major: newest.Major, Number: newest.Number, Checks: newest.publicChecks()}
	var known []CheckInfo
	if current != nil {
		known = current.publicChecks()
	}
	o.New, o.Removed = missing(o.Checks, known), missing(known, o.Checks)
	return o
}

// missing returns the checks of a that are not in b.
func missing(a, b []CheckInfo) []CheckInfo {
	var out []CheckInfo
	for _, c := range a {
		if !slices.ContainsFunc(b, func(o CheckInfo) bool { return o.ID == c.ID }) {
			out = append(out, c)
		}
	}
	return out
}

// Confirm changes to the major of an offer, in its newest release. It fails if
// that has checks the offer did not show, and never goes back to a lower major.
func (u *Updater) Confirm(ctx context.Context, o Offer) (*Release, error) {
	u.updating.Lock()
	defer u.updating.Unlock()

	rev := u.revocation(true)
	current, err := u.stored(ctx, rev)
	var revoked *RevokedError
	if err != nil && !errors.Is(err, ErrNoRelease) && !errors.As(err, &revoked) {
		return nil, err
	}
	if current != nil && o.Major <= current.Major {
		return nil, fmt.Errorf("major %d cannot follow %s", o.Major, current.Tag())
	}

	doc, err := u.latest(ctx)
	if err != nil {
		return nil, err
	}
	r, err := u.verify(ctx, doc, rev)
	if err != nil || r.Major != o.Major {
		// Another major has come out since the offer.
		number, err := u.highest(ctx, o.Major)
		if err != nil {
			return nil, err
		}
		if doc, err = u.download(ctx, o.Major, number); err != nil {
			return nil, err
		}
		if r, err = u.verify(ctx, doc, rev); err != nil {
			return nil, fmt.Errorf("release %s: %w", tag(o.Major, number), err)
		}
		if r.Major != o.Major {
			return nil, fmt.Errorf("release %s holds %s", tag(o.Major, number), r.Tag())
		}
	}
	if r.Number < o.Number {
		return nil, fmt.Errorf("release %s is older than the one offered, %s", r.Tag(), tag(o.Major, o.Number))
	}
	if added := missing(r.publicChecks(), o.Checks); len(added) > 0 {
		return nil, fmt.Errorf("release %s has the check %s, which was not offered", r.Tag(), added[0].ID)
	}
	if err := u.save(ctx, u.releaseKey(), doc); err != nil {
		return nil, err
	}
	return r, nil
}

func (u *Updater) save(ctx context.Context, key string, data []byte) error {
	if err := u.store.Save(ctx, key, data); err != nil {
		return fmt.Errorf("save %s: %w", key, err)
	}
	return nil
}

func hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// engineVersion is major, minor and patch.
type engineVersion [3]int

func parseEngine(s string) (v engineVersion, err error) {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return v, fmt.Errorf("%q is not of the form 1.0 or 1.0.0", s)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strconv.Itoa(n) != p {
			return v, fmt.Errorf("%q is not of the form 1.0 or 1.0.0", s)
		}
		v[i] = n
	}
	return v, nil
}

// meets reports whether the engine is at least of version min, which has the
// form the schema demands.
func (v engineVersion) meets(min string) bool {
	m, err := parseEngine(min)
	return err == nil && slices.Compare(v[:], m[:]) >= 0
}
