package mongo

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/zsltg/iq/internal/numfmt"
)

func TestNormalize(t *testing.T) {
	oid, err := bson.ObjectIDFromHex("507f1f77bcf86cd799439011")
	require.NoError(t, err)
	when := time.Date(2017, 3, 14, 9, 30, 0, 0, time.UTC)

	tests := []struct {
		name string
		mode numfmt.DecimalMode
		in   any
		want any
	}{
		{name: "nil", in: nil, want: nil},
		{name: "bool", in: true, want: true},
		{name: "string", in: "hi", want: "hi"},
		{name: "float64", in: 1.5, want: 1.5},
		{name: "int32 to int", in: int32(42), want: 42},
		{name: "int64 to int", in: int64(2015), want: 2015},
		{name: "objectid to hex", in: oid, want: "507f1f77bcf86cd799439011"},
		{name: "datetime to rfc3339", in: bson.NewDateTimeFromTime(when), want: "2017-03-14T09:30:00Z"},
		{name: "decimal auto keeps exact string", mode: numfmt.DecimalAuto, in: mustDecimal(t, "3.14"), want: "3.14"},
		{name: "decimal string keeps exact string", mode: numfmt.DecimalString, in: mustDecimal(t, "3.14"), want: "3.14"},
		{name: "decimal number becomes a float", mode: numfmt.DecimalNumber, in: mustDecimal(t, "3.14"), want: 3.14},
		{name: "negative decimal number becomes a float", mode: numfmt.DecimalNumber, in: mustDecimal(t, "-2.5"), want: -2.5},
		{name: "high-precision decimal string is exact", mode: numfmt.DecimalString, in: mustDecimal(t, "1.0000000000000000001"), want: "1.0000000000000000001"},
		{name: "high-precision decimal number is a float", mode: numfmt.DecimalNumber, in: mustDecimal(t, "1.0000000000000000001"), want: 1.0000000000000000001},
		{name: "decimal NaN stays a string in number mode", mode: numfmt.DecimalNumber, in: mustDecimal(t, "NaN"), want: "NaN"},
		{name: "binary to base64", in: bson.Binary{Subtype: 0, Data: []byte("hi")}, want: "aGk="},
		{
			name: "nested document",
			in:   bson.M{"title": "Go", "meta": bson.M{"year": int32(2015)}},
			want: map[string]any{"title": "Go", "meta": map[string]any{"year": 2015}},
		},
		{
			name: "ordered document D",
			in:   bson.D{{Key: "a", Value: int32(1)}, {Key: "b", Value: "x"}},
			want: map[string]any{"a": 1, "b": "x"},
		},
		{
			name: "array of mixed",
			in:   bson.A{int32(1), "two", oid},
			want: []any{1, "two", "507f1f77bcf86cd799439011"},
		},
		{
			name: "decimal inside a document follows the mode",
			mode: numfmt.DecimalNumber,
			in:   bson.M{"price": mustDecimal(t, "9.99")},
			want: map[string]any{"price": 9.99},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, Normalize(tt.in, tt.mode, nil))
		})
	}
}

func TestKeyOf(t *testing.T) {
	oid, err := bson.ObjectIDFromHex("507f1f77bcf86cd799439011")
	require.NoError(t, err)
	when := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		in   any
		want string
	}{
		{"objectid to hex", oid, "507f1f77bcf86cd799439011"},
		{"string is itself", "book-1", "book-1"},
		{"int32", int32(7), "7"},
		{"int64", int64(7), "7"},
		{"int", 7, "7"},
		{"whole double is decimal text", 1000000.0, "1000000"},
		{"negative whole double", -3.0, "-3"},
		{"double with a fraction keeps its form", 5.5, "5.5"},
		{"whole double at 2^63 keeps its form", 9223372036854775808.0, "9.223372036854776e+18"},
		{"whole double just below 2^63 is decimal text", 9223372036854774784.0, "9223372036854774784"},
		{"bson date is the RFC 3339 text that Normalize shows", bson.NewDateTimeFromTime(when), "2026-12-01T10:00:00Z"},
		{"time is the RFC 3339 text in UTC", when.In(time.FixedZone("x", 3600)), "2026-12-01T10:00:00Z"},
		{"date with milliseconds", bson.NewDateTimeFromTime(when.Add(5 * time.Millisecond)), "2026-12-01T10:00:00.005Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, KeyOf(tt.in))
		})
	}
}

func TestIDValues(t *testing.T) {
	hex := "507f1f77bcf86cd799439011"
	oid, err := bson.ObjectIDFromHex(hex)
	require.NoError(t, err)
	date := bson.NewDateTimeFromTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))

	tests := []struct {
		name string
		keys []string
		want bson.A
	}{
		{"plain key is a string only", []string{"book-1"}, bson.A{"book-1"}},
		{"24-char hex key is a string and an ObjectID", []string{hex}, bson.A{hex, oid}},
		{"integer key is a string and an int64", []string{"5"}, bson.A{"5", int64(5)}},
		{"negative integer key", []string{"-5"}, bson.A{"-5", int64(-5)}},
		{"integer with a leading zero is a string only", []string{"05"}, bson.A{"05"}},
		{"integer with a plus sign is a string only", []string{"+5"}, bson.A{"+5"}},
		{"integer above int64 is a string only", []string{"9223372036854775808"}, bson.A{"9223372036854775808"}},
		{"RFC 3339 key is a string and a date", []string{"2026-12-01T10:00:00Z"}, bson.A{"2026-12-01T10:00:00Z", date}},
		{"RFC 3339 key with an offset is a string only", []string{"2026-12-01T11:00:00+01:00"}, bson.A{"2026-12-01T11:00:00+01:00"}},
		{"RFC 3339 key with trailing zeros is a string only", []string{"2026-12-01T10:00:00.000Z"}, bson.A{"2026-12-01T10:00:00.000Z"}},
		{"several keys keep their order", []string{"a", "7"}, bson.A{"a", "7", int64(7)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, idValues(tt.keys))
		})
	}
}

// TestKeyOfAndIDValuesAreInverses pins the contract of the two functions: the key
// of an _id reads back to that _id.
func TestKeyOfAndIDValuesAreInverses(t *testing.T) {
	oid, err := bson.ObjectIDFromHex("507f1f77bcf86cd799439011")
	require.NoError(t, err)
	tests := []struct {
		name string
		id   any
	}{
		{"string", "plain"},
		{"numeric string", "5"},
		{"hex string", "507f1f77bcf86cd799439011"},
		{"objectid", oid},
		{"int32", int32(5)},
		{"int64", int64(-9000000000)},
		{"largest int64", int64(math.MaxInt64)},
		{"date", bson.NewDateTimeFromTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))},
		{"date with milliseconds", bson.DateTime(1796119200123)},
		{"date before 1970", bson.DateTime(-86400000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidates := idValues([]string{KeyOf(tt.id)})
			want := tt.id
			// The int candidate is an int64 whatever the width of the stored int.
			if n, ok := tt.id.(int32); ok {
				want = int64(n)
			}
			require.Contains(t, candidates, want)
		})
	}
}

func TestResolveIDs(t *testing.T) {
	oid, err := bson.ObjectIDFromHex("507f1f77bcf86cd799439011")
	require.NoError(t, err)
	date := bson.NewDateTimeFromTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))

	tests := []struct {
		name    string
		keys    []string
		ids     []any
		want    map[string]any
		wantErr string
	}{
		{"no document", []string{"a"}, nil, map[string]any{}, ""},
		{
			"one document keeps its own _id type",
			[]string{"5", "2026-12-01T10:00:00Z", "507f1f77bcf86cd799439011"},
			[]any{int32(5), date, oid},
			map[string]any{"5": int32(5), "2026-12-01T10:00:00Z": date, "507f1f77bcf86cd799439011": oid},
			"",
		},
		{
			"an upper case hex key finds its ObjectID",
			[]string{"507F1F77BCF86CD799439011"},
			[]any{oid},
			map[string]any{"507F1F77BCF86CD799439011": oid},
			"",
		},
		{
			"an upper case hex key does not take a lower case string id",
			[]string{"507F1F77BCF86CD799439011"},
			[]any{"507f1f77bcf86cd799439011"},
			map[string]any{},
			"",
		},
		{
			"an upper case hex string id and an ObjectID share a key",
			[]string{"507F1F77BCF86CD799439011"},
			[]any{"507F1F77BCF86CD799439011", oid},
			nil,
			`matches 2 documents with _id types objectId and string`,
		},
		{"a key without a document is absent", []string{"a", "b"}, []any{"b"}, map[string]any{"b": "b"}, ""},
		{
			"string and int share a key",
			[]string{"5"},
			[]any{"5", int32(5)},
			nil,
			`mongodb: ambiguous key "5": matches 2 documents with _id types int and string. Select one by type with select(._id == ...), or use iq exec`,
		},
		{
			"string and objectId share a key",
			[]string{"507f1f77bcf86cd799439011"},
			[]any{"507f1f77bcf86cd799439011", oid},
			nil,
			`matches 2 documents with _id types objectId and string`,
		},
		{
			"string and date share a key",
			[]string{"2026-12-01T10:00:00Z"},
			[]any{date, "2026-12-01T10:00:00Z"},
			nil,
			`matches 2 documents with _id types date and string`,
		},
		{"the first ambiguous key in key order is named", []string{"7", "5"}, []any{"5", int32(5), "7", int32(7)}, nil, `ambiguous key "7"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveIDs(tt.keys, tt.ids)
			if tt.wantErr != "" {
				require.ErrorIs(t, err, errAmbiguousKey)
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func mustDecimal(t *testing.T, s string) bson.Decimal128 {
	t.Helper()
	d, err := bson.ParseDecimal128(s)
	require.NoError(t, err)
	return d
}
