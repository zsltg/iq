package hbase

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tsuna/gohbase/filter"

	"github.com/zsltg/iq/internal/predicate"
)

func TestToFilterPushable(t *testing.T) {
	types := typeMap{cellKey("cf", "age"): ctLong}
	tests := []struct {
		name string
		pred predicate.Node
		want bool
	}{
		{
			name: "text column equality",
			pred: predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
			want: true,
		},
		{
			name: "declared long equality",
			pred: predicate.Eq{Path: []string{"cf", "age"}, Value: float64(30)},
			want: true,
		},
		{
			name: "and of equalities",
			pred: predicate.And{
				predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
				predicate.Eq{Path: []string{"cf", "age"}, Value: float64(30)},
			},
			want: true,
		},
		{
			name: "and with one pushable conjunct",
			pred: predicate.And{
				predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
				predicate.Cmp{Path: []string{"cf", "age"}, Op: predicate.Gt, Value: float64(10)},
			},
			want: true,
		},
		{
			name: "numeric literal on undeclared column not pushable",
			pred: predicate.Eq{Path: []string{"cf", "author"}, Value: float64(1)},
			want: false,
		},
		{
			name: "single-segment path not pushable",
			pred: predicate.Eq{Path: []string{"author"}, Value: "Herbert"},
			want: false,
		},
		{
			name: "range not pushable",
			pred: predicate.Cmp{Path: []string{"cf", "age"}, Op: predicate.Gt, Value: float64(10)},
			want: false,
		},
		{
			name: "exists not pushable",
			pred: predicate.Exists{Path: []string{"cf", "author"}},
			want: false,
		},
		{
			name: "or not pushable",
			pred: predicate.Or{
				predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
				predicate.Eq{Path: []string{"cf", "author"}, Value: "Simmons"},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, ok := toFilter(types, tt.pred)
			require.Equal(t, tt.want, ok)
			if tt.want {
				require.NotNil(t, f)
			}
		})
	}
}

func TestPushedColumns(t *testing.T) {
	types := typeMap{cellKey("cf", "age"): ctInt}
	tests := []struct {
		name string
		pred predicate.Node
		want []string
	}{
		{
			name: "single equality",
			pred: predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
			want: []string{cellKey("cf", "author")},
		},
		{
			name: "and of two",
			pred: predicate.And{
				predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
				predicate.Eq{Path: []string{"cf", "year"}, Value: "1965"},
			},
			want: []string{cellKey("cf", "author"), cellKey("cf", "year")},
		},
		{
			name: "and with one pushable conjunct pushes that one column",
			pred: predicate.And{
				predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
				predicate.Cmp{Path: []string{"cf", "age"}, Op: predicate.Gt, Value: float64(10)},
			},
			want: []string{cellKey("cf", "author")},
		},
		{
			name: "an equality that does not encode is not listed",
			pred: predicate.And{
				predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
				predicate.Eq{Path: []string{"cf", "age"}, Value: "old"},
			},
			want: []string{cellKey("cf", "author")},
		},
		{
			name: "a path that is not family:qualifier is not listed",
			pred: predicate.Eq{Path: []string{"author"}, Value: "Herbert"},
		},
		{
			name: "nothing pushable",
			pred: predicate.Cmp{Path: []string{"cf", "age"}, Op: predicate.Lt, Value: float64(5)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, pushedColumns(types, tt.pred))
		})
	}
}

// columnFilter is the filter that eqToFilter builds for cf:q and the raw value.
func columnFilter(value []byte) filter.Filter {
	return columnEquals("cf", "q", value)
}

func TestEqToFilterValues(t *testing.T) {
	tests := []struct {
		name  string
		ct    colType
		value any
		want  filter.Filter // nil means not pushed
	}{
		{
			name:  "auto base64 of non-UTF-8 bytes matches text and raw bytes",
			ct:    ctAuto,
			value: "/w==",
			want:  filter.NewList(filter.MustPassOne, columnFilter([]byte("/w==")), columnFilter([]byte{0xff})),
		},
		{
			name:  "auto base64 of valid UTF-8 keeps one filter",
			ct:    ctAuto,
			value: "YWJj",
			want:  columnFilter([]byte("YWJj")),
		},
		{
			name:  "auto plain text keeps one filter",
			ct:    ctAuto,
			value: "hello",
			want:  columnFilter([]byte("hello")),
		},
		{
			name:  "auto non-canonical base64 keeps one filter",
			ct:    ctAuto,
			value: "/w=",
			want:  columnFilter([]byte("/w=")),
		},
		{
			name:  "auto base64 with stray low bits keeps one filter",
			ct:    ctAuto,
			value: "/x==",
			want:  columnFilter([]byte("/x==")),
		},
		{
			name:  "bytes column decodes the base64",
			ct:    ctBytes,
			value: "/w==",
			want:  columnFilter([]byte{0xff}),
		},
		{
			name:  "text column keeps the text",
			ct:    ctText,
			value: "/w==",
			want:  columnFilter([]byte("/w==")),
		},
		{name: "long with a string is not pushed", ct: ctLong, value: "5"},
		{name: "int with a string is not pushed", ct: ctInt, value: "5"},
		{name: "double with a string is not pushed", ct: ctDouble, value: "NaN"},
		{name: "bool with a string is not pushed", ct: ctBool, value: "true"},
		{
			name:  "long with a number is pushed",
			ct:    ctLong,
			value: float64(5),
			want:  columnFilter([]byte{0, 0, 0, 0, 0, 0, 0, 5}),
		},
		{
			name:  "bool with a bool is pushed",
			ct:    ctBool,
			value: true,
			want:  columnFilter([]byte{1}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			types := typeMap{cellKey("cf", "q"): tt.ct}
			f, ok := eqToFilter(types, predicate.Eq{Path: []string{"cf", "q"}, Value: tt.value})
			require.Equal(t, tt.want != nil, ok)
			if tt.want != nil {
				require.Equal(t, tt.want, f)
			}
		})
	}
}

func TestToFilterAndDropsDeclinedConjunct(t *testing.T) {
	types := typeMap{cellKey("cf", "n"): ctLong}
	pred := predicate.And{
		predicate.Eq{Path: []string{"cf", "n"}, Value: "5"},
		predicate.Eq{Path: []string{"cf", "author"}, Value: "Herbert"},
	}
	f, ok := toFilter(types, pred)
	require.True(t, ok)
	require.Equal(t, columnEquals("cf", "author", []byte("Herbert")), f)
	require.Equal(t, []string{cellKey("cf", "author")}, pushedColumns(types, pred))
}

// The filters above rely on how decodeCell shows a cell. These rows pin it.
func TestDecodeCellShapesBehindFilterOn(t *testing.T) {
	tests := []struct {
		name string
		ct   colType
		b    []byte
		want any
	}{
		{"auto non-UTF-8 shows base64", ctAuto, []byte{0xff}, "/w=="},
		{"auto UTF-8 shows text", ctAuto, []byte("YWJj"), "YWJj"},
		{"long of wrong width shows text", ctLong, []byte("5"), "5"},
		{"double NaN shows text", ctDouble, []byte{0x7f, 0xf8, 0, 0, 0, 0, 0, 1}, "NaN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, decodeCell(tt.ct, tt.b, nil))
		})
	}
}
