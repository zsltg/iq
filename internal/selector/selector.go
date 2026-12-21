// Package selector classifies a parsed jq expression by the reads it needs. The
// expression doubles as the key selector: its root-level paths name the store keys to
// fetch. If every root path resolves to a specific key, the fetch is bounded to O(keys
// requested). Otherwise (a bare `.`, value iteration `.[]`, `keys`, a computed index,
// and so on), only a read of the whole keyspace can answer the expression. That read
// is unbounded. A streamable expression (rooted at `.[]`) can run page by page. Any
// other one needs the whole keyspace in memory. This package decides which case an
// expression is. The caller decides whether an unbounded read is permitted.
package selector

import (
	"strings"

	"github.com/itchyny/gojq"
)

// KeySet is the outcome of classification. Scan is true when the expression
// needs the whole keyspace. Then Keys is empty and the caller must scan.
// Otherwise Keys holds the referenced keys in first-seen order with duplicates
// removed. Streamable (meaningful only when Scan) is true when the expression is
// rooted at `.[]`. Such an expression processes each value independently and can
// run over the keyspace in batches instead of materializing the whole dataset.
type KeySet struct {
	Scan       bool
	Streamable bool
	Keys       []string
}

// Keys walks q and classifies it. It never executes the expression. It only
// inspects the AST. A key is a leading index evaluated against the root. So the
// walk descends only into positions fed the root value. It treats suffixes and
// the right side of a pipe as sub-navigation, not keys. Any construct that
// cannot be pinned to a specific key marks the whole expression as a scan.
func Keys(q *gojq.Query) KeySet {
	e := &extractor{seen: map[string]struct{}{}}
	e.visitQuery(q)
	if e.scan {
		return KeySet{Scan: true, Streamable: streamable(q)}
	}
	return KeySet{Keys: e.keys}
}

// streamable reports whether q is rooted at `.[]`. Its top-level structure is
// value iteration over the root, optionally piped into a per-element residual
// (`.[]`, `.[] | select(...)`, `.[].name`). Such a filter distributes over any
// partition of the input, so the engine can run it batch by batch and
// concatenate the outputs. A filter that collapses the collection into one value
// (`.`, `keys`, `map(...)`, an aggregate, or a top-level comma) is not
// streamable and must be materialized.
func streamable(q *gojq.Query) bool {
	// A nil query names nothing to stream (Keys(nil) is a scan).
	if q == nil {
		return false
	}
	// Follow the leftmost stage of the pipe chain: `a | b | c` nests as
	// ((a | b) | c), so the first stage is the deepest Left.
	for q.Op == gojq.OpPipe {
		// `E as $x | body` is a pipe with binding patterns, and its body receives the *root*,
		// not each bound element. `.[] as $x | .` yields the whole input once per element and
		// does not distribute over a partition, however much its left side looks like a plain
		// `.[]`.
		if len(q.Patterns) > 0 {
			return false
		}
		q = q.Left
	}
	if q.Term == nil {
		// A non-pipe operator at the root (comma, arithmetic, …) does not
		// distribute over the input.
		return false
	}
	t := q.Term
	if t.Type != gojq.TermTypeIdentity || len(t.SuffixList) < 1 {
		return false
	}
	// The leading `.[]`: an identity whose first suffix is iteration. Trailing
	// suffixes (`.[].name`) stay per-element, so they remain streamable.
	first := t.SuffixList[0]
	return first.Iter && first.Index == nil
}

// extractor accumulates the referenced keys while walking the AST. Once scan is
// set, the concrete keys no longer matter, so the walk stops adding them.
// There is nothing left to refuse.
type extractor struct {
	scan bool
	keys []string
	seen map[string]struct{}
}

// add records a referenced key, preserving first-seen order and dropping repeats
// so the fetch pipeline reads each key once.
func (e *extractor) add(key string) {
	if _, ok := e.seen[key]; ok {
		return
	}
	e.seen[key] = struct{}{}
	e.keys = append(e.keys, key)
}

// visitQuery walks a node whose input is the root value. A pipe feeds only its
// left side the root. The right side navigates the left's output, so its leading
// indices are not keys. Every other binary operator feeds both operands the root.
func (e *extractor) visitQuery(q *gojq.Query) {
	if q == nil {
		// gojq parses a source with no expression in it (empty, whitespace, or a
		// comment alone) into a query with no term and no operands. That filter
		// names no key, so it is a scan. gojq.Compile rejects it later with
		// "missing query", which is the message the user gets.
		e.scan = true
		return
	}
	if q.Term != nil {
		e.visitTerm(q.Term)
		return
	}
	if q.Op == gojq.OpPipe {
		e.visitQuery(q.Left)
		return
	}
	e.visitQuery(q.Left)
	e.visitQuery(q.Right)
}

// visitTerm walks a term whose input is the root value. Its leading index, if
// any, is a key. Any construct that cannot be pinned to a specific key marks the
// expression as a scan. The walk ignores the suffix list on purpose. The suffix list
// navigates within the value of the term, not the root.
func (e *extractor) visitTerm(t *gojq.Term) {
	switch t.Type {
	case gojq.TermTypeIndex:
		e.visitIndex(t.Index)
	case gojq.TermTypeQuery:
		e.visitQuery(t.Query)
	case gojq.TermTypeArray:
		e.visitArray(t.Array)
	case gojq.TermTypeObject:
		e.visitObject(t.Object)
	case gojq.TermTypeUnary:
		e.visitTerm(t.Unary.Term)
	case gojq.TermTypeString:
		e.visitString(t.Str)
	case gojq.TermTypeNumber, gojq.TermTypeNull, gojq.TermTypeTrue,
		gojq.TermTypeFalse, gojq.TermTypeFormat:
		// Literals reference no key. An interpolated format string carries its
		// queries in Str, handled by TermTypeString above.
	default:
		// Identity: a bare `.` is the whole keyspace, and `.` with any suffix (for
		// example `.[]`) iterates it. Func, Recurse (`..`), If, Try, Reduce,
		// Foreach, Label, Break: none can be pinned to a key. All of them can only
		// be answered by a scan.
		e.scan = true
	}
}

// visitArray walks the query inside an array constructor. An empty constructor
// (`[]`), or a term that carries no array, references no key.
func (e *extractor) visitArray(a *gojq.Array) {
	if a != nil && a.Query != nil {
		e.visitQuery(a.Query)
	}
}

// visitIndex records the key named by a leading index. A bare field (`.foo`), a
// quoted field (`."a.b"`), or a bracketed string literal (`.["book:1"]`) resolves
// to a specific key. A slice, a numeric or computed subscript, or an
// interpolated string does not. It forces a scan. gojq stores the three literal
// forms in three places. A bare field is in Name, a quoted field is in Str, and a
// bracketed subscript is in Start (as a sub-query).
func (e *extractor) visitIndex(idx *gojq.Index) {
	switch {
	case idx.Name != "":
		e.add(idx.Name)
	case idx.Str != nil:
		e.addString(idx.Str)
	case idx.Start != nil:
		e.visitSubscript(idx)
	default:
		e.scan = true
	}
}

// visitSubscript records the key of a bracketed subscript (`.["book:1"]`) when it
// is a plain string literal. A slice, an end bound, or any other subscript forces
// a scan.
func (e *extractor) visitSubscript(idx *gojq.Index) {
	if !idx.IsSlice && idx.End == nil {
		if key, ok := constString(idx.Start); ok {
			e.add(key)
			return
		}
	}
	e.scan = true
}

// constString reports the literal value of q when q is exactly a plain string
// literal with no interpolation, navigation, or operators. Otherwise it reports
// false. It is how a bracketed key like `.["book:1"]` is recognized as specific.
func constString(q *gojq.Query) (string, bool) {
	if q.Term == nil || q.Op != 0 {
		return "", false
	}
	t := q.Term
	if len(q.FuncDefs) != 0 || len(t.SuffixList) != 0 {
		return "", false
	}
	if t.Type != gojq.TermTypeString {
		return "", false
	}
	return plainString(t.Str)
}

// plainString reports the value of s when s is a plain string literal. A format
// (`@text "a"`) or an interpolation makes it computed, and ok is false.
func plainString(s *gojq.String) (string, bool) {
	if s == nil || s.Format != "" {
		return "", false
	}
	if len(s.Queries) != 0 {
		return "", false
	}
	return s.Str, true
}

// addString records the key that s names when s is a plain string literal. Any
// other string forces a scan.
func (e *extractor) addString(s *gojq.String) {
	if key, ok := plainString(s); ok {
		e.add(key)
		return
	}
	e.scan = true
}

// visitObject walks an object constructor. Its values, and any computed keys,
// are evaluated against the root, so they are traversed for keys. A plain string
// key names a field of the result, not a store key. A shorthand entry (`{a}`,
// `{"foo"}`) carries no explicit value. Its implied value is the same-named
// index, so the key name is itself a store key. The `{$x}` shorthand instead
// pulls from a variable and references no store key.
func (e *extractor) visitObject(o *gojq.Object) {
	for _, kv := range o.KeyVals {
		if kv.KeyQuery != nil {
			e.visitQuery(kv.KeyQuery)
		}
		if kv.Val != nil {
			e.visitQuery(kv.Val)
			continue
		}
		e.visitShorthand(kv)
	}
}

// visitShorthand records the store key implied by a valueless object entry. A
// bare identifier or plain string names the same-named key. A `$`-prefixed
// identifier is a variable, not a key. An interpolated string cannot be pinned
// and forces a scan.
func (e *extractor) visitShorthand(kv *gojq.ObjectKeyVal) {
	switch {
	case kv.KeyQuery != nil:
		// A computed key with no value has no implied index to resolve.
	case kv.Key != "":
		if strings.HasPrefix(kv.Key, "$") {
			return
		}
		e.add(kv.Key)
	case kv.KeyString != nil:
		e.addString(kv.KeyString)
	default:
		e.scan = true
	}
}

// visitString walks the queries embedded in an interpolated string. A plain
// string literal has none and references no key.
func (e *extractor) visitString(s *gojq.String) {
	for _, q := range s.Queries {
		e.visitQuery(q)
	}
}
