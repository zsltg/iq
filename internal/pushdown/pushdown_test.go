package pushdown_test

import (
	"testing"

	"github.com/itchyny/gojq"
	"github.com/stretchr/testify/require"

	"github.com/zsltg/iq/internal/predicate"
	"github.com/zsltg/iq/internal/pushdown"
)

func TestCompilePushable(t *testing.T) {
	tests := []struct {
		name string
		expr string
		want predicate.Node
	}{
		{"single equality", ".[] | select(.a == 1)", predicate.Eq{Path: []string{"a"}, Value: 1.0}},
		{"string equality", `.[] | select(.a == "x")`, predicate.Eq{Path: []string{"a"}, Value: "x"}},
		{"literal on the left", ".[] | select(1 == .a)", predicate.Eq{Path: []string{"a"}, Value: 1.0}},
		{"nested path", ".[] | select(.a.b == 1)", predicate.Eq{Path: []string{"a", "b"}, Value: 1.0}},
		{"bracket path", `.[] | select(.["a"] == 1)`, predicate.Eq{Path: []string{"a"}, Value: 1.0}},
		{"bool literal", ".[] | select(.a == true)", predicate.Eq{Path: []string{"a"}, Value: true}},
		{"false literal", ".[] | select(.a == false)", predicate.Eq{Path: []string{"a"}, Value: false}},
		{"null literal", ".[] | select(.a == null)", predicate.Eq{Path: []string{"a"}, Value: nil}},
		{
			"and of equalities",
			`.[] | select(.a == "x" and .b == 2)`,
			predicate.And{
				predicate.Eq{Path: []string{"a"}, Value: "x"},
				predicate.Eq{Path: []string{"b"}, Value: 2.0},
			},
		},
		{
			"or of equalities",
			".[] | select(.a == 1 or .b == 2)",
			predicate.Or{
				predicate.Eq{Path: []string{"a"}, Value: 1.0},
				predicate.Eq{Path: []string{"b"}, Value: 2.0},
			},
		},
		{
			// A positive or extracts each side as a superset, so a range side
			// compiles. Only an exact extraction rejects a range.
			"or of an equality and a range",
			".[] | select(.a == 1 or .b > 2)",
			predicate.Or{
				predicate.Eq{Path: []string{"a"}, Value: 1.0},
				predicate.Cmp{Path: []string{"b"}, Op: predicate.Gt, Value: 2.0},
			},
		},
		{
			"partial and drops the uncompilable (left compiles)",
			".[] | select(.a == 1 and .b == .c)",
			predicate.Eq{Path: []string{"a"}, Value: 1.0},
		},
		{
			"partial and drops the uncompilable (right compiles)",
			".[] | select(.a == .c and .b == 1)",
			predicate.Eq{Path: []string{"b"}, Value: 1.0},
		},
		{"greater than", ".[] | select(.year > 2015)", predicate.Cmp{Path: []string{"year"}, Op: predicate.Gt, Value: 2015.0}},
		{"greater or equal", ".[] | select(.year >= 2015)", predicate.Cmp{Path: []string{"year"}, Op: predicate.Ge, Value: 2015.0}},
		{"less than", ".[] | select(.year < 2015)", predicate.Cmp{Path: []string{"year"}, Op: predicate.Lt, Value: 2015.0}},
		{"less or equal", ".[] | select(.year <= 2015)", predicate.Cmp{Path: []string{"year"}, Op: predicate.Le, Value: 2015.0}},
		// A select before a stage that changes the element still tests the element,
		// so its predicate is pushed. The select after that stage is not.
		{
			"select before a field stage is pushed, the one after is not",
			".[] | select(.a == 1) | .b | select(.c == 2)",
			predicate.Eq{Path: []string{"a"}, Value: 1.0},
		},
		{"optional iterator head", ".[]? | select(.a == 1)", predicate.Eq{Path: []string{"a"}, Value: 1.0}},
		{"string range", `.[] | select(.name > "m")`, predicate.Cmp{Path: []string{"name"}, Op: predicate.Gt, Value: "m"}},
		{"literal on left flips operator", ".[] | select(2015 < .year)", predicate.Cmp{Path: []string{"year"}, Op: predicate.Gt, Value: 2015.0}},
		{"literal on left flips greater than", ".[] | select(2015 > .year)", predicate.Cmp{Path: []string{"year"}, Op: predicate.Lt, Value: 2015.0}},
		{"literal on left flips greater or equal", ".[] | select(2015 >= .year)", predicate.Cmp{Path: []string{"year"}, Op: predicate.Le, Value: 2015.0}},
		{"literal on left flips less or equal", ".[] | select(2015 <= .year)", predicate.Cmp{Path: []string{"year"}, Op: predicate.Ge, Value: 2015.0}},
		{"has at the document root", `.[] | select(has("author"))`, predicate.Exists{Path: []string{"author"}}},
		{"has on a nested object", `.[] | select(.meta | has("isbn"))`, predicate.Exists{Path: []string{"meta", "isbn"}}},
		{"length equals", ".[] | select(.tags | length == 3)", predicate.Size{Path: []string{"tags"}, N: 3}},
		{"length equals zero", ".[] | select(.tags | length == 0)", predicate.Size{Path: []string{"tags"}, N: 0}},
		{"length equality reversed", ".[] | select(.tags | 3 == length)", predicate.Size{Path: []string{"tags"}, N: 3}},
		{
			"any with an equality",
			".[] | select(.items | any(.p == 6))",
			predicate.ElemMatch{Path: []string{"items"}, Cond: predicate.Eq{Path: []string{"p"}, Value: 6.0}},
		},
		{
			"any with a compound element condition",
			".[] | select(.items | any(.p > 5 and .q == 1))",
			predicate.ElemMatch{Path: []string{"items"}, Cond: predicate.And{
				predicate.Cmp{Path: []string{"p"}, Op: predicate.Gt, Value: 5.0},
				predicate.Eq{Path: []string{"q"}, Value: 1.0},
			}},
		},
		{"inequality", ".[] | select(.status != 1)", predicate.Ne{Path: []string{"status"}, Value: 1.0}},
		{"inequality with null", ".[] | select(.deleted != null)", predicate.Ne{Path: []string{"deleted"}, Value: nil}},
		{"inequality with the literal on the left", ".[] | select(1 != .status)", predicate.Ne{Path: []string{"status"}, Value: 1.0}},
		{"negated equality", ".[] | select(.a == 1 | not)", predicate.Ne{Path: []string{"a"}, Value: 1.0}},
		{"negated parenthesized equality", ".[] | select((.a == 1) | not)", predicate.Ne{Path: []string{"a"}, Value: 1.0}},
		{"negated has", `.[] | select(has("opt") | not)`, predicate.NotExists{Path: []string{"opt"}}},
		{
			"negated any (none match)",
			".[] | select(.items | any(.p == 6) | not)",
			predicate.NoneMatch{Path: []string{"items"}, Cond: predicate.Eq{Path: []string{"p"}, Value: 6.0}},
		},
		{
			"negated any with a compound equality",
			`.[] | select(.items | any(.sku == "x" and .active == true) | not)`,
			predicate.NoneMatch{Path: []string{"items"}, Cond: predicate.And{
				predicate.Eq{Path: []string{"sku"}, Value: "x"},
				predicate.Eq{Path: []string{"active"}, Value: true},
			}},
		},
		{"portable regex", `.[] | select(.name | test("^A"))`, predicate.Regex{Path: []string{"name"}, Pattern: "^A"}},
		{"regex with safe flags", `.[] | select(.name | test("^a"; "i"))`, predicate.Regex{Path: []string{"name"}, Pattern: "^a", Flags: "i"}},
		{"regex with dotall m flag", `.[] | select(.name | test("a.c"; "m"))`, predicate.Regex{Path: []string{"name"}, Pattern: "a.c", Flags: "m"}},
		{"regex with shorthand class", `.[] | select(.code | test("^\\d+$"))`, predicate.Regex{Path: []string{"code"}, Pattern: `^\d+$`}},
		{"regex with widening s class", `.[] | select(.a | test("x\\sy"))`, predicate.Regex{Path: []string{"a"}, Pattern: `x\sy`}},
		{
			"equality and parenthesized regex",
			`.[] | select(.type == "book" and (.name | test("^A")))`,
			predicate.And{
				predicate.Eq{Path: []string{"type"}, Value: "book"},
				predicate.Regex{Path: []string{"name"}, Pattern: "^A"},
			},
		},
		{
			"range and equality",
			`.[] | select(.year > 2015 and .type == "book")`,
			predicate.And{
				predicate.Cmp{Path: []string{"year"}, Op: predicate.Gt, Value: 2015.0},
				predicate.Eq{Path: []string{"type"}, Value: "book"},
			},
		},
		{
			"two selects combine",
			".[] | select(.a == 1) | select(.b == 2)",
			predicate.And{
				predicate.Eq{Path: []string{"a"}, Value: 1.0},
				predicate.Eq{Path: []string{"b"}, Value: 2.0},
			},
		},
		{
			// The identity stage passes each element on unchanged, so the select
			// after it still tests the element.
			"an identity stage between two selects",
			".[] | select(.a == 1) | . | select(.b == 2)",
			predicate.And{
				predicate.Eq{Path: []string{"a"}, Value: 1.0},
				predicate.Eq{Path: []string{"b"}, Value: 2.0},
			},
		},
		{
			"select then projection",
			".[] | select(.a == 1) | .title",
			predicate.Eq{Path: []string{"a"}, Value: 1.0},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := gojq.Parse(tt.expr)
			require.NoError(t, err)

			got, ok := pushdown.Compile(q)

			require.True(t, ok, "expression should push")
			require.Equal(t, tt.want, got)
		})
	}
}

func TestCompileNotPushable(t *testing.T) {
	tests := []struct {
		name string
		expr string
	}{
		// A select that tests a value derived from the element. A predicate on the
		// element itself drops an element that the filter keeps.
		{"select after a field stage", `.[] | .b | select(.c == 2)`},
		{"select after a field on the head", `.[].b | select(.c == 2)`},
		{"select after a field on the head, compared to itself", `.[].a | select(. == 1)`},
		{"select after map", `.[] | map(.x) | select(.[0] == 1)`},
		{"select after an object construction", `.[] | {b: .a} | select(.b == 1)`},
		{"select after an optional field stage", `.[]? | .b | select(.c == 2)`},
		{"select after a second iterator", `.[] | .[] | select(.a == 1)`},
		{"select after a comma stage", `.[] | .a, .b | select(.c == 1)`},
		{"select after an index stage", `.[] | .[0] | select(.c == 1)`},
		// A float64 rounds an integer at or past 2^53, and the backend compares the
		// rounded value exactly. Each form stays on the client.
		{"eq at 2^53 plus one", `.[] | select(.n == 9007199254740993)`},
		{"ne at 2^53 plus one", `.[] | select(.n != 9007199254740993)`},
		{"lt at 2^53 plus one", `.[] | select(.n < 9007199254740993)`},
		{"le at 2^53 plus one", `.[] | select(.n <= 9007199254740993)`},
		{"gt at 2^53", `.[] | select(.n > 9007199254740992)`},
		{"literal on the left at 2^53 plus one", `.[] | select(9007199254740993 == .n)`},
		{"negated eq at 2^53 plus one", `.[] | select(.n == 9007199254740993 | not)`},
		{"or with one inexact literal", `.[] | select(.n == 9007199254740993 or .n == 7)`},
		{"length at 2^53", `.[] | select(.a | length == 9007199254740992)`},
		{"large float literal", `.[] | select(.n == 1e20)`},
		{"regex with lookahead", `.[] | select(.a | test("(?=x)"))`},
		{"regex with backreference", `.[] | select(.a | test("(a)\\1"))`},
		{"regex with unicode property", `.[] | select(.a | test("\\p{L}"))`},
		{"regex with unsafe flag", `.[] | select(.a | test("x"; "g"))`},
		{"regex with s flag rejected by gojq", `.[] | select(.a | test("x"; "s"))`},
		{"regex with narrowing S class", `.[] | select(.a | test("\\S"))`},
		{"regex pattern not a literal", `.[] | select(.a | test(.b))`},
		{"test with no pattern", `.[] | select(.a | test)`},
		{"test with three arguments", `.[] | select(.a | test("x"; "i"; "z"))`},
		{"test with non-string flags", `.[] | select(.a | test("x"; 1))`},
		{"test on a computed input", `.[] | select((.a + "z") | test("x"))`},
		{"negated range is not exact", ".[] | select(.a > 5 | not)"},
		{"negated regex is not exact", `.[] | select((.a | test("x")) | not)`},
		{"negated size is not exact", ".[] | select((.a | length == 3) | not)"},
		{"negated any over a range is not exact", ".[] | select(.items | any(.p > 5) | not)"},
		{"negated widened and is not exact", ".[] | select((.a == 1 and .b == .c) | not)"},
		{"negated widened and, uncompilable first", ".[] | select((.a == .c and .b == 2) | not)"},
		{"negated any over a widened and is not exact", ".[] | select(.items | any(.a == 1 and .b == .c) | not)"},
		{"negated exact and is not pushed", ".[] | select((.a == 1 and .b == 2) | not)"},
		{"negated any over an or with a range is not exact", ".[] | select(.items | any(.a == 1 or .b > 2) | not)"},
		{"any with two arguments", ".[] | select(.items | any(.p > 5; .q == 1))"},
		{"all is not any", ".[] | select(.items | all(.p > 5))"},
		{"any over a scalar element", ".[] | select(.items | any(. > 5))"},
		{"any with an uncompilable condition", `.[] | select(.items | any(.p | test("(?=x)")))`},
		{"has with a computed key", ".[] | select(has(.k))"},
		{"has with a dotted key", `.[] | select(has("a.b"))`},
		{"has with two arguments", `.[] | select(has("a"; "b"))`},
		{"a bare builtin that is not has", `.[] | select(ltrimstr("a"))`},
		{"length with a range", ".[] | select(.tags | length > 3)"},
		{"length against a negative", ".[] | select(.tags | length == -1)"},
		{"length against a non-integer", ".[] | select(.tags | length == 2.5)"},
		{"range against a bool literal", ".[] | select(.a > true)"},
		{"range against a null literal", ".[] | select(.a > null)"},
		{"and of two uncompilable", ".[] | select(.a == .x and .b == .y)"},
		{"or with uncompilable right", ".[] | select(.a == 1 or .b == .c)"},
		{"or with uncompilable left", ".[] | select(.a == .c or .b == 2)"},
		{"dotted field name is unsafe", `.[] | select(.["a.b"] == 1)`},
		{"dollar field name is unsafe", `.[] | select(.["$where"] == "sleep(1)")`},
		{"dollar field in a nested path is unsafe", `.[] | select(.meta.["$expr"] == 1)`},
		{"dollar field via has is unsafe", `.[] | select(has("$where"))`},
		{"dollar field via nested has is unsafe", `.[] | select(.meta | has("$or"))`},
		{"truthy path", ".[] | select(.a)"},
		{"computed rhs", ".[] | select(.a == .b)"},
		{"no select", ".[] | .title"},
		{"bare iteration", ".[]"},
		{"not streamable (holistic)", "map(select(.a == 1))"},
		{"not streamable (keys)", "keys"},
		{"not streamable (whole-collection stage first)", "to_entries | .[] | select(.value == 1)"},
		{"has with a suffix on a path", `.[] | select(.a | has("b")[])`},
		{"a path piped into a path", ".[] | select(.a | .b)"},
		{"negated parenthesized equality with a suffix", ".[] | select((.a == 1)[] | not)"},
		{"negated has with a suffix", `.[] | select(has("a")[] | not)`},
		{"negated has on a path with a suffix", `.[] | select(.a | has("b")[] | not)`},
		{"negated path piped into a path", ".[] | select(.a | .b | not)"},
		{"optional path", ".[] | select(.a? == 1)"},
		{"bounded, not a scan", `.["book:1"]`},
		{"iterating path atom", ".[] | select(.a[] == 1)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := gojq.Parse(tt.expr)
			require.NoError(t, err)

			_, ok := pushdown.Compile(q)

			require.False(t, ok, "expression should not push")
		})
	}
}
