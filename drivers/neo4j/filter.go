package neo4j

import (
	"context"
	"fmt"
	"strings"

	"github.com/zsltg/iq/internal/neo4jenvelope"
	"github.com/zsltg/iq/internal/numfmt"
	"github.com/zsltg/iq/internal/predicate"
	"github.com/zsltg/iq/internal/pushdown"
)

// ScanFiltered lets the server narrow the scan with a Cypher WHERE clause for
// pred. See query.FilteredScanner. If pred has no safe clause, the scan is a plain
// label walk. A nested path with no Neo4j property has no safe clause. An operator
// whose Cypher semantics can wrongly exclude a jq match has none either. A plain
// walk is cheaper than a match-everything filter.
func (s *Store) ScanFiltered(ctx context.Context, pred predicate.Node, fn func(batch map[string]any) error) error {
	if s.target.name == "" {
		return errNoLabel
	}
	b := &cypherBuilder{params: map[string]any{}, variable: s.target.variable(), mode: s.decimal}
	where, narrowing := b.translate(pred)
	if !narrowing {
		return s.ScanBatches(ctx, fn)
	}
	return s.pagedScan(ctx, where, b.params, fn)
}

// cypherBuilder accumulates the parameters for a translated predicate. It names
// them f0, f1, and so on, so they never collide with the scan's own
// after/limit/key parameters. The variable field is the entity the WHERE clause is
// over (n for a node, r for a relationship).
type cypherBuilder struct {
	n        int
	params   map[string]any
	variable string
	mode     numfmt.DecimalMode
}

// param binds v to a fresh f-name and returns the $-reference for the statement.
func (b *cypherBuilder) param(v any) string {
	name := fmt.Sprintf("f%d", b.n)
	b.n++
	b.params[name] = v
	return "$" + name
}

// translate renders a neutral predicate as a Cypher boolean expression over the
// bound node n. The second return is false if the expression does not narrow the
// scan. In that case the node, or an unsafe part of it, cannot be pushed without
// risk of wrongly excluding a jq match. Only pure-superset nodes are pushed:
// equality, key presence, and their AND/OR combinations. Range comparisons (Cmp)
// are not pushed. Cypher compares different types as null, not by the cross-type
// ordering of jq, so a range clause can exclude a value that jq keeps. The exact
// negations (Ne, NoneMatch) and the polymorphic length, regex, and any tests do
// not narrow.
func (b *cypherBuilder) translate(n predicate.Node) (string, bool) {
	if pushdown.HidesDecodedNumber(n, b.mode) {
		return "", false
	}
	switch t := n.(type) {
	case predicate.Eq:
		if !pushablePath(t.Path) {
			return "", false
		}
		prop := b.param(t.Path[0])
		if t.Value == nil {
			// jq reads a missing field as null and `== null` is true for it. A Neo4j
			// property is absent rather than explicitly null, so IS NULL matches exactly.
			return fmt.Sprintf("%s[%s] IS NULL", b.variable, prop), true
		}
		eq := fmt.Sprintf("%s[%s] = %s", b.variable, prop, b.param(t.Value))
		if _, isString := t.Value.(string); isString {
			return b.widenForShownStrings(eq, prop), true
		}
		return eq, true
	case predicate.Exists:
		if !pushablePath(t.Path) {
			return "", false
		}
		return fmt.Sprintf("%s[%s] IS NOT NULL", b.variable, b.param(t.Path[0])), true
	case predicate.NotExists:
		if !pushablePath(t.Path) {
			return "", false
		}
		return fmt.Sprintf("%s[%s] IS NULL", b.variable, b.param(t.Path[0])), true
	case predicate.And:
		return b.andClause(t)
	case predicate.Or:
		return b.orClause(t)
	default:
		// Cmp, Ne, NoneMatch, Size, Regex, ElemMatch, and any unknown node: do not narrow.
		return "", false
	}
}

// widenForShownStrings adds to a string equality every node whose property is a
// value that iq shows as a string. These are a date, a time, a duration, a byte
// array, and a non-finite float. Neo4j compares a string with such a value as not
// equal, but jq sees equal text, so a plain `=` would lose the node. The check
// `x STARTS WITH ”` is true for a string and null for every other value. That
// makes the second branch true for each stored value that is not a string. The
// client runs the full jq filter again and drops the extra nodes. The check works
// on Neo4j 4 and 5. It avoids the `IS ::` type predicate of Neo4j 5.9.
func (b *cypherBuilder) widenForShownStrings(eq, prop string) string {
	v := b.variable
	return fmt.Sprintf("(%s OR ((%s[%s] STARTS WITH '') IS NULL AND %s[%s] IS NOT NULL))", eq, v, prop, v, prop)
}

// andClause conjoins the children that narrow, dropping any that do not (an AND
// with a match-everything term is the same as the rest). It narrows if at least one
// child does.
func (b *cypherBuilder) andClause(and predicate.And) (string, bool) {
	var parts []string
	for _, child := range and {
		if expr, ok := b.translate(child); ok {
			parts = append(parts, expr)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return "(" + strings.Join(parts, " AND ") + ")", true
}

// orClause disjoins the children. An OR narrows only if every branch does. A branch
// that cannot be pushed matches everything. That makes the whole OR match
// everything, so a single unpushable branch drops the OR to a full scan.
func (b *cypherBuilder) orClause(or predicate.Or) (string, bool) {
	if len(or) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(or))
	for _, child := range or {
		expr, ok := b.translate(child)
		if !ok {
			return "", false
		}
		parts = append(parts, expr)
	}
	return "(" + strings.Join(parts, " OR ") + ")", true
}

// pushablePath reports whether a predicate path names a single stored property that
// can be pushed. Neo4j properties are flat, so a nested path (.author.name) has no
// property to match. The reserved envelope keys (_id/_labels/_type/_start/_end) are
// computed, not stored, so they are not pushable either.
func pushablePath(path []string) bool {
	if len(path) != 1 {
		return false
	}
	return !neo4jenvelope.IsReserved(path[0])
}

// compile-time assertion that Store satisfies the optional filtered-scan capability.
var _ interface {
	ScanFiltered(context.Context, predicate.Node, func(map[string]any) error) error
} = (*Store)(nil)
