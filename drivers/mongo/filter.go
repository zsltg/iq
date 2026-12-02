package mongo

import (
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/zsltg/iq/internal/numfmt"
	"github.com/zsltg/iq/internal/predicate"
	"github.com/zsltg/iq/internal/pushdown"
)

// toFilter translates a neutral predicate into a MongoDB find filter on the
// dotted path. It pushes every node type: Eq, Cmp, Regex, Exists, Size,
// ElemMatch, Ne, NotExists, NoneMatch, And, and Or. A nil predicate (nothing to
// push) becomes an empty filter that matches every document, so the caller
// falls back to a full scan. A string equality, a regex, and a range that
// involves a string also match each BSON type that Normalize shows as a string
// (see stringLike).
func toFilter(n predicate.Node, mode numfmt.DecimalMode) bson.M {
	switch t := n.(type) {
	case nil:
		return bson.M{}
	case predicate.Eq:
		_, isString := t.Value.(string)
		return widen(t, leafTest{path: t.Path, leaf: bson.M{strings.Join(t.Path, "."): t.Value}, text: isString}, mode)
	case predicate.Cmp:
		return widen(t, leafTest{path: t.Path, leaf: cmpFilter(t)}, mode)
	case predicate.Regex:
		re := bson.M{"$regex": t.Pattern}
		if opts := mongoOptions(t.Flags); opts != "" {
			re["$options"] = opts
		}
		return widen(t, leafTest{path: t.Path, leaf: bson.M{strings.Join(t.Path, "."): re}, text: true}, mode)
	case predicate.Exists:
		return bson.M{strings.Join(t.Path, "."): bson.M{"$exists": true}}
	case predicate.Size:
		return sizeFilter(t)
	case predicate.ElemMatch:
		path := strings.Join(t.Path, ".")
		// $elemMatch matches an array element that satisfies the condition. jq's
		// any also iterates the values of an object. So an object at the path is a
		// possible match too. The client-side re-run confirms it.
		return bson.M{"$or": bson.A{
			bson.M{path: bson.M{"$elemMatch": toFilter(t.Cond, mode)}},
			bson.M{path: bson.M{"$type": "object"}},
		}}
	case predicate.Ne:
		// jq's != excludes only the scalar value. In jq, an array is never
		// equal to a scalar, so an array must still match. Mongo's $ne
		// differs: it excludes an array that contains the value.
		p := strings.Join(t.Path, ".")
		return bson.M{"$or": bson.A{
			bson.M{p: bson.M{"$ne": t.Value}},
			bson.M{p: bson.M{"$type": "array"}},
		}}
	case predicate.NotExists:
		return bson.M{strings.Join(t.Path, "."): bson.M{"$exists": false}}
	case predicate.NoneMatch:
		// No array element satisfies the (exact) condition.
		return bson.M{strings.Join(t.Path, "."): bson.M{"$not": bson.M{"$elemMatch": exactFilter(t.Cond)}}}
	case predicate.And:
		return bson.M{"$and": toFilters(t, mode)}
	case predicate.Or:
		// An or of equalities on one field is exactly a membership test, which
		// Mongo expresses (and indexes) more directly as $in.
		if path, values, ok := sameFieldEqs(t, mode); ok {
			return bson.M{path: bson.M{"$in": values}}
		}
		return bson.M{"$or": toFilters(t, mode)}
	default:
		// An unknown node type is a programming error in the compiler. Fall
		// back to matching everything, so the client-side jq still runs.
		return bson.M{}
	}
}

// stringLike lists the BSON $type names that Normalize renders as a jq string,
// besides the string type itself. A date, an ObjectID, a binary (a UUID too), and
// a timestamp have a text form. The other types fall to the %v default of
// Normalize. The server never equates one of these with a string, and it does not
// apply $regex to most of them. So a predicate on a jq string must also return
// them, and the client-side jq pass removes the extras. A Decimal128 is not in the
// list. widen handles it by decimal mode.
var stringLike = []string{
	"date", "objectId", "binData", "timestamp", "regex", "javascript",
	"javascriptWithScope", "symbol", "dbPointer", "minKey", "maxKey", "undefined",
}

// leafTest is the pushed test of one predicate node: the field path, the
// server filter for it, and whether it tests a jq string.
type leafTest struct {
	path []string
	leaf bson.M
	text bool
}

// widen returns the leaf of lt, or leaf widened to also match the types that the server
// and jq compare differently. If lt.text is true, the leaf tests a jq string, so the
// widened leaf also matches every type in stringLike. If the decimal mode makes
// the server and jq disagree on a Decimal128, the widened leaf also matches a
// Decimal128 on the path. In auto and string mode, jq compares the decoded
// string, and the server compares a number. In number mode, jq compares a
// float64, and the server does not equate a Decimal128 with the closest double.
// A double decodes to a float64 in every mode, so only the decimal type needs
// that widening. A widened leaf is a superset, not an exact test. See
// pushdown.HidesDecimal.
func widen(n predicate.Node, lt leafTest, mode numfmt.DecimalMode) bson.M {
	p := strings.Join(lt.path, ".")
	clauses := bson.A{lt.leaf}
	if lt.text {
		clauses = append(clauses, bson.M{p: bson.M{"$type": asA(stringLike)}})
	}
	if pushdown.HidesDecimal(n, mode) {
		clauses = append(clauses, bson.M{p: bson.M{"$type": "decimal"}})
	}
	if len(clauses) == 1 {
		return lt.leaf
	}
	return bson.M{"$or": clauses}
}

// mongoOptions translates the jq flags of a neutral Regex into the $options
// spelling (PCRE) of MongoDB. The jq flag i (case-insensitive) is the i of PCRE.
// The jq flag m (dotall) is the s of PCRE, not the m of PCRE. The m of PCRE is
// line-anchor multiline. Mapping the jq m to it leaves . not matching a newline,
// which narrows the match against jq. The pushdown gate admits only i and m.
func mongoOptions(flags string) string {
	var b strings.Builder
	for _, f := range flags {
		switch f {
		case 'i':
			b.WriteByte('i')
		case 'm':
			b.WriteByte('s')
		}
	}
	return b.String()
}

// sameFieldEqs reports whether every branch of an or is an equality on the same
// field. If so, it returns the dotted path of that field and the values, so the
// or can collapse to a single $in. An equality that widen widens stops the
// collapse. That is an equality on a string or on a value that hides a
// Decimal128.
func sameFieldEqs(or predicate.Or, mode numfmt.DecimalMode) (string, bson.A, bool) {
	if len(or) < 2 {
		return "", nil, false
	}
	var path string
	values := make(bson.A, 0, len(or))
	for i, n := range or {
		eq, ok := inEq(n, mode)
		if !ok {
			return "", nil, false
		}
		p := strings.Join(eq.Path, ".")
		if i == 0 {
			path = p
		} else if p != path {
			return "", nil, false
		}
		values = append(values, eq.Value)
	}
	return path, values, true
}

// inEq returns the node as an equality that can join a $in. A widened equality
// cannot, because the $in has no room for the $type clause.
func inEq(n predicate.Node, mode numfmt.DecimalMode) (predicate.Eq, bool) {
	eq, ok := n.(predicate.Eq)
	if !ok {
		return predicate.Eq{}, false
	}
	if _, isString := eq.Value.(string); isString || pushdown.HidesDecimal(eq, mode) {
		return predicate.Eq{}, false
	}
	return eq, true
}

// exactFilter renders an equality condition exactly (not as the array-containment
// superset that Eq uses), so it can be safely negated. `{field: value}` alone
// also matches an array element that contains value. The extra guard excludes
// arrays, and leaves exactly "field is the scalar value".
func exactFilter(n predicate.Node) bson.M {
	switch t := n.(type) {
	case predicate.Eq:
		p := strings.Join(t.Path, ".")
		return bson.M{"$and": bson.A{
			bson.M{p: t.Value},
			bson.M{p: bson.M{"$not": bson.M{"$type": "array"}}},
		}}
	case predicate.And:
		return bson.M{"$and": exactFilters(t)}
	case predicate.Or:
		return bson.M{"$or": exactFilters(t)}
	default:
		// Unreachable: NoneMatch is only built over exact conditions.
		return bson.M{}
	}
}

// exactFilters renders each child exactly, preserving order.
func exactFilters(nodes []predicate.Node) bson.A {
	out := make(bson.A, len(nodes))
	for i, n := range nodes {
		out[i] = exactFilter(n)
	}
	return out
}

// toFilters translates each child node, preserving order.
func toFilters(nodes []predicate.Node, mode numfmt.DecimalMode) bson.A {
	out := make(bson.A, len(nodes))
	for i, n := range nodes {
		out[i] = toFilter(n, mode)
	}
	return out
}

// jqTypes lists the BSON $type names in the total order of jq. So index i is the
// type that jq ranks at position i (null lowest, object highest). The names
// "number" and "bool" are the Mongo aliases. They cover every numeric and
// boolean BSON type.
var jqTypes = []string{"null", "bool", "number", "string", "array", "object"}

// mongoOp maps a range operator to its Mongo query operator.
var mongoOp = map[predicate.Op]string{
	predicate.Gt: "$gt",
	predicate.Ge: "$gte",
	predicate.Lt: "$lt",
	predicate.Le: "$lte",
}

// cmpFilter translates a range comparison into a superset that follows jq's
// cross-type ordering (null < bool < number < string < array < object). So
// `field > value` also matches every value of a type that ranks above the
// literal's. `field < value` also matches every lower type, plus a missing field
// (jq reads it as null, the lowest value). The same-type bound uses the native
// operator. The cross-type parts use $type, and they must be exhaustive, because a
// missed match is a bug. Every type list that holds "string", and the list of a
// string literal, also holds stringLike, because jq reads those types as strings.
func cmpFilter(c predicate.Cmp) bson.M {
	path := strings.Join(c.Path, ".")
	clauses := bson.A{bson.M{path: bson.M{mongoOp[c.Op]: c.Value}}}

	// The literal is always a number (rank 2) or string (rank 3), so the type
	// lists below are always non-empty. No guard is
	// needed.
	rank := valueRank(c.Value)
	if c.Op == predicate.Gt || c.Op == predicate.Ge {
		clauses = append(clauses, bson.M{path: bson.M{"$type": withStringLike(jqTypes[rank+1:], rank == 3)}})
	} else {
		clauses = append(clauses, bson.M{path: bson.M{"$type": withStringLike(jqTypes[:rank], rank == 3)}})
		// A missing field is null in jq, so it is below any number or string.
		clauses = append(clauses, bson.M{path: bson.M{"$exists": false}})
	}
	return bson.M{"$or": clauses}
}

// sizeFilter translates a jq `length == n` test. The jq length is polymorphic.
// So $size (array element count) alone misses a string of n characters, an object
// of n keys, or a number with absolute value n. The filter matches arrays of
// exactly n via $size, plus every string, object, and number, and every type in
// stringLike. Length 0 also matches null and a missing field, which jq reads as
// length 0.
func sizeFilter(s predicate.Size) bson.M {
	path := strings.Join(s.Path, ".")
	types := asA(slices.Concat([]string{"string", "object", "number"}, stringLike))
	clauses := bson.A{
		bson.M{path: bson.M{"$size": s.N}},
		bson.M{path: bson.M{"$type": types}},
	}
	if s.N == 0 {
		clauses = append(
			clauses,
			bson.M{path: bson.M{"$type": "null"}},
			bson.M{path: bson.M{"$exists": false}},
		)
	}
	return bson.M{"$or": clauses}
}

// valueRank returns the jq type rank of a range literal: 2 for a number, 3 for a
// string (the only two kinds the compiler emits).
func valueRank(v any) int {
	if _, ok := v.(string); ok {
		return 3
	}
	return 2
}

// withStringLike returns the $type list types, with stringLike added if text is
// true or the list holds "string".
func withStringLike(types []string, text bool) bson.A {
	if text || slices.Contains(types, "string") {
		types = slices.Concat(types, stringLike)
	}
	return asA(types)
}

// asA widens a string slice to a bson.A for a $type list.
func asA(types []string) bson.A {
	out := make(bson.A, len(types))
	for i, t := range types {
		out[i] = t
	}
	return out
}
