package updater

import (
	"encoding/xml"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

const (
	namespace  = "urn:riep-tech:invoice-checker:updates:1"
	assetName  = "invoice-checker-updates.xml"
	dateLayout = "2006-01-02"
	timeLayout = "2006-01-02T15:04:05Z"

	// maxSchemaVersion is the newest format this library reads.
	maxSchemaVersion = 4
	// firstApplications is the first format that defines the applications.
	firstApplications = 3
)

// ApplicationInvoice is the application of electronic invoices. Everything in
// releases with a SchemaVersion below 3 belongs to it.
const ApplicationInvoice = "invoice"

// UsageAlways is the id of the usage whose checks apply to every document of a
// country, whatever its identifier.
const UsageAlways = "ALWAYS"

// Status of a version.
const (
	StatusActive    = "active"
	StatusWithdrawn = "withdrawn"
)

// Release is the verified content of a release file. It is shared between
// callers and must not be changed.
type Release struct {
	SchemaVersion int    `xml:"schemaVersion,attr"`
	Major         int    `xml:"major,attr"`
	Number        int    `xml:"number,attr"`
	Issued        string `xml:"issued,attr"` // UTC, 2006-01-02T15:04:05Z
	Commit        string `xml:"commit,attr"`
	// SupportedUntil is the last day of maintenance, empty while the major has
	// no successor.
	SupportedUntil string        `xml:"supportedUntil,attr"`
	Applications   []Application `xml:"application"` // never empty
	Syntaxes       []Syntax      `xml:"syntax"`      // none in files with SchemaVersion 1
	Countries      []Country     `xml:"country"`     // none in files with SchemaVersion below 4
	Checks         []Check       `xml:"check"`

	// Warnings do not stop a check but must be visible in its result.
	Warnings []Warning `xml:"-"`

	engine engineVersion
}

// Tag is the version of the release, such as v6.0.
func (r *Release) Tag() string { return tag(r.Major, r.Number) }

func tag(major, number int) string { return fmt.Sprintf("v%d.%d", major, number) }

func parseTag(s string) (major, number int, ok bool) {
	if n, err := fmt.Sscanf(s, "v%d.%d", &major, &number); err != nil || n != 2 {
		return 0, 0, false
	}
	return major, number, major > 0 && number >= 0 && tag(major, number) == s
}

// Application is a kind of document that is checked, such as invoices. Every
// syntax and check belongs to one.
type Application struct {
	ID          string `xml:"id,attr"`
	Name        string `xml:"name"`
	Description string `xml:"description"`
}

// Syntax says what the id of a syntax stands for: the root element of its
// documents, and its versions.
type Syntax struct {
	ID          string `xml:"id,attr"`
	Application string `xml:"application,attr"`
	Namespace   string `xml:"namespace,attr"`
	Root        string `xml:"root,attr"`
	Name        string `xml:"name"`
	// DocumentIdentifier is nil in files with SchemaVersion below 4.
	DocumentIdentifier *DocumentIdentifier `xml:"documentIdentifier"`
	Versions           []SyntaxVersion     `xml:"version"`
}

// DocumentIdentifier says where a document has its identifier, the value to
// pass to Select. A document may have none there, or several.
type DocumentIdentifier struct {
	// Path is an XPath from the root element, made of element names with
	// prefixes only, such as "a:Context/b:ID".
	Path string `xml:"path,attr"`
	// Namespaces bind the prefixes of Path. The document may use others.
	Namespaces []NamespaceBinding `xml:"namespace"`
}

// NamespaceBinding binds a prefix.
type NamespaceBinding struct {
	Prefix string `xml:"prefix,attr"`
	URI    string `xml:"uri,attr"`
}

// Country says what is checked in a country, for the documents of one
// application. How to find the country of a document is up to the application.
type Country struct {
	Code        string  `xml:"code,attr"` // ISO 3166-1 alpha-2, such as DE
	Application string  `xml:"application,attr"`
	Usages      []Usage `xml:"usage"`
}

// Usage is a list of checks for one purpose.
type Usage struct {
	ID     string     `xml:"id,attr"` // can be UsageAlways
	Name   string     `xml:"name"`    // empty for UsageAlways
	Checks []CheckRef `xml:"check"`
}

// CheckRef names a check without a version, which follows from the date.
type CheckRef struct {
	ID string `xml:"ref,attr"`
}

// SyntaxVersion is a version of a syntax with the files of its official schema.
type SyntaxVersion struct {
	ID      string       `xml:"id,attr"`
	Schema  []SchemaFile `xml:"schema>file"`
	License LicenseLink  `xml:"license"`
}

// SchemaFile is a file of a schema.
type SchemaFile struct {
	Path   string   `xml:"path,attr"`
	SHA256 string   `xml:"sha256,attr"`
	Entry  bool     `xml:"entry,attr"`
	URLs   []string `xml:"url"`
}

// Check is one kind of check with all its versions.
type Check struct {
	ID          string `xml:"id,attr"`
	Application string `xml:"application,attr"`
	MinEngine   string `xml:"minEngine,attr"`
	// Internal checks run only because another check requires them. They must
	// not be offered on their own.
	Internal    bool         `xml:"internal,attr"`
	Name        string       `xml:"name"`
	Description string       `xml:"description"`
	Identifiers []Identifier `xml:"identifier"` // of all versions
	Versions    []Version    `xml:"version"`
}

// Identifier is a value that documents name their rules with, for invoices
// BT-24, and what it stands for: CORE, CIUS or EXTENSION.
type Identifier struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

// Version is one published version of the rules of a check. Dates have the
// form 2006-01-02.
type Version struct {
	ID          string       `xml:"id,attr"`
	Published   string       `xml:"published,attr"`
	ValidFrom   string       `xml:"validFrom,attr"`
	ValidTo     string       `xml:"validTo,attr"`
	Status      string       `xml:"status,attr"`
	Reason      string       `xml:"reason"`     // of the withdrawal
	Identifiers []Identifier `xml:"identifier"` // in addition to those of the check
	Requires    []Requires   `xml:"requires"`
	Artifacts   []Artifact   `xml:"artifact"`
	License     LicenseLink  `xml:"license"`
}

// Requires names one version of another check.
type Requires struct {
	Check   string `xml:"check,attr"`
	Version string `xml:"version,attr"`
}

// Artifact is a schema, Schematron or stylesheet. It has either a Download or
// an Archive with Files.
type Artifact struct {
	Type     string        `xml:"type,attr"`   // xsd, sch or xslt
	Syntax   string        `xml:"syntax,attr"` // separated by spaces
	Order    int           `xml:"order,attr"`
	Download *Download     `xml:"download"`
	Archive  *Download     `xml:"archive"`
	Files    []ArchiveFile `xml:"file"`
}

// Syntaxes are the syntaxes the artifact applies to.
func (a Artifact) Syntaxes() []string { return strings.Fields(a.Syntax) }

// Download is content with one hash at one or more places.
type Download struct {
	SHA256 string   `xml:"sha256,attr"`
	URLs   []string `xml:"url"`
}

// ArchiveFile is a file inside an archive.
type ArchiveFile struct {
	Path   string `xml:"path,attr"`
	SHA256 string `xml:"sha256,attr"`
	Entry  bool   `xml:"entry,attr"`
}

// LicenseLink leads to the text of a licence.
type LicenseLink struct {
	SPDX string `xml:"spdx,attr"` // empty if the licence has no SPDX identifier
	URL  string `xml:"url,attr"`
}

// Application returns the application with an id, or nil.
func (r *Release) Application(id string) *Application {
	for i := range r.Applications {
		if r.Applications[i].ID == id {
			return &r.Applications[i]
		}
	}
	return nil
}

// Check returns the check with an id, or nil.
func (r *Release) Check(id string) *Check {
	for i := range r.Checks {
		if r.Checks[i].ID == id {
			return &r.Checks[i]
		}
	}
	return nil
}

// Country returns the country with a code for an application, or nil.
func (r *Release) Country(code, application string) *Country {
	for i := range r.Countries {
		if r.Countries[i].Code == code && r.Countries[i].Application == application {
			return &r.Countries[i]
		}
	}
	return nil
}

// Usage returns the usage with an id, or nil.
func (c *Country) Usage(id string) *Usage {
	for i := range c.Usages {
		if c.Usages[i].ID == id {
			return &c.Usages[i]
		}
	}
	return nil
}

// Syntax returns the syntax with an id, or nil.
func (r *Release) Syntax(id string) *Syntax {
	for i := range r.Syntaxes {
		if r.Syntaxes[i].ID == id {
			return &r.Syntaxes[i]
		}
	}
	return nil
}

// Version returns the version with an id, or nil.
func (c *Check) Version(id string) *Version {
	for i := range c.Versions {
		if c.Versions[i].ID == id {
			return &c.Versions[i]
		}
	}
	return nil
}

// Version returns the version with an id, or nil.
func (s *Syntax) Version(id string) *SyntaxVersion {
	for i := range s.Versions {
		if s.Versions[i].ID == id {
			return &s.Versions[i]
		}
	}
	return nil
}

// publicChecks are the checks that may be offered.
func (r *Release) publicChecks() []CheckInfo {
	var out []CheckInfo
	for _, c := range r.Checks {
		if !c.Internal {
			out = append(out, CheckInfo{ID: c.ID, Application: c.Application, Name: c.Name, Description: c.Description})
		}
	}
	return out
}

func parseRelease(doc []byte) (*Release, error) {
	var r struct {
		XMLName xml.Name `xml:"urn:riep-tech:invoice-checker:updates:1 updates"`
		Release
	}
	if err := xml.Unmarshal(doc, &r); err != nil {
		return nil, err
	}
	r.Release.fillApplications()
	return &r.Release, r.Release.validate()
}

// fillApplications adds what older formats leave out.
func (r *Release) fillApplications() {
	if r.SchemaVersion >= firstApplications {
		return
	}
	r.Applications = []Application{{ApplicationInvoice, "Electronic invoices",
		"Invoices and credit notes with the semantic model of EN 16931"}}
	for i := range r.Syntaxes {
		r.Syntaxes[i].Application = ApplicationInvoice
	}
	for i := range r.Checks {
		r.Checks[i].Application = ApplicationInvoice
	}
}

// validate checks what the schema cannot and what the rest of the library
// relies on.
func (r *Release) validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	syntaxes := map[string]bool{}
	for _, s := range r.Syntaxes {
		if syntaxes[s.ID] {
			fail("syntax %s exists twice", s.ID)
		}
		syntaxes[s.ID] = true
		versions := map[string]bool{}
		for _, v := range s.Versions {
			if versions[v.ID] {
				fail("syntax %s %s exists twice", s.ID, v.ID)
			}
			versions[v.ID] = true
			var files []ArchiveFile
			for _, f := range v.Schema {
				files = append(files, ArchiveFile{Path: f.Path, Entry: f.Entry})
			}
			if err := checkFiles(files); err != nil {
				fail("syntax %s %s: %w", s.ID, v.ID, err)
			}
		}
	}
	checks := map[string]bool{}
	for _, c := range r.Checks {
		if checks[c.ID] {
			fail("check %s exists twice", c.ID)
		}
		checks[c.ID] = true
		versions := map[string]bool{}
		for _, v := range c.Versions {
			if versions[v.ID] {
				fail("%s %s exists twice", c.ID, v.ID)
			}
			versions[v.ID] = true
			for _, q := range v.Requires {
				dep := r.Check(q.Check)
				if dep == nil || dep.Version(q.Version) == nil {
					fail("%s %s requires %s %s, which is not in the release", c.ID, v.ID, q.Check, q.Version)
				} else if dep.Application != c.Application {
					fail("%s %s requires %s of another application", c.ID, v.ID, q.Check)
				}
			}
			for _, a := range v.Artifacts {
				if a.Archive == nil {
					continue
				}
				if err := checkFiles(a.Files); err != nil {
					fail("%s %s: %w", c.ID, v.ID, err)
				}
			}
		}
	}
	if len(errs) == 0 {
		for _, c := range r.Checks {
			for _, v := range c.Versions {
				if _, err := r.closure(c.ID, v.ID); err != nil {
					return err
				}
			}
		}
	}
	return errors.Join(errs...)
}

func checkFiles(files []ArchiveFile) error {
	entries, seen := 0, map[string]bool{}
	for _, f := range files {
		if !safePath(f.Path) {
			return fmt.Errorf("unsafe path %q", f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("path %q is listed twice", f.Path)
		}
		seen[f.Path] = true
		if f.Entry {
			entries++
		}
	}
	if entries != 1 {
		return fmt.Errorf("expected exactly one entry file, found %d", entries)
	}
	return nil
}

// safePath reports whether a path is relative, uses slashes, is in its
// simplest form and stays inside its directory.
func safePath(p string) bool {
	return p != "" && p != "." && !strings.ContainsAny(p, "\\:\x00") && !path.IsAbs(p) &&
		path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../")
}

// closure returns a version and all it requires, in the order to run them:
// what is required comes first, the version itself last.
func (r *Release) closure(check, version string) ([]Requires, error) {
	const visiting, done = 1, 2
	var out []Requires
	state := map[Requires]int{}
	var visit func(Requires) error
	visit = func(at Requires) error {
		switch state[at] {
		case visiting:
			return fmt.Errorf("%s %s requires itself", at.Check, at.Version)
		case done:
			return nil
		}
		state[at] = visiting
		c := r.Check(at.Check)
		if c == nil || c.Version(at.Version) == nil {
			return fmt.Errorf("%s %s is not in release %s", at.Check, at.Version, r.Tag())
		}
		for _, q := range c.Version(at.Version).Requires {
			if err := visit(q); err != nil {
				return err
			}
		}
		state[at] = done
		out = append(out, at)
		return nil
	}
	err := visit(Requires{check, version})
	return out, err
}

func (r *Release) supportEnded(now time.Time) bool {
	// Dates have the form YYYY-MM-DD, so their order is that of the text.
	return r.SupportedUntil != "" && now.UTC().Format(dateLayout) > r.SupportedUntil
}
