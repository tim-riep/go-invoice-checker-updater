package updater

import (
	"fmt"
	"slices"
	"time"
)

// Query describes a document to check.
type Query struct {
	Application string // such as ApplicationInvoice
	Syntax      string // id, see SyntaxOf
	// Identifier is what the document names its rules with, character by
	// character. For invoices it is BT-24.
	Identifier string
	// Date selects the version, in the form 2006-01-02. For invoices it is the
	// day they were received, or today.
	Date string
	// Country is optional, an ISO 3166-1 alpha-2 code such as DE. It adds the
	// checks that apply to every document there, see UsageAlways. A country the
	// release does not know adds nothing.
	Country string
}

// Selection says which versions apply to a document.
type Selection struct {
	// Items are what to pass to Fetch. If there are none, the result must say
	// so and not look like a passed check.
	Items []Item
	// Skipped are checks that know the identifier, or belong to the country, but
	// do not apply.
	Skipped []Skipped
}

// Skipped is a check that does not apply, and why.
type Skipped struct {
	Check  string
	Reason string
}

// Select returns the checks of an application that apply to a document, each in
// the version that was in force on its date.
//
// A check that applies to every document of the country is left out if another
// one requires it already: then the version counts that the other one names.
func (r *Release) Select(q Query) (Selection, error) {
	var s Selection
	if _, err := time.Parse(dateLayout, q.Date); err != nil {
		return s, fmt.Errorf("date: %w", err)
	}
	if r.Application(q.Application) == nil {
		return s, fmt.Errorf("release %s does not know the application %q", r.Tag(), q.Application)
	}
	covered := map[string]bool{} // checks that run, on their own or as a requirement
	apply := func(c *Check, always bool) error {
		v, reason := r.choose(c, q, always)
		if v == nil {
			s.Skipped = append(s.Skipped, Skipped{c.ID, reason})
			return nil
		}
		s.Items = append(s.Items, CheckItem(c.ID, v.ID, q.Syntax))
		all, err := r.closure(c.ID, v.ID)
		for _, required := range all {
			covered[required.Check] = true
		}
		return err
	}
	for i := range r.Checks {
		c := &r.Checks[i]
		if c.Internal || c.Application != q.Application || !c.knows(q.Identifier) {
			continue
		}
		if err := apply(c, false); err != nil {
			return s, err
		}
	}
	country := r.Country(q.Country, q.Application)
	if country == nil || country.Usage(UsageAlways) == nil {
		return s, nil
	}
	for _, ref := range country.Usage(UsageAlways).Checks {
		if covered[ref.ID] {
			continue
		}
		// It may have been skipped above only for its identifier.
		s.Skipped = slices.DeleteFunc(s.Skipped, func(x Skipped) bool { return x.Check == ref.ID })
		if err := apply(r.Check(ref.ID), true); err != nil {
			return s, err
		}
	}
	return s, nil
}

// choose returns the version of a check that applies, or why none does. The
// identifier does not matter if the check applies always.
func (r *Release) choose(c *Check, q Query, always bool) (*Version, string) {
	if !r.engine.meets(c.MinEngine) {
		return nil, fmt.Sprintf("needs version %s of the application", c.MinEngine)
	}
	v := c.inForce(q.Date)
	switch {
	case v == nil:
		return nil, "no version applies on " + q.Date
	case !always && !hasIdentifier(c.Identifiers, q.Identifier) && !hasIdentifier(v.Identifiers, q.Identifier):
		return nil, fmt.Sprintf("version %s, which applies on %s, does not have the identifier", v.ID, q.Date)
	case !slices.ContainsFunc(v.Artifacts, func(a Artifact) bool { return slices.Contains(a.Syntaxes(), q.Syntax) }):
		return nil, fmt.Sprintf("version %s has nothing for the syntax %s", v.ID, q.Syntax)
	}
	return v, ""
}

// knows reports whether any version of the check has the identifier.
func (c *Check) knows(identifier string) bool {
	return hasIdentifier(c.Identifiers, identifier) ||
		slices.ContainsFunc(c.Versions, func(v Version) bool { return hasIdentifier(v.Identifiers, identifier) })
}

func hasIdentifier(ids []Identifier, value string) bool {
	return slices.ContainsFunc(ids, func(i Identifier) bool { return i.Value == value })
}

// inForce returns the active version with the latest validFrom that is not
// after the date, if its validTo is not before it. With the same validFrom, the
// later published decides. Dates have the form YYYY-MM-DD, so their order is
// that of the text.
func (c *Check) inForce(date string) *Version {
	var best *Version
	for i := range c.Versions {
		v := &c.Versions[i]
		if v.Status != StatusActive || v.ValidFrom > date {
			continue
		}
		if best == nil || v.ValidFrom+v.Published > best.ValidFrom+best.Published {
			best = v
		}
	}
	if best == nil || best.ValidTo != "" && best.ValidTo < date {
		return nil
	}
	return best
}

// SyntaxOf returns the syntax of a document with this root element, or nil if
// the release does not know it. Its Application says what kind of document it
// is.
func (r *Release) SyntaxOf(namespace, root string) *Syntax {
	syntaxes := r.Syntaxes
	if r.SchemaVersion == 1 {
		syntaxes = firstSyntaxes
	}
	for i := range syntaxes {
		if syntaxes[i].Namespace == namespace && syntaxes[i].Root == root {
			return &syntaxes[i]
		}
	}
	return nil
}

// firstSyntaxes are those that files with SchemaVersion 1 use without a
// definition. They have no versions.
var firstSyntaxes = []Syntax{
	{ID: "cii", Application: ApplicationInvoice, Name: "UN/CEFACT Cross Industry Invoice",
		Namespace: "urn:un:unece:uncefact:data:standard:CrossIndustryInvoice:100", Root: "CrossIndustryInvoice"},
	{ID: "ubl-creditnote", Application: ApplicationInvoice, Name: "UBL Credit Note",
		Namespace: "urn:oasis:names:specification:ubl:schema:xsd:CreditNote-2", Root: "CreditNote"},
	{ID: "ubl-invoice", Application: ApplicationInvoice, Name: "UBL Invoice",
		Namespace: "urn:oasis:names:specification:ubl:schema:xsd:Invoice-2", Root: "Invoice"},
}
