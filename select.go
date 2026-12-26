package updater

import (
	"fmt"
	"slices"
	"time"
)

// Query describes an invoice.
type Query struct {
	Identifier string // BT-24, exactly as in the invoice
	Syntax     string // see SyntaxOf
	IssueDate  string // BT-2, 2006-01-02
}

// Selection says which versions apply to an invoice.
type Selection struct {
	// Items are what to pass to Fetch. If there are none, the result must say
	// so and not look like a passed check.
	Items []Item
	// Skipped are checks that know the identifier but do not apply.
	Skipped []Skipped
}

// Skipped is a check that does not apply, and why.
type Skipped struct {
	Check  string
	Reason string
}

// Select returns the checks that apply to an invoice, each in the version that
// was in force on its date.
func (r *Release) Select(q Query) (Selection, error) {
	var s Selection
	if _, err := time.Parse(dateLayout, q.IssueDate); err != nil {
		return s, fmt.Errorf("issue date: %w", err)
	}
	for i := range r.Checks {
		c := &r.Checks[i]
		if c.Internal || !c.knows(q.Identifier) {
			continue
		}
		skip := func(format string, args ...any) {
			s.Skipped = append(s.Skipped, Skipped{c.ID, fmt.Sprintf(format, args...)})
		}
		if !r.engine.meets(c.MinEngine) {
			skip("needs version %s of the application", c.MinEngine)
			continue
		}
		v := c.inForce(q.IssueDate)
		switch {
		case v == nil:
			skip("no version applies on %s", q.IssueDate)
		case !hasIdentifier(c.Identifiers, q.Identifier) && !hasIdentifier(v.Identifiers, q.Identifier):
			skip("version %s, which applies on %s, does not have the identifier", v.ID, q.IssueDate)
		case !slices.ContainsFunc(v.Artifacts, func(a Artifact) bool { return slices.Contains(a.Syntaxes(), q.Syntax) }):
			skip("version %s has nothing for the syntax %s", v.ID, q.Syntax)
		default:
			s.Items = append(s.Items, CheckItem(c.ID, v.ID, q.Syntax))
		}
	}
	return s, nil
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

// SyntaxOf returns the id of the syntax of a document with this root element,
// or "" if the release does not know it.
func (r *Release) SyntaxOf(namespace, root string) string {
	syntaxes := r.Syntaxes
	if r.SchemaVersion == 1 {
		syntaxes = firstSyntaxes
	}
	for _, s := range syntaxes {
		if s.Namespace == namespace && s.Root == root {
			return s.ID
		}
	}
	return ""
}

// firstSyntaxes are those that files with SchemaVersion 1 use without a
// definition.
var firstSyntaxes = []Syntax{
	{ID: "cii", Namespace: "urn:un:unece:uncefact:data:standard:CrossIndustryInvoice:100", Root: "CrossIndustryInvoice"},
	{ID: "ubl-creditnote", Namespace: "urn:oasis:names:specification:ubl:schema:xsd:CreditNote-2", Root: "CreditNote"},
	{ID: "ubl-invoice", Namespace: "urn:oasis:names:specification:ubl:schema:xsd:Invoice-2", Root: "Invoice"},
}
