package e2e

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
	"github.com/stretchr/testify/require"
)

// TestLiveNeo4jPushdownKeepsResults seeds a date, a datetime, a duration, a byte
// array, and a NaN float, each next to the string with the same text. It runs each
// string equality twice: with pushdown, and with --no-compile. Pushdown never
// changes results, so the two outputs must match. Neo4j compares these values
// with a string as not equal, but iq shows them as strings.
func TestLiveNeo4jPushdownKeepsResults(t *testing.T) {
	base := requireLive(t, "IQ_NEO4J_URL")
	u, err := url.Parse(base)
	require.NoError(t, err)
	pass, _ := u.User.Password()
	label := fmt.Sprintf("E2eShown%d", os.Getpid())

	driver, err := neo4j.NewDriver(u.Scheme+"://"+u.Host, neo4j.BasicAuth(u.User.Username(), pass, ""))
	require.NoError(t, err)
	t.Cleanup(func() { _ = driver.Close(context.Background()) })
	// Seed the database that the iq source reads: ?database= or the iq default.
	// The driver default is the home database of the user, which can differ.
	database := u.Query().Get("database")
	if database == "" {
		database = "neo4j"
	}
	runCypher := func(cypher string, params map[string]any) {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := neo4j.ExecuteQuery(cctx, driver, cypher, params, neo4j.EagerResultTransformer, neo4j.ExecuteQueryWithDatabase(database))
		require.NoError(t, err)
	}
	t.Cleanup(func() { runCypher("MATCH (n:"+label+") DETACH DELETE n", nil) })
	runCypher("CREATE (:"+label+` {id:'date', v:date('2026-12-01')}),
		(:`+label+` {id:'date_s', v:'2026-12-01'}),
		(:`+label+` {id:'datetime', v:datetime('2026-12-01T10:00:00Z')}),
		(:`+label+` {id:'datetime_s', v:'2026-12-01T10:00:00Z'}),
		(:`+label+` {id:'duration', v:duration('P1D')}),
		(:`+label+` {id:'duration_s', v:'P1D'}),
		(:`+label+` {id:'nan', v:0.0/0.0}),
		(:`+label+` {id:'nan_s', v:'NaN'}),
		(:`+label+` {id:'other', v:'unrelated'})`, nil)
	runCypher("CREATE (:"+label+" {id:'bytes', v:$b}), (:"+label+" {id:'bytes_s', v:$s})",
		map[string]any{"b": []byte("abc"), "s": "YWJj"})

	env := []string{"IQ_CONFIG=" + t.TempDir() + "/iq.toml"}
	// --store inline: the URI can carry a password, and a test must not write it to
	// the real OS keyring.
	if _, stderr, code := run(t, env, "add", base+"?label="+label+"&key=id", "-n", "shown", "--store", "inline"); code != 0 {
		t.Fatalf("add failed: %s", stderr)
	}
	rows := []struct{ name, text string }{
		{"date text", "2026-12-01"},
		{"datetime text", "2026-12-01T10:00:00Z"},
		{"duration text", "P1D"},
		{"byte array text", "YWJj"},
		{"NaN text", "NaN"},
	}
	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			filter := fmt.Sprintf(`.[] | select(.v == %q) | .id`, tt.text)
			pushed, stderr, code := run(t, env, filter, "--src", "shown", "-r")
			require.Zerof(t, code, "pushdown run failed: %s", stderr)
			full, stderr, code := run(t, env, filter, "--src", "shown", "-r", "--no-compile")
			require.Zerof(t, code, "no-compile run failed: %s", stderr)

			require.Len(t, sortedLines(pushed), 2)
			require.Equal(t, sortedLines(full), sortedLines(pushed))
		})
	}
}
