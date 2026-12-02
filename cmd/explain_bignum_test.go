package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zsltg/iq/internal/query"
)

// pushesAFilter reports whether the plan sends the predicate to the server or to
// the raw-byte prefilter.
func pushesAFilter(sp sourcePlan) bool {
	on := func(s query.StagePlan) bool {
		return s.State == query.StageOn || s.State == query.StageConditional
	}
	return on(sp.server) || on(sp.prefilter)
}

// TestPlanKeepsNumbersBeyondFloat64PrecisionOnTheClient pins that a number literal
// at or above 2^53 is never pushed. A float64 cannot tell 9007199254740993 from
// 9007199254740992, so a pushed filter would drop the stored int64 value.
func TestPlanKeepsNumbersBeyondFloat64PrecisionOnTheClient(t *testing.T) {
	tests := []struct {
		name  string
		url   string
		field string
	}{
		{"mongo", "mongodb://h/shop", ".n"},
		{"dynamodb", "dynamodb://h/t", ".n"},
		{"couchdb", "couchdb://h/db", ".n"},
		{"elasticsearch", "elasticsearch://h/idx", ".n"},
		{"cassandra", "cassandra://h/ks?table=t", ".n"},
		{"couchbase", "couchbase://h/b", ".n"},
		{"neo4j", "neo4j://h/db", ".n"},
		{"hbase", "hbase://zk/?table=t&types=cf:n=long", ".cf.n"},
		{"file prefilter", "file:///tmp/x.jsonl", ".n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exact := planOf(t, tt.url, `.[] | select(`+tt.field+` == 9007199254740991)`, false)
			require.True(t, pushesAFilter(exact), "control: 2^53-1 is exact and must push")

			big := planOf(t, tt.url, `.[] | select(`+tt.field+` == 9007199254740993)`, false)
			require.False(t, pushesAFilter(big), "2^53+1 must stay on the client")
			require.Empty(t, big.filter)
		})
	}
}
