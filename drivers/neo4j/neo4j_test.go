package neo4j

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j/dbtype"
	"github.com/stretchr/testify/require"

	"github.com/zsltg/iq/internal/numfmt"
	"github.com/zsltg/iq/internal/predicate"
	"github.com/zsltg/iq/internal/query"
	"github.com/zsltg/iq/internal/selector"
)

func TestParseURL(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		address  string
		wantDSN  string
		wantDB   string
		wantUser string
		wantPass string
		wantAuth bool
		wantLbl  string
		wantKey  string
		wantErr  string
	}{
		{
			name:     "full url with auth label key",
			url:      "neo4j://neo4j:secret@localhost:7687/?database=books&label=Person&key=id",
			wantDSN:  "neo4j://localhost:7687",
			wantDB:   "books",
			wantUser: "neo4j",
			wantPass: "secret",
			wantAuth: true,
			wantLbl:  "Person",
			wantKey:  "id",
		},
		{
			name:    "database defaults to neo4j",
			url:     "neo4j://localhost:7687/?label=Person",
			wantDSN: "neo4j://localhost:7687",
			wantDB:  "neo4j",
			wantLbl: "Person",
		},
		{
			name:    "dotted address overrides ?label=",
			url:     "neo4j://localhost:7687/?label=Person",
			address: "Book",
			wantDSN: "neo4j://localhost:7687",
			wantDB:  "neo4j",
			wantLbl: "Book",
		},
		{
			name:    "bolt+s scheme passes through",
			url:     "bolt+s://localhost:7687/",
			wantDSN: "bolt+s://localhost:7687",
			wantDB:  "neo4j",
		},
		{
			name:    "no label is allowed (raw/elementId use)",
			url:     "neo4j://localhost:7687/",
			wantDSN: "neo4j://localhost:7687",
			wantDB:  "neo4j",
		},
		{
			name:    "unknown scheme",
			url:     "http://localhost:7687/",
			wantErr: "must use neo4j:// or bolt://",
		},
		{
			name:    "missing host",
			url:     "neo4j:///?label=Person",
			wantErr: "must name a host",
		},
		{
			name:    "label with a marker char is rejected",
			url:     "neo4j://localhost:7687/?label=:KNOWS",
			wantErr: "must be a bare identifier",
		},
		{
			name:    "label with a leading digit is rejected",
			url:     "neo4j://localhost:7687/?label=1Person",
			wantErr: "must be a bare identifier",
		},
		{
			name:    "key with a marker char is rejected",
			url:     "neo4j://localhost:7687/?label=Person&key=a.b",
			wantErr: "must be a bare identifier",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, err := parseURL(tt.url, tt.address)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantDSN, cc.dsn)
			require.Equal(t, tt.wantDB, cc.database)
			require.Equal(t, tt.wantAuth, cc.hasAuth)
			require.Equal(t, tt.wantUser, cc.user)
			require.Equal(t, tt.wantPass, cc.pass)
			require.Equal(t, tt.wantLbl, cc.target.name)
			require.Equal(t, tt.wantKey, cc.target.key)
		})
	}
}

func TestParseURLRelTarget(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		address  string
		wantKind targetKind
		wantName string
		wantErr  string
	}{
		{
			name:     "?rel= selects a relationship type",
			url:      "neo4j://localhost:7687/?rel=KNOWS",
			wantKind: relTarget,
			wantName: "KNOWS",
		},
		{
			name:     "colon-prefixed address selects a relationship type",
			url:      "neo4j://localhost:7687/?label=Person",
			address:  ":WROTE",
			wantKind: relTarget,
			wantName: "WROTE",
		},
		{
			name:     "plain address stays a node label",
			url:      "neo4j://localhost:7687/",
			address:  "Movie",
			wantKind: nodeTarget,
			wantName: "Movie",
		},
		{
			name:    "both ?label= and ?rel= is an error",
			url:     "neo4j://localhost:7687/?label=Person&rel=KNOWS",
			wantErr: "both ?label= and ?rel=",
		},
		{
			name:    "empty relationship type is an error",
			url:     "neo4j://localhost:7687/?label=Person",
			address: ":",
			wantErr: "relationship type is empty",
		},
		{
			name:    "relationship type must be an identifier",
			url:     "neo4j://localhost:7687/?rel=a-b",
			wantErr: "relationship type",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, err := parseURL(tt.url, tt.address)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantKind, cc.target.kind)
			require.Equal(t, tt.wantName, cc.target.name)
		})
	}
}

func TestOpenRejectsAnUnreachableServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Port 1 refuses the connection, so the connectivity probe in Open must fail. Open
	// must report that failure, not hand back a store that cannot reach a server.
	st, err := Open(ctx, "bolt://127.0.0.1:1/", "", nil, numfmt.DecimalAuto)
	require.ErrorContains(t, err, "connect neo4j")
	require.Nil(t, st)
}

func TestGetWithNoKeysMakesNoRequest(t *testing.T) {
	// The store has no driver: an empty key list must return before a session opens.
	s := &Store{}
	got, err := s.Get(context.Background(), nil)
	require.NoError(t, err)
	require.NotNil(t, got, "the caller receives an empty map to read from, never a nil one")
	require.Empty(t, got)
}

func TestRelationshipWritesDeferred(t *testing.T) {
	s := &Store{target: target{kind: relTarget, name: "KNOWS"}}
	_, err := s.Put(context.Background(), []query.Record{{Key: "1", Value: map[string]any{}}}, query.Upsert)
	require.ErrorIs(t, err, errRelWriteUnsupported)
	require.ErrorIs(t, s.Clear(context.Background()), errRelWriteUnsupported)
}

func TestPutWithAnEmptyBatchMakesNoRequest(t *testing.T) {
	// The store has no driver: an empty batch must return before a session opens. The
	// key and the constraint are set, so nothing earlier can stop the write.
	s := &Store{target: target{name: "Person", key: "id"}, keyBackedByConstraint: true}
	stat, err := s.Put(context.Background(), nil, query.Upsert)
	require.NoError(t, err)
	require.Equal(t, query.WriteStat{}, stat)
}

func TestTargetMatch(t *testing.T) {
	require.Equal(t, "MATCH (n)", target{}.match())
	require.Equal(t, "MATCH (n:`Person`)", target{name: "Person"}.match())
	require.Equal(t, "MATCH ()-[r:`KNOWS`]->()", target{kind: relTarget, name: "KNOWS"}.match())
	require.Equal(t, "n", target{name: "Person"}.variable())
	require.Equal(t, "r", target{kind: relTarget, name: "KNOWS"}.variable())
}

func TestNormalizeValue(t *testing.T) {
	ts := time.Date(2020, 5, 4, 3, 2, 1, 0, time.UTC)
	tests := []struct {
		name string
		mode numfmt.DecimalMode
		in   any
		want any
	}{
		{name: "nil", in: nil, want: nil},
		{name: "bool", in: true, want: true},
		{name: "int64 to int", in: int64(42), want: 42},
		{name: "float auto stays float", mode: numfmt.DecimalAuto, in: 3.5, want: 3.5},
		{name: "float string mode", mode: numfmt.DecimalString, in: 3.5, want: "3.5"},
		{name: "string", in: "hi", want: "hi"},
		{name: "bytes to base64", in: []byte("hi"), want: "aGk="},
		{name: "big int preserved", in: big.NewInt(9), want: big.NewInt(9)},
		{name: "zoned datetime to rfc3339", in: ts, want: "2020-05-04T03:02:01Z"},
		{name: "duration to string", in: dbtype.Duration{Months: 1, Days: 2, Seconds: 3, Nanos: 0}, want: "P1M2DT3S"},
		{name: "point2d to object", in: dbtype.Point2D{X: 1, Y: 2, SpatialRefId: 7203}, want: map[string]any{"x": 1.0, "y": 2.0, "srid": 7203}},
		{name: "list recurses", in: []any{int64(1), "a"}, want: []any{1, "a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Store{decimal: tt.mode}
			require.Equal(t, tt.want, s.normalizeValue(tt.in, nil))
		})
	}
}

func TestNormalizeNode(t *testing.T) {
	s := &Store{}
	node := neo4j.Node{
		ElementId: "4:abc:1",
		Labels:    []string{"Person"},
		Props:     map[string]any{"name": "Ada", "age": int64(36)},
	}
	got := s.normalizeNode(node, nil)
	require.Equal(t, "Ada", got["name"])
	require.Equal(t, 36, got["age"])
	require.Equal(t, "4:abc:1", got["_id"])
	require.Equal(t, []any{"Person"}, got["_labels"])
}

func TestNormalizeRelationship(t *testing.T) {
	s := &Store{}
	rel := neo4j.Relationship{
		ElementId:      "5:rel:1",
		StartElementId: "4:a:1",
		EndElementId:   "4:b:2",
		Type:           "KNOWS",
		Props:          map[string]any{"since": int64(2019)},
	}
	got := s.normalizeRelationship(rel, nil)
	require.Equal(t, 2019, got["since"])
	require.Equal(t, "KNOWS", got["_type"])
	require.Equal(t, "4:a:1", got["_start"])
	require.Equal(t, "4:b:2", got["_end"])
	require.Equal(t, "5:rel:1", got["_id"])
}

func TestRecordProps(t *testing.T) {
	tests := []struct {
		name    string
		rec     query.Record
		want    map[string]any
		wantKey any
		wantErr string
		wantIs  error
	}{
		{
			name:    "strips reserved keys and keeps the value's key property",
			rec:     query.Record{Key: "7", Value: map[string]any{"id": "7", "name": "Ada", "_id": "4:x:1", "_labels": []any{"Person"}}},
			want:    map[string]any{"id": "7", "name": "Ada"},
			wantKey: "7",
		},
		{
			name:    "writes the record key when the property is absent",
			rec:     query.Record{Key: "42", Value: map[string]any{"name": "Ada"}},
			want:    map[string]any{"id": "42", "name": "Ada"},
			wantKey: "42",
		},
		{
			name:    "keeps a typed key property that matches the record key as a string",
			rec:     query.Record{Key: "5", Value: map[string]any{"id": int64(5)}},
			want:    map[string]any{"id": int64(5)},
			wantKey: int64(5),
		},
		{
			name:    "keeps an int key property that matches",
			rec:     query.Record{Key: "5", Value: map[string]any{"id": 5}},
			want:    map[string]any{"id": 5},
			wantKey: 5,
		},
		{
			name:    "keeps an int32 key property that matches",
			rec:     query.Record{Key: "5", Value: map[string]any{"id": int32(5)}},
			want:    map[string]any{"id": int32(5)},
			wantKey: int32(5),
		},
		{
			name:    "a bool key property matches its read form",
			rec:     query.Record{Key: "true", Value: map[string]any{"id": true}},
			want:    map[string]any{"id": true},
			wantKey: true,
		},
		{
			// The driver would send a json.Number as a string, so it is never kept.
			name:    "a json number key property gives way to the record key",
			rec:     query.Record{Key: "5", Value: map[string]any{"id": json.Number("5")}},
			want:    map[string]any{"id": "5"},
			wantKey: "5",
		},
		{
			name:    "keeps a float key property that matches the read form",
			rec:     query.Record{Key: "5.0", Value: map[string]any{"id": float64(5)}},
			want:    map[string]any{"id": float64(5)},
			wantKey: float64(5),
		},
		{
			name:    "keeps a fractional float key property that matches",
			rec:     query.Record{Key: "5.25", Value: map[string]any{"id": 5.25}},
			want:    map[string]any{"id": 5.25},
			wantKey: 5.25,
		},
		{
			name:    "keeps a string key property that matches",
			rec:     query.Record{Key: "ada", Value: map[string]any{"id": "ada"}},
			want:    map[string]any{"id": "ada"},
			wantKey: "ada",
		},
		{
			name:    "the record key wins over a different key property",
			rec:     query.Record{Key: "9", Value: map[string]any{"id": "7", "name": "Ada"}},
			want:    map[string]any{"id": "9", "name": "Ada"},
			wantKey: "9",
		},
		{
			name:    "a keyless record merges on the value's key property",
			rec:     query.Record{Value: map[string]any{"id": int64(5)}},
			want:    map[string]any{"id": int64(5)},
			wantKey: int64(5),
		},
		{
			name:    "a keyless record without a key property is refused",
			rec:     query.Record{Value: map[string]any{"name": "Ada"}},
			wantErr: `a keyless record needs a "id" property`,
		},
		{
			name:    "a null property is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": nil}},
			wantErr: `neo4j: key "k": property "p" is null, and Neo4j cannot store a null property`,
			wantIs:  errNullProp,
		},
		{
			name:    "a null key property is refused",
			rec:     query.Record{Key: "42", Value: map[string]any{"id": nil}},
			wantErr: `property "id" is null`,
			wantIs:  errNullProp,
		},
		{
			name:    "a null inside a list is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{"a", nil}}},
			wantErr: `neo4j: key "k": property "p" holds a null, and Neo4j cannot store a null in a list`,
			wantIs:  errNullInList,
		},
		{
			name:    "a list that is only a null is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{nil}}},
			wantErr: `property "p" holds a null`,
			wantIs:  errNullInList,
		},
		{
			name:    "a map property is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": map[string]any{"a": 1}}},
			wantErr: `neo4j: key "k": property "p" is a map, and Neo4j cannot store a map as a property`,
			wantIs:  errMapProp,
		},
		{
			name:    "an empty map property is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": map[string]any{}}},
			wantErr: `property "p" is a map`,
			wantIs:  errMapProp,
		},
		{
			name:    "a list that holds a map is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{map[string]any{"a": 1}}}},
			wantErr: `neo4j: key "k": property "p" holds a map or a list, and Neo4j cannot store a nested value in a list`,
			wantIs:  errNestedInList,
		},
		{
			name:    "a list that holds a list is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{[]any{"a"}}}},
			wantErr: `property "p" holds a map or a list`,
			wantIs:  errNestedInList,
		},
		{
			name:    "a list of a string and an integer is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{"a", 1}}},
			wantErr: `neo4j: key "k": property "p" holds more than one type, and Neo4j stores a list of one type only`,
			wantIs:  errMixedList,
		},
		{
			name:    "a list of an integer and a float is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{1, 2.5}}},
			wantErr: `property "p" holds more than one type`,
			wantIs:  errMixedList,
		},
		{
			name:    "a list of a bool and a string is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{true, "a"}}},
			wantErr: `property "p" holds more than one type`,
			wantIs:  errMixedList,
		},
		{
			name:    "a list of a big integer and a float is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{big.NewInt(9), 2.5}}},
			wantErr: `property "p" holds more than one type`,
			wantIs:  errMixedList,
		},
		{
			name:    "a list of an integer and a float json number is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{json.Number("1"), json.Number("2.5")}}},
			wantErr: `property "p" holds more than one type`,
			wantIs:  errMixedList,
		},
		{
			name:    "a list of an integer and an exponent json number is refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{json.Number("1"), json.Number("2e3")}}},
			wantErr: `property "p" holds more than one type`,
			wantIs:  errMixedList,
		},
		{
			name:    "a null wins over a map in the same list",
			rec:     query.Record{Key: "k", Value: map[string]any{"p": []any{nil, map[string]any{}}}},
			wantErr: `property "p" holds a null`,
			wantIs:  errNullInList,
		},
		{
			name:    "a map in the reserved envelope key is dropped, not refused",
			rec:     query.Record{Key: "k", Value: map[string]any{"id": "k", "_labels": map[string]any{"a": 1}}},
			want:    map[string]any{"id": "k"},
			wantKey: "k",
		},
		{
			name:    "an empty list is kept",
			rec:     query.Record{Key: "k", Value: map[string]any{"id": "k", "p": []any{}}},
			want:    map[string]any{"id": "k", "p": []any{}},
			wantKey: "k",
		},
		{
			name:    "lists of one type each are kept",
			rec:     query.Record{Key: "k", Value: map[string]any{"id": "k", "s": []any{"a", "b"}, "b": []any{true, false}, "i": []any{1, int64(2), big.NewInt(3), json.Number("4")}, "f": []any{1.5, 2.5, json.Number("3.5")}}},
			want:    map[string]any{"id": "k", "s": []any{"a", "b"}, "b": []any{true, false}, "i": []any{1, int64(2), big.NewInt(3), json.Number("4")}, "f": []any{1.5, 2.5, json.Number("3.5")}},
			wantKey: "k",
		},
		{
			name:    "a list without a null is kept",
			rec:     query.Record{Key: "k", Value: map[string]any{"id": "k", "p": []any{"a", "b"}}},
			want:    map[string]any{"id": "k", "p": []any{"a", "b"}},
			wantKey: "k",
		},
		{
			name:    "a non-object value is refused",
			rec:     query.Record{Key: "1", Value: "scalar"},
			wantErr: "must be a JSON object",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			props, keyVal, err := recordProps(tt.rec, "id")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				if tt.wantIs != nil {
					require.ErrorIs(t, err, tt.wantIs)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantKey, keyVal)
			require.Equal(t, tt.want, props)
		})
	}
}

func TestQueryArgValidation(t *testing.T) {
	s := &Store{} // never reaches the driver: every case errors before opening a session.
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "no args", args: nil, want: "a Cypher statement"},
		{name: "too many args", args: []string{"a", "b", "c"}, want: "a Cypher statement"},
		{name: "empty statement", args: []string{"   "}, want: "non-empty Cypher"},
		{name: "bad params json", args: []string{"RETURN 1", "{not json"}, want: "parse neo4j query parameters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.Query(context.Background(), tt.args)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestQueryParameterErrorWrapsTheJSONFailure(t *testing.T) {
	s := &Store{} // never reaches the driver: the parameters fail to parse first.
	_, err := s.Query(context.Background(), []string{"RETURN 1", "{not json"})
	var syntax *json.SyntaxError
	require.ErrorAs(t, err, &syntax, "the parse failure must wrap the json error, so a caller can inspect it")
}

func TestAnyIsSingleton(t *testing.T) {
	tests := []struct {
		name string
		list any
		want string
		is   bool
	}{
		{name: "the one property the key names", list: []any{"id"}, want: "id", is: true},
		{name: "not a list", list: "id", want: "id", is: false},
		{name: "composite constraint holds more than one property", list: []any{"id", "tenant"}, want: "id", is: false},
		{name: "one property, but another one", list: []any{"other"}, want: "id", is: false},
		{name: "one element that is not a string", list: []any{42}, want: "", is: false},
		{name: "empty list", list: []any{}, want: "id", is: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.is, anyIsSingleton(tt.list, tt.want))
		})
	}
}

func TestFormatRaw(t *testing.T) {
	s := &Store{}
	out := s.FormatRaw([]any{map[string]any{"n": 6}}, false)
	require.Contains(t, out, "\"n\"")
	require.Contains(t, out, "6")

	// A value encoding/json cannot marshal falls back to a plain rendering rather
	// than returning an error string the user cannot read.
	fallback := s.FormatRaw(make(chan int), false)
	require.NotEmpty(t, fallback)
}

func TestExplainWriteModes(t *testing.T) {
	up := ExplainWrite(query.Upsert)
	require.Len(t, up.Ops, 1)
	require.Contains(t, up.Ops[0], "replace-upsert")

	ins := ExplainWrite(query.InsertOnly)
	require.Len(t, ins.Ops, 1)
	require.Contains(t, ins.Ops[0], "skip existing")
	require.NotEqual(t, up.Ops[0], ins.Ops[0])
}

func TestExplainClear(t *testing.T) {
	plan := ExplainClear()
	require.Len(t, plan.Ops, 1)
	require.Contains(t, plan.Ops[0], "DETACH DELETE")
}

func TestExplainDelete(t *testing.T) {
	plan, ok := ExplainDelete()
	require.True(t, ok)
	require.NotEmpty(t, plan.Ops)
	var mentionsDetachDelete bool
	for _, op := range plan.Ops {
		if strings.Contains(op, "DETACH DELETE") {
			mentionsDetachDelete = true
		}
	}
	require.True(t, mentionsDetachDelete, "delete plan should mention DETACH DELETE")
}

func TestExplainPlanPushesPredicate(t *testing.T) {
	plan := ExplainPlan(selector.KeySet{Scan: true, Streamable: true}, predicate.Eq{Path: []string{"name"}, Value: "Ada"}, false, numfmt.DecimalAuto)
	require.NotNil(t, plan.Filter)
	require.Equal(t, "(n[$f0] = $f1 OR ((n[$f0] STARTS WITH '') IS NULL AND n[$f0] IS NOT NULL))", plan.Filter["where"])
	require.Contains(t, plan.Ops[0], "server-side pre-filter")
}

func TestExplainPlanMaterializesWhenUnbounded(t *testing.T) {
	plan := ExplainPlan(selector.KeySet{Scan: true, Streamable: true}, nil, true, numfmt.DecimalAuto)
	require.Contains(t, plan.Ops[1], "materialized")
}

func TestExplainPlanScanMode(t *testing.T) {
	tests := []struct {
		name      string
		keys      selector.KeySet
		unbounded bool
		wantMode  string
	}{
		{
			name:     "a streamable scan pages by keyset",
			keys:     selector.KeySet{Scan: true, Streamable: true},
			wantMode: "pages streamed in batches of 100 (keyset by elementId)",
		},
		{
			name:     "a scan that cannot stream materializes",
			keys:     selector.KeySet{Scan: true, Streamable: false},
			wantMode: "whole result materialized in memory",
		},
		{
			name:      "an unbounded scan materializes",
			keys:      selector.KeySet{Scan: true, Streamable: true},
			unbounded: true,
			wantMode:  "whole result materialized in memory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := ExplainPlan(tt.keys, nil, tt.unbounded, numfmt.DecimalAuto)
			require.Len(t, plan.Ops, 2)
			require.Equal(t, tt.wantMode, plan.Ops[1])
		})
	}
}

func TestUniquenessConstraint(t *testing.T) {
	tests := []struct {
		typ  string
		want bool
	}{
		{"UNIQUENESS", true},
		{"NODE_KEY", true},
		{"NODE_PROPERTY_EXISTENCE", false},
		{"RELATIONSHIP_PROPERTY_EXISTENCE", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.typ, func(t *testing.T) {
			require.Equal(t, tt.want, uniquenessConstraint(tt.typ))
		})
	}
}

func TestExplainDropUnsupported(t *testing.T) {
	_, ok := ExplainDrop()
	require.False(t, ok)
}

func TestExplainPlanBoundedVsScan(t *testing.T) {
	bounded := ExplainPlan(selector.KeySet{Scan: false, Keys: []string{"1", "2"}}, nil, false, numfmt.DecimalAuto)
	require.Len(t, bounded.Ops, 1)
	require.Contains(t, bounded.Ops[0], "fetch 2 requested key")
	require.Equal(t, map[string]any{"keys": []string{"1", "2"}}, bounded.Filter, "the bounded plan shows the keys it fetches")

	scan := ExplainPlan(selector.KeySet{Scan: true, Streamable: true}, nil, false, numfmt.DecimalAuto)
	require.Contains(t, scan.Ops[0], "full-label scan")
	require.Nil(t, scan.Filter)
}

func TestExplainPlanStages(t *testing.T) {
	scan := selector.KeySet{Scan: true, Streamable: true}
	tests := []struct {
		name       string
		keys       selector.KeySet
		pred       predicate.Node
		wantServer query.StagePlan
	}{
		{name: "scan with a pushing fragment", keys: scan, pred: predicate.Eq{Path: []string{"a"}, Value: "x"}, wantServer: query.StagePlan{State: query.StageOn, Scope: "cypher where"}},
		{name: "scan with nothing pushable", keys: scan, pred: predicate.Ne{Path: []string{"a"}, Value: "x"}, wantServer: query.StagePlan{State: query.StageOff, Note: "no conjunct pushes"}},
		{name: "scan with a nil predicate", keys: scan, wantServer: query.StagePlan{State: query.StageOff, Note: "no conjunct pushes"}},
		{name: "bounded read", keys: selector.KeySet{Keys: []string{"a"}}, pred: predicate.Eq{Path: []string{"a"}, Value: "x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := ExplainPlan(tt.keys, tt.pred, false, numfmt.DecimalAuto)
			require.Equal(t, tt.wantServer, plan.Server)
			require.Equal(t, query.StagePlan{}, plan.Prefilter)
		})
	}
}

func TestKindOf(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want scalarKind
	}{
		{name: "string", in: "a", want: kindString},
		{name: "bool", in: true, want: kindBool},
		{name: "int", in: 1, want: kindInteger},
		{name: "int8", in: int8(1), want: kindInteger},
		{name: "int16", in: int16(1), want: kindInteger},
		{name: "int32", in: int32(1), want: kindInteger},
		{name: "int64", in: int64(1), want: kindInteger},
		{name: "uint", in: uint(1), want: kindInteger},
		{name: "uint8", in: uint8(1), want: kindInteger},
		{name: "uint16", in: uint16(1), want: kindInteger},
		{name: "uint32", in: uint32(1), want: kindInteger},
		{name: "uint64", in: uint64(1), want: kindInteger},
		{name: "big int", in: big.NewInt(1), want: kindInteger},
		{name: "float32", in: float32(1.5), want: kindFloat},
		{name: "float64", in: 1.5, want: kindFloat},
		{name: "json integer", in: json.Number("12"), want: kindInteger},
		{name: "json fraction", in: json.Number("1.5"), want: kindFloat},
		{name: "json lower exponent", in: json.Number("1e3"), want: kindFloat},
		{name: "json upper exponent", in: json.Number("1E3"), want: kindFloat},
		{name: "other type", in: time.Second, want: kindOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, kindOf(tt.in))
		})
	}
}

func TestOneScalarKindIgnoresOtherTypes(t *testing.T) {
	require.True(t, oneScalarKind([]any{time.Second, "a", time.Minute, "b"}))
	require.False(t, oneScalarKind([]any{time.Second, "a", 1}))
	require.False(t, oneScalarKind([]any{"a", time.Second, 1}))
}
