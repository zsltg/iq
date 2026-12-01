package e2e

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	iqfile "github.com/zsltg/iq/drivers/file"
)

// e2eRedisDB is the logical Redis database that the live e2e round-trip owns. The
// reserved databases are partitioned so no suite flushes the data of another.
// Databases 15 and 14 are the cmd integration scratch pair (cmd/diff_test.go).
// Database 13 is the private DB of the redis driver (drivers/redis). Database 12
// belongs to these black-box e2e flows.
const e2eRedisDB = 12

// requireLive returns the backend URI from envVar. It skips the test under -short
// (where the binary is never built) or when envVar is unset. There is no localhost
// fallback on purpose. A live flow runs only when its URI is explicitly provided,
// so the offline suite never depends on a reachable server.
func requireLive(t *testing.T, envVar string) string {
	t.Helper()
	skipShort(t)
	u := os.Getenv(envVar)
	if u == "" {
		t.Skipf("live e2e: set %s to a running backend to run this flow", envVar)
	}
	return u
}

// withRedisDB rewrites the database number in the path of a Redis URI, so a flow
// runs against its reserved DB. It does not use whatever the base URI points at.
func withRedisDB(raw string, db int) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse redis url: %w", err)
	}
	u.Path = "/" + strconv.Itoa(db)
	return u.String(), nil
}

// withMongoTarget rewrites a mongo URL to a specific database path and ?collection=,
// so a flow runs against its own throwaway collection.
func withMongoTarget(raw, db, coll string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse mongo url: %w", err)
	}
	u.Path = "/" + db
	q := u.Query()
	q.Set("collection", coll)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// TestLiveKeyValueRoundTrip registers the base URI on its reserved DB, writes a
// typed dump into it, reads it back, deletes a key, and clears the DB. Redis and
// Valkey share the flow because they share the driver. IQ_REDIS_URL gates the
// redis row. IQ_VALKEY_URL gates the valkey row and names a Valkey server with a
// valkey:// or valkeys:// URI.
func TestLiveKeyValueRoundTrip(t *testing.T) {
	tests := []struct {
		name   string
		envVar string
	}{
		{name: "redis", envVar: "IQ_REDIS_URL"},
		{name: "valkey", envVar: "IQ_VALKEY_URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := requireLive(t, tt.envVar)
			redisURL, err := withRedisDB(base, e2eRedisDB)
			require.NoError(t, err)

			dir := t.TempDir()
			env := []string{"IQ_CONFIG=" + filepath.Join(dir, "iq.toml")}

			// A typed dump carries a Redis string and a hash. Their types live outside the
			// value, so a typed record is what round-trips them.
			dump := filepath.Join(dir, "seed.jsonl")
			require.NoError(t, os.WriteFile(dump, []byte(
				`{"key":"iq_e2e:greeting","type":"string","value":"hello-iq"}`+"\n"+
					`{"key":"iq_e2e:book","type":"hash","value":{"title":"Dune"}}`+"\n",
			), 0o600))

			// add echoes the URI, so its failure message must not. The rest carry only handles.
			// --store inline: the IQ_*_URL variables can carry a password, and a test
			// must not write it to the real OS keyring.
			if _, stderr, code := run(t, env, "add", redisURL, "-n", "rlive", "--store", "inline"); code != 0 {
				t.Fatalf("add rlive failed: %s", stderr)
			}
			if _, stderr, code := run(t, env, "add", iqfile.URL(dump), "-n", "rseed"); code != 0 {
				t.Fatalf("add rseed failed: %s", stderr)
			}
			// Start from an empty reserved DB so the counts below are deterministic.
			mustRun(t, env, "data", "clear", "rlive", "--force")

			_, stderr, code := run(t, env, "--src", "rseed", "--insert", "rlive")
			require.Zerof(t, code, "insert failed: %s", stderr)
			require.Contains(t, stderr, "new 2") // the write summary is progress, on stderr

			// A bounded .[] scan streams the values back out of the keyspace.
			out, stderr, code := run(t, env, "--src", "rlive", ".[]", "--jsonl")
			require.Zerof(t, code, "scan failed: %s", stderr)
			require.Contains(t, out, "hello-iq")
			require.Contains(t, out, "Dune")

			// exec forwards a raw command: the hash key kept its native Redis type.
			out, stderr, code = run(t, env, "--src", "rlive", "exec", "TYPE", "iq_e2e:book")
			require.Zerof(t, code, "exec TYPE failed: %s", stderr)
			require.Contains(t, out, "hash")

			// data delete removes named keys. The report is honest about a key already absent,
			// and no prompt is needed because the key list is the confirmation.
			_, stderr, code = run(t, env, "data", "delete", "rlive", "iq_e2e:greeting", "iq_e2e:absent")
			require.Zerof(t, code, "delete failed: %s", stderr)
			require.Contains(t, stderr, "deleted 1 key(s), 1 already absent")
			// The deleted key now reads null. The untouched key still resolves.
			out, stderr, code = run(t, env, "--src", "rlive", `.["iq_e2e:greeting"]`)
			require.Zerof(t, code, "get after delete failed: %s", stderr)
			require.Contains(t, out, "null")
			out, stderr, code = run(t, env, "--src", "rlive", "exec", "TYPE", "iq_e2e:book")
			require.Zerof(t, code, "exec TYPE after delete failed: %s", stderr)
			require.Contains(t, out, "hash")

			// Clear empties the DB. DBSIZE proves nothing is left.
			mustRun(t, env, "data", "clear", "rlive", "--force")
			out, stderr, code = run(t, env, "--src", "rlive", "exec", "DBSIZE")
			require.Zerof(t, code, "exec DBSIZE failed: %s", stderr)
			require.Contains(t, out, "(integer) 0")
		})
	}
}

func TestLiveMongoRoundTrip(t *testing.T) {
	base := requireLive(t, "IQ_MONGO_URL")
	// A per-process collection keeps concurrent runs from colliding. It is dropped at
	// the end regardless of how the test exits.
	coll := fmt.Sprintf("iq_e2e_%d", os.Getpid())
	mongoURL, err := withMongoTarget(base, "iq_e2e", coll)
	require.NoError(t, err)

	dir := t.TempDir()
	env := []string{"IQ_CONFIG=" + filepath.Join(dir, "iq.toml")}

	if _, stderr, code := run(t, env, "add", mongoURL, "-n", "mlive", "--store", "inline"); code != 0 {
		t.Fatalf("add mlive failed: %s", stderr)
	}
	// Cleanup runs after t.Context() is canceled, so drop under a background context.
	t.Cleanup(func() { _, _, _ = runCtx(t, context.Background(), "", env, "data", "drop", "mlive", "--force") })

	// Typed JSONL on stdin is an implicit source. Each value is a document.
	seed := `{"key":"1","type":"document","value":{"title":"Dune","year":1965}}` + "\n" +
		`{"key":"2","type":"document","value":{"title":"Hyperion","year":1989}}` + "\n"
	_, stderr, code := runIn(t, seed, env, "--insert", "mlive")
	require.Zerof(t, code, "insert failed: %s", stderr)
	require.Contains(t, stderr, "new 2") // the write summary is progress, on stderr

	// A bounded .[] scan streams both documents back.
	out, stderr, code := run(t, env, "--src", "mlive", ".[]", "--jsonl")
	require.Zerof(t, code, "scan failed: %s", stderr)
	require.Contains(t, out, "Dune")
	require.Contains(t, out, "Hyperion")

	// A bounded key read fetches one document by its _id.
	out, stderr, code = run(t, env, "--src", "mlive", `.["1"]`)
	require.Zerof(t, code, "get failed: %s", stderr)
	require.Contains(t, out, "Dune")

	countCmd := fmt.Sprintf(`{"count":%q}`, coll)
	out, stderr, code = run(t, env, "--src", "mlive", "exec", countCmd)
	require.Zerof(t, code, "exec count failed: %s", stderr)
	require.Contains(t, out, `"n": 2`)

	// data delete removes one document by _id. A key already absent is reported, not an
	// error. The surviving document still reads back.
	_, stderr, code = run(t, env, "data", "delete", "mlive", "1", "absent")
	require.Zerof(t, code, "delete failed: %s", stderr)
	require.Contains(t, stderr, "deleted 1 key(s), 1 already absent")
	out, stderr, code = run(t, env, "--src", "mlive", `.["1"]`)
	require.Zerof(t, code, "get after delete failed: %s", stderr)
	require.Contains(t, out, "null")
	out, stderr, code = run(t, env, "--src", "mlive", `.["2"]`)
	require.Zerof(t, code, "get survivor after delete failed: %s", stderr)
	require.Contains(t, out, "Hyperion")

	// Clear empties the collection. The count drops to zero.
	mustRun(t, env, "data", "clear", "mlive", "--force")
	out, stderr, code = run(t, env, "--src", "mlive", "exec", countCmd)
	require.Zerof(t, code, "exec count after clear failed: %s", stderr)
	require.Contains(t, out, `"n": 0`)
}

// clusterRefusal is the error of a command that opens a Redis server in cluster
// mode.
const clusterRefusal = "connect redis: the server runs in cluster mode, which iq does not support yet. " +
	"A scan would read only the keys of one node. Connect to a server that does not run in cluster mode"

// TestLiveRedisClusterRefused proves that iq refuses a node of a Redis cluster.
// Before the fix, a scan returned the keys of one node and exited 0, and a named
// read of a key on another node printed a raw MOVED reply. IQ_REDIS_CLUSTER_URL
// names a node of a seeded cluster: the redis-cluster service of compose.yaml.
// The ACL user reader of that service may read book:* keys and run PING only, so
// iq cannot run INFO for that user, and the refusal must still happen.
func TestLiveRedisClusterRefused(t *testing.T) {
	base := requireLive(t, "IQ_REDIS_CLUSTER_URL")
	reader, err := url.Parse(base)
	require.NoError(t, err)
	reader.User = url.UserPassword("reader", "reader-test-only")
	tests := []struct {
		name string
		url  string
	}{
		{"default user", base},
		{"read-only ACL user", reader.String()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := []string{"IQ_CONFIG=" + filepath.Join(t.TempDir(), "iq.toml")}

			// add verifies the source, so it refuses the node too. Its failure
			// message carries no URI, so the test can print it.
			out, stderr, code := run(t, env, "add", tt.url, "-n", "cl", "--store", "inline")
			require.Equal(t, 1, code)
			require.Empty(t, out)
			require.Equal(t, "iq: verify cl: "+clusterRefusal+" (use --skip-verify to add it anyway)\n", stderr)

			_, stderr, code = run(t, env, "add", tt.url, "-n", "cl", "--store", "inline", "--skip-verify")
			require.Zerof(t, code, "add --skip-verify failed: %s", stderr)

			for _, args := range [][]string{
				{"--src", "cl", "--unbounded", "keys | length"},
				{"--src", "cl", ".[]"},
				{"--src", "cl", `.["book:1"]`},
				{"--src", "cl", "exec", "GET", "book:1"},
			} {
				out, stderr, code := run(t, env, args...)
				require.Equalf(t, 1, code, "iq %v", args)
				require.Emptyf(t, out, "iq %v", args)
				require.Equalf(t, "iq: "+clusterRefusal+"\n", stderr, "iq %v", args)
			}
		})
	}
}
