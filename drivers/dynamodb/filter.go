package dynamodb

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/zsltg/iq/internal/numfmt"
	"github.com/zsltg/iq/internal/predicate"
	"github.com/zsltg/iq/internal/pushdown"
)

// ScanFiltered translates the pushable part of pred to a DynamoDB Scan
// FilterExpression. See query.FilteredScanner. Only equality and existence are
// pushed. Ranges are never pushed: in jq a string is greater than every number, so
// a typed comparison wrongly excludes items. If nothing is pushable, the scan is
// the same as ScanBatches.
func (s *Store) ScanFiltered(ctx context.Context, pred predicate.Node, fn func(batch map[string]any) error) error {
	if len(s.keys) == 0 {
		return errNoTable
	}
	in := &dynamodb.ScanInput{TableName: &s.table}
	if f, ok := compile(pred, s.decimal); ok {
		in.FilterExpression = aws.String(f.expr)
		in.ExpressionAttributeNames = f.names
		in.ExpressionAttributeValues = f.values
	}
	return s.scan(ctx, in, fn)
}

// frag is one compiled predicate fragment: its FilterExpression form, the
// placeholder maps it introduced, and a readable form for --explain. The
// expression uses #nN name placeholders and :vN value placeholders, so a reserved
// word like "name" or "size" is never interpolated raw. One struct holds both
// forms, so the plan shown cannot drift from the filter that runs.
type frag struct {
	expr    string
	display string
	names   map[string]string
	values  map[string]types.AttributeValue
}

// builder carries the state of one compile across a whole predicate tree. It hands
// out unique placeholder indices, so two leaves never collide on #n0/:v0. It also
// holds the decimal mode, which decides how a leaf is built.
type builder struct {
	n    int
	mode numfmt.DecimalMode
}

func (c *builder) next() int {
	c.n++
	return c.n
}

// compile translates the pushable part of a neutral predicate into a DynamoDB
// filter fragment. Only these forms are pushed, on a single top-level attribute
// path: equality (Eq on a scalar), existence (Exists, NotExists), and their And/Or
// combinations. An And keeps the conjuncts that compile and drops the rest. An Or
// must compile every branch, or it is dropped whole, because dropping one branch
// loses items. Ranges, regex, size, element matches, and the other negations (Ne,
// NoneMatch) are never pushed. A decimal mode that decodes a fractional N to a
// string widens an equality with a number text. See numberBranch.
func compile(pred predicate.Node, mode numfmt.DecimalMode) (frag, bool) {
	return build(&builder{mode: mode}, pred)
}

func build(c *builder, node predicate.Node) (frag, bool) {
	switch t := node.(type) {
	case predicate.Eq:
		return leafEq(c, t)
	case predicate.Exists:
		return leafFunc(c, "attribute_exists", t.Path)
	case predicate.NotExists:
		return leafFunc(c, "attribute_not_exists", t.Path)
	case predicate.And:
		return buildAnd(c, t)
	case predicate.Or:
		return buildOr(c, t)
	default:
		return frag{}, false
	}
}

// leafEq compiles a single-attribute equality against a scalar literal. A null
// value is never pushed. DynamoDB `#a = :null` matches only items whose attribute
// is the NULL type. It misses the absent-attribute items that jq's `== null` also
// matches, so pushing it drops rows.
func leafEq(c *builder, eq predicate.Eq) (frag, bool) {
	if len(eq.Path) != 1 {
		return frag{}, false
	}
	av, ok := scalarAV(eq.Value)
	if !ok {
		return frag{}, false
	}
	id := c.next()
	np := fmt.Sprintf("#n%d", id)
	vp := fmt.Sprintf(":v%d", id)
	f := frag{
		expr:    np + " = " + vp,
		display: eq.Path[0] + " = ?",
		names:   map[string]string{np: eq.Path[0]},
		values:  map[string]types.AttributeValue{vp: av},
	}
	attr := eq.Path[0]
	if pushdown.HidesDecimalNumber(eq, c.mode) {
		f = widen(c, f, numberBranch(np, attr))
	}
	if raw, ok := hiddenBinary(eq.Value); ok {
		f = widen(c, f, binaryBranch(np, attr, raw))
	}
	return f, true
}

// hiddenBinary reports the bytes of v when a B attribute can show as the string v.
// A B attribute decodes to its standard base64 text. So v must be canonical base64,
// which means it decodes and encodes back to the same text. A string like "YWJ" or
// "YR==" is not canonical, so no B attribute shows as it.
//
// The empty string is canonical base64 of empty bytes. DynamoDB accepts an empty B
// value in a request, so it is widened like any other text.
func hiddenBinary(v any) ([]byte, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(raw) != s {
		return nil, false
	}
	return raw, true
}

// orBranch is one extra branch of a widened equality. value is bound to a fresh
// value placeholder. expr builds the branch text from that placeholder. display is
// the branch text that the plan shows.
type orBranch struct {
	value   types.AttributeValue
	expr    func(vp string) string
	display string
}

// widen joins the equality f and the branch b with OR. Each branch only adds
// items, so the filter stays a superset of the jq matches. The client-side filter
// drops the extra items.
func widen(c *builder, f frag, b orBranch) frag {
	vp := fmt.Sprintf(":v%d", c.next())
	values := map[string]types.AttributeValue{vp: b.value}
	maps.Copy(values, f.values)
	return frag{
		expr:    "(" + f.expr + " OR " + b.expr(vp) + ")",
		display: "(" + f.display + " OR " + b.display + ")",
		names:   f.names,
		values:  values,
	}
}

// numberBranch matches every N attribute. A fractional N decodes to a jq string in
// auto and string mode. The server compares the stored N as a number, so it can
// drop an item that jq keeps. The type name goes in through a value placeholder,
// like every other value. np is the name placeholder of the attribute attr.
func numberBranch(np, attr string) orBranch {
	return orBranch{
		value:   &types.AttributeValueMemberS{Value: "N"},
		expr:    func(vp string) string { return "attribute_type(" + np + ", " + vp + ")" },
		display: "attribute_type(" + attr + ", N)",
	}
}

// binaryBranch matches the B attribute with the bytes raw. The B attribute shows
// as a base64 string, but the server compares a B value only with a B value. np is
// the name placeholder of the attribute attr.
func binaryBranch(np, attr string, raw []byte) orBranch {
	return orBranch{
		value:   &types.AttributeValueMemberB{Value: raw},
		expr:    func(vp string) string { return np + " = " + vp },
		display: attr + " = ?binary",
	}
}

// leafFunc compiles an existence test (attribute_exists / attribute_not_exists) on a
// single-attribute path. These are exact: key presence means the same to jq's has()
// and to DynamoDB, so they never over- or under-return.
func leafFunc(c *builder, fn string, path []string) (frag, bool) {
	if len(path) != 1 {
		return frag{}, false
	}
	id := c.next()
	np := fmt.Sprintf("#n%d", id)
	return frag{
		expr:    fn + "(" + np + ")",
		display: fn + "(" + path[0] + ")",
		names:   map[string]string{np: path[0]},
		values:  map[string]types.AttributeValue{},
	}, true
}

// buildAnd conjoins the pushable conjuncts of an And, dropping any that do not compile
// (widening the pre-filter, safe). It reports ok when at least one conjunct pushed. It
// merges only the placeholder maps of the conjuncts that survived, so no orphan
// placeholder (which DynamoDB rejects as unused) is ever emitted.
func buildAnd(c *builder, and predicate.And) (frag, bool) {
	return join(c, and, " AND ", false)
}

// buildOr disjoins the branches of an Or, but only if every branch compiles. A
// single uncompilable branch drops the whole Or, because keeping the rest narrows
// the match and loses items.
func buildOr(c *builder, or predicate.Or) (frag, bool) {
	if len(or) == 0 {
		return frag{}, false
	}
	return join(c, or, " OR ", true)
}

// join builds a boolean junction of the child fragments. When allRequired is set
// (Or), a single failing child fails the whole junction. Otherwise (And), failing
// children are dropped. A single surviving child is returned unparenthesized. Two
// or more are wrapped so precedence is explicit.
func join(c *builder, nodes []predicate.Node, sep string, allRequired bool) (frag, bool) {
	exprs := make([]string, 0, len(nodes))
	displays := make([]string, 0, len(nodes))
	names := map[string]string{}
	values := map[string]types.AttributeValue{}
	for _, n := range nodes {
		f, ok := build(c, n)
		if !ok {
			if allRequired {
				return frag{}, false
			}
			continue
		}
		exprs = append(exprs, f.expr)
		displays = append(displays, f.display)
		maps.Copy(names, f.names)
		maps.Copy(values, f.values)
	}
	if len(exprs) == 0 {
		return frag{}, false
	}
	if len(exprs) == 1 {
		return frag{expr: exprs[0], display: displays[0], names: names, values: values}, true
	}
	trim := strings.TrimSpace(sep)
	return frag{
		expr:    "(" + strings.Join(exprs, sep) + ")",
		display: "(" + strings.Join(displays, " "+trim+" ") + ")",
		names:   names,
		values:  values,
	}, true
}

// scalarAV converts a predicate literal into the DynamoDB attribute value an
// equality binds. Only a string, boolean, or number pushes. A null (or any richer
// value) is not pushable, so the equality is dropped and the full jq re-runs
// client-side. A number arrives as a float64 from the jq compiler, but an int is
// accepted defensively.
func scalarAV(v any) (types.AttributeValue, bool) {
	switch t := v.(type) {
	case string:
		return &types.AttributeValueMemberS{Value: t}, true
	case bool:
		return &types.AttributeValueMemberBOOL{Value: t}, true
	case float64:
		return &types.AttributeValueMemberN{Value: strconv.FormatFloat(t, 'g', -1, 64)}, true
	case int:
		return &types.AttributeValueMemberN{Value: strconv.Itoa(t)}, true
	case int64:
		return &types.AttributeValueMemberN{Value: strconv.FormatInt(t, 10)}, true
	default:
		return nil, false
	}
}
