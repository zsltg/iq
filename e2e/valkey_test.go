package e2e

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestLiveValkeyModules checks, through the built binary, what the Valkey part
// of the Drivers page states about a valkey-bundle server. The source shows the
// valkey driver, the trace and the errors name valkey, `iq exec` passes
// valkey-search and valkey-json commands through, a bloom key stops a scan, and
// `iq data clear` also drops the search indexes of the database. IQ_VALKEY_URL
// names a valkey-bundle server (the compose valkey service).
func TestLiveValkeyModules(t *testing.T) {
	base := requireLive(t, "IQ_VALKEY_URL")
	valkeyURL, err := withRedisDB(base, e2eRedisDB)
	require.NoError(t, err)

	dir := t.TempDir()
	env := []string{"IQ_CONFIG=" + filepath.Join(dir, "iq.toml")}
	if _, stderr, code := run(t, env, "add", valkeyURL, "-n", "vlive", "--store", "inline"); code != 0 {
		t.Fatalf("add vlive failed: %s", stderr)
	}
	// Start from an empty reserved DB. The flow also ends with a clear.
	mustRun(t, env, "data", "clear", "vlive", "--force")

	require.Contains(t, mustRun(t, env, "ls"), "valkey")
	require.Contains(t, mustRun(t, env, "inspect", "vlive", "--only", "server"), "server_name:valkey")

	// The trace prompt names the backend.
	mustRun(t, env, "--src", "vlive", "exec", "HSET", "book:1", "title", "Dune", "author", "herbert", "year", "1965")
	_, stderr, code := run(t, env, "--src", "vlive", "-v", `.["book:1"].title`)
	require.Zerof(t, code, "traced read failed: %s", stderr)
	require.Contains(t, stderr, "valkey> TYPE book:1")

	// valkey-search: an index is per database, and a new index fills in the
	// background. So the test waits until the search finds the book.
	mustRun(t, env, "--src", "vlive", "exec", "FT.CREATE", "books-idx", "ON", "HASH", "PREFIX", "1", "book:",
		"SCHEMA", "title", "TEXT", "author", "TAG", "year", "NUMERIC")
	var out string
	for range 50 {
		out = mustRun(t, env, "--src", "vlive", "exec", "FT.SEARCH", "books-idx", "@author:{herbert}", "RETURN", "1", "title")
		if strings.Contains(out, "Dune") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.Contains(t, out, "book:1")
	require.Contains(t, out, "Dune")
	// valkey-search 1.3 runs a bare * as a match-all query.
	require.Contains(t, mustRun(t, env, "--src", "vlive", "exec", "FT.SEARCH", "books-idx", "*", "NOCONTENT"), "book:1")

	// valkey-json: a document reads back through exec and through a filter.
	mustRun(t, env, "--src", "vlive", "exec", "JSON.SET", "doc:1", "$", `{"city":"Budapest"}`)
	require.Contains(t, mustRun(t, env, "--src", "vlive", "exec", "JSON.GET", "doc:1"), "Budapest")
	require.Contains(t, mustRun(t, env, "--src", "vlive", `.["doc:1"].city`), "Budapest")

	// valkey-bloom: a module type other than JSON stops a scan.
	mustRun(t, env, "--src", "vlive", "exec", "BF.ADD", "seen", "item")
	_, stderr, code = run(t, env, "--src", "vlive", ".[]", "--jsonl")
	require.NotZero(t, code, "a bloom key stops the scan")
	require.Contains(t, stderr, `unsupported valkey type "bloomfltr"`)

	// FLUSHDB removes the index definitions of the database too.
	require.Contains(t, mustRun(t, env, "--src", "vlive", "exec", "FT._LIST"), "books-idx")
	mustRun(t, env, "data", "clear", "vlive", "--force")
	require.NotContains(t, mustRun(t, env, "--src", "vlive", "exec", "FT._LIST"), "books-idx")
}
