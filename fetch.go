package updater

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
)

// Item is something that can be fetched: a version of a check or the official
// schema of a version of a syntax. Make it with CheckItem or SchemaItem.
type Item struct {
	Check   string `json:"check,omitempty"`
	Syntax  string `json:"syntax,omitempty"`
	Version string `json:"version"`
}

// CheckItem is a version of a check, with all it requires. If syntax is not
// empty, only the artifacts for that syntax are meant.
func CheckItem(check, version, syntax string) Item { return Item{check, syntax, version} }

// SchemaItem is the official schema of a version of a syntax.
func SchemaItem(syntax, version string) Item { return Item{"", syntax, version} }

func (i Item) String() string {
	if i.Check == "" {
		return "schema " + i.Syntax + " " + i.Version
	}
	return strings.TrimSpace(i.Check + " " + i.Version + " " + i.Syntax)
}

// Bundle is the content of an item, compared with its hashes.
type Bundle struct {
	Item      Item
	Artifacts []Content // in the order to run them
}

// Content is an artifact with its files.
type Content struct {
	Type     string // xsd, sch or xslt
	Syntaxes []string
	Order    int
	Entry    string // path of the file to start with
	// Files by path. The paths are relative, use "/" and stay below their
	// directory; references between the files work if they are stored that way.
	Files map[string][]byte
}

// Fetch returns the content of items and all they require, in the order to run
// it. What is in the store is taken from there, without any request.
//
// Anything else is downloaded, but only under licences the application has
// accepted, with answers or earlier with AcceptAlways. Otherwise the error is a
// *LicenseRequiredError with all licences that are open, and no artifact is
// requested. See LicenseText.
func (u *Updater) Fetch(ctx context.Context, items []Item, answers ...Answer) ([]Bundle, error) {
	r, err := u.Release(ctx)
	if err != nil {
		return nil, err
	}
	units, err := r.units(items)
	if err != nil {
		return nil, err
	}

	files := map[string][]byte{} // by hash
	var licenses []License
	for _, unit := range units {
		complete := true
		for _, s := range unit.sources {
			for _, f := range s.files {
				if err := u.cached(ctx, f.sha256, files); err != nil {
					return nil, err
				}
				complete = complete && files[f.sha256] != nil
			}
		}
		if complete {
			continue
		}
		i := slices.IndexFunc(licenses, func(l License) bool { return l.URL == unit.license.URL })
		if i < 0 {
			i = len(licenses)
			licenses = append(licenses, License{URL: unit.license.URL, SPDX: unit.license.SPDX})
		}
		licenses[i].Items = append(licenses[i].Items, unit.item)
	}
	if err := u.agree(ctx, licenses, answers); err != nil {
		return nil, err
	}

	archives := map[string][]byte{} // by hash, since artifacts often share one
	var out []Bundle
	for _, unit := range units {
		b := Bundle{Item: unit.item}
		for _, s := range unit.sources {
			if err := u.complete(ctx, s, files, archives); err != nil {
				return nil, fmt.Errorf("%s: %w", unit.item, err)
			}
			c := s.content
			c.Files = map[string][]byte{}
			for _, f := range s.files {
				c.Files[f.path] = files[f.sha256]
			}
			b.Artifacts = append(b.Artifacts, c)
		}
		out = append(out, b)
	}
	return out, nil
}

// Expand returns items and all they require, each once and in the order to run
// them. It makes no requests and needs no consent.
func (r *Release) Expand(items []Item) ([]Item, error) {
	units, err := r.units(items)
	if err != nil {
		return nil, err
	}
	var out []Item
	for _, n := range units {
		out = append(out, n.item)
	}
	return out, nil
}

// unit is an item with its own artifacts, without what it requires.
type unit struct {
	item    Item
	license LicenseLink
	sources []source
}

// source is an artifact and where its files come from: one archive, or a
// download for each file.
type source struct {
	content Content // without Files
	archive *Download
	files   []sourceFile
}

type sourceFile struct {
	path, sha256 string
	urls         []string // none if it comes from the archive
}

// units lists items and what they require, each once, in the order to run them.
func (r *Release) units(items []Item) ([]unit, error) {
	var out []unit
	add := func(n unit) {
		if !slices.ContainsFunc(out, func(o unit) bool { return o.item == n.item }) {
			out = append(out, n)
		}
	}
	for _, item := range items {
		if item.Check == "" {
			n, err := r.schemaUnit(item)
			if err != nil {
				return nil, err
			}
			add(n)
			continue
		}
		if c := r.Check(item.Check); c != nil && c.Internal {
			return nil, fmt.Errorf("check %s is internal, it runs only if another one requires it", item.Check)
		}
		all, err := r.closure(item.Check, item.Version)
		if err != nil {
			return nil, err
		}
		for _, q := range all {
			n, err := r.checkUnit(CheckItem(q.Check, q.Version, item.Syntax))
			if err != nil {
				return nil, err
			}
			add(n)
		}
	}
	return out, nil
}

func (r *Release) schemaUnit(item Item) (unit, error) {
	n := unit{item: item}
	s := r.Syntax(item.Syntax)
	if s == nil || s.Version(item.Version) == nil {
		return n, fmt.Errorf("%s is not in release %s", item, r.Tag())
	}
	v := s.Version(item.Version)
	n.license = v.License
	src := source{content: Content{Type: "xsd", Syntaxes: []string{s.ID}, Order: 1}}
	for _, f := range v.Schema {
		src.files = append(src.files, sourceFile{f.Path, f.SHA256, f.URLs})
		if f.Entry {
			src.content.Entry = f.Path
		}
	}
	n.sources = []source{src}
	return n, nil
}

func (r *Release) checkUnit(item Item) (unit, error) {
	c := r.Check(item.Check)
	v := c.Version(item.Version)
	n := unit{item: item, license: v.License}
	if !r.engine.meets(c.MinEngine) {
		return n, fmt.Errorf("check %s needs version %s of the application", c.ID, c.MinEngine)
	}
	for _, a := range v.Artifacts {
		if item.Syntax != "" && !slices.Contains(a.Syntaxes(), item.Syntax) {
			continue
		}
		src := source{content: Content{Type: a.Type, Syntaxes: a.Syntaxes(), Order: a.Order}}
		if a.Archive != nil {
			src.archive = a.Archive
			for _, f := range a.Files {
				src.files = append(src.files, sourceFile{f.Path, f.SHA256, nil})
				if f.Entry {
					src.content.Entry = f.Path
				}
			}
		} else {
			name := path.Base(a.Download.URLs[0])
			if !safePath(name) {
				name = "artifact." + a.Type
			}
			src.content.Entry = name
			src.files = []sourceFile{{name, a.Download.SHA256, a.Download.URLs}}
		}
		n.sources = append(n.sources, src)
	}
	if len(n.sources) == 0 {
		return n, fmt.Errorf("%s %s has nothing for the syntax %s", c.ID, v.ID, item.Syntax)
	}
	slices.SortStableFunc(n.sources, func(a, b source) int { return a.content.Order - b.content.Order })
	return n, nil
}

func fileKey(sha256 string) string { return "file/" + sha256 }

// cached adds a file from the store to files, if it is there and as it should
// be.
func (u *Updater) cached(ctx context.Context, sha256 string, files map[string][]byte) error {
	if files[sha256] != nil {
		return nil
	}
	data, err := u.store.Load(ctx, fileKey(sha256))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("load %s: %w", fileKey(sha256), err)
	}
	if hash(data) == sha256 {
		files[sha256] = nonNil(data)
	}
	return nil
}

// nonNil keeps an empty file apart from a missing one.
func nonNil(data []byte) []byte {
	if data == nil {
		return []byte{}
	}
	return data
}

// complete downloads the files of a source that are not in files yet, compares
// them with their hashes and saves them.
func (u *Updater) complete(ctx context.Context, s source, files, archives map[string][]byte) error {
	missing := map[string]string{} // path to hash
	for _, f := range s.files {
		if files[f.sha256] == nil {
			missing[f.path] = f.sha256
		}
	}
	if len(missing) == 0 {
		return nil
	}
	got := map[string][]byte{}
	if s.archive != nil {
		data, err := archives[s.archive.SHA256], error(nil)
		if data == nil {
			if data, err = u.any(ctx, s.archive.URLs, s.archive.SHA256); err != nil {
				return err
			}
			archives[s.archive.SHA256] = data
		}
		if got, err = unzip(data, func(p string) bool { return missing[p] != "" }); err != nil {
			return err
		}
	} else {
		for _, f := range s.files {
			if missing[f.path] == "" {
				continue
			}
			data, err := u.any(ctx, f.urls, f.sha256)
			if err != nil {
				return err
			}
			got[f.path] = data
		}
	}
	for p, want := range missing {
		data, ok := got[p]
		if !ok {
			return fmt.Errorf("%s is not in the archive", p)
		}
		if h := hash(data); h != want {
			return fmt.Errorf("%s: SHA-256 is %s, expected %s", p, h, want)
		}
		if err := u.save(ctx, fileKey(want), data); err != nil {
			return err
		}
		files[want] = nonNil(data)
	}
	return nil
}

// any tries links to the same content in turn until one has the right hash.
func (u *Updater) any(ctx context.Context, urls []string, sha256 string) ([]byte, error) {
	var errs []error
	for _, link := range urls {
		r, err := u.web.get(ctx, link, maxDownload)
		if err == nil {
			h := hash(r.body)
			if h == sha256 {
				return r.body, nil
			}
			err = fmt.Errorf("%s: SHA-256 is %s, expected %s", link, h, sha256)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}
