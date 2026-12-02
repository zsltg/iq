package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// mongoFixture is a throwaway MongoDB database with registered sources. The sources
// are named after their collections.
type mongoFixture struct {
	env []string
}

// newMongoFixture seeds the collections in docs, registers one source for each, and
// drops the database when the test ends. The database name carries the process id,
// so concurrent runs do not collide. The seed uses the driver of MongoDB directly,
// so a document keeps its exact BSON types.
func newMongoFixture(t *testing.T, docs map[string][]any) mongoFixture {
	t.Helper()
	base := requireLive(t, "IQ_MONGO_URL")
	db := fmt.Sprintf("iq_e2e_mongo_%d", os.Getpid())

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(base))
	require.NoError(t, err)
	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dropCancel()
		_ = client.Database(db).Drop(dropCtx)
		_ = client.Disconnect(dropCtx)
	})
	require.NoError(t, client.Database(db).Drop(ctx))

	env := []string{"IQ_CONFIG=" + filepath.Join(t.TempDir(), "iq.toml")}
	for coll, list := range docs {
		_, err := client.Database(db).Collection(coll).InsertMany(ctx, list)
		require.NoError(t, err)
		uri, err := withMongoTarget(base, db, coll)
		require.NoError(t, err)
		// --store inline: the URI can carry a password, and a test must not write it to
		// the real OS keyring. The failure message of add does not echo the URI.
		if _, stderr, code := run(t, env, "add", uri, "-n", coll, "--store", "inline"); code != 0 {
			t.Fatalf("add %s failed: %s", coll, stderr)
		}
	}
	return mongoFixture{env: env}
}

// pushdownDocs holds one document for each BSON type that iq shows as a string,
// next to the string that has the same text. The collection s holds the documents
// whose value shows as a string. The collection nest holds a date inside a
// document. A mixed collection would make test() stop with a jq error on a number.
func pushdownDocs(t *testing.T) map[string][]any {
	t.Helper()
	oid, err := bson.ObjectIDFromHex("507f1f77bcf86cd799439011")
	require.NoError(t, err)
	dec, err := bson.ParseDecimal128("1.5")
	require.NoError(t, err)
	when := bson.NewDateTimeFromTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	uuid := bson.Binary{Subtype: 4, Data: []byte{0x12, 0x3e, 0x45, 0x67, 0xe8, 0x9b, 0x12, 0xd3, 0xa4, 0x56, 0x42, 0x66, 0x14, 0x17, 0x40, 0x00}}

	all := []bson.M{
		{"_id": "a_date", "v": when},
		{"_id": "b_string", "v": "2026-12-01T10:00:00Z"},
		{"_id": "c_binary", "v": bson.Binary{Subtype: 0, Data: []byte("abc")}},
		{"_id": "c_binstr", "v": "YWJj"},
		{"_id": "d_oid", "v": oid},
		{"_id": "d_oidstr", "v": "507f1f77bcf86cd799439011"},
		{"_id": "e_dec", "v": dec},
		{"_id": "e_decstr", "v": "1.5"},
		{"_id": "e_long", "v": int64(42)},
		{"_id": "f_nested", "v": bson.M{"when": when}},
		{"_id": "f_nestedstr", "v": bson.M{"when": "2026-12-01T10:00:00Z"}},
		{"_id": "g_ts", "v": bson.Timestamp{T: 1764583200, I: 1}},
		{"_id": "h_uuid", "v": uuid},
	}
	var typedDocs, shown []any
	for _, d := range all {
		typedDocs = append(typedDocs, d)
		// The documents that show as a string have an id that starts with a, b, c, d, g or h.
		if strings.ContainsRune("abcdgh", rune(d["_id"].(string)[0])) {
			shown = append(shown, d)
		}
	}
	return map[string][]any{
		"t": typedDocs,
		"s": shown,
		"nest": {
			bson.M{"_id": "f_nested", "w": bson.M{"when": when}},
			bson.M{"_id": "f_nestedstr", "w": bson.M{"when": "2026-12-01T10:00:00Z"}},
		},
	}
}

// TestLiveMongoPushdownKeepsResults runs each filter twice: with pushdown, and with
// --no-compile, which runs the whole filter on the client. Pushdown never changes
// results, so the two outputs must match. A date, an ObjectID, a binary, a
// timestamp, and a UUID show as strings, and the server compares them as other types.
func TestLiveMongoPushdownKeepsResults(t *testing.T) {
	fix := newMongoFixture(t, pushdownDocs(t))
	rows := []struct {
		name   string
		source string
		sel    string
	}{
		{"date text equals", "t", `.v == "2026-12-01T10:00:00Z"`},
		{"binary text equals", "t", `.v == "YWJj"`},
		{"ObjectID text equals", "t", `.v == "507f1f77bcf86cd799439011"`},
		{"timestamp text equals", "t", `.v == "{1764583200 1}"`},
		{"UUID text equals", "t", `.v == "Ej5FZ+ibEtOkVkJmFBdAAA=="`},
		{"decimal text equals", "t", `.v == "1.5"`},
		{"nested date text equals", "nest", `.w.when == "2026-12-01T10:00:00Z"`},
		{"or of two text equalities", "t", `.v == "2026-12-01T10:00:00Z" or .v == "YWJj"`},
		{"test on a date", "s", `.v | test("^2026-12")`},
		{"test on an ObjectID", "s", `.v | test("^507f")`},
		{"test on a binary", "s", `.v | test("YWJj")`},
		{"string greater than", "t", `.v > "2026-12-01"`},
		{"string greater or equal", "t", `.v >= "2026-12-01T10:00:00Z"`},
		{"string less than", "s", `.v < "2027"`},
		{"string less or equal", "s", `.v <= "2026-12-01T10:00:00Z"`},
		{"number greater than", "t", `.v > 5`},
		{"length of a date", "t", `.v | length == 20`},
		{"length of an ObjectID", "t", `.v | length == 24`},
		{"text not equals", "t", `.v != "2026-12-01T10:00:00Z"`},
		{"text equals then not", "t", `.v == "2026-12-01T10:00:00Z" | not`},
		{"has field", "t", `has("v")`},
	}
	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			filter := fmt.Sprintf(".[] | select(%s) | ._id", tt.sel)
			pushed, stderr, code := run(t, fix.env, filter, "--src", tt.source, "-r")
			require.Zerof(t, code, "pushdown run failed: %s", stderr)
			full, stderr, code := run(t, fix.env, filter, "--src", tt.source, "-r", "--no-compile")
			require.Zerof(t, code, "no-compile run failed: %s", stderr)

			require.Equal(t, sortedLines(full), sortedLines(pushed))
		})
	}
}

// sortedLines splits the output into lines and sorts them, because a scan has no
// fixed order.
func sortedLines(out string) []string {
	lines := strings.Fields(out)
	slices.Sort(lines)
	return lines
}

// TestLiveMongoKeysOfTypedIDs checks that a key that iq lists reads back, writes
// back, and deletes, for an integer, a date, an ObjectID, and a string _id.
func TestLiveMongoKeysOfTypedIDs(t *testing.T) {
	oid, err := bson.ObjectIDFromHex("507f1f77bcf86cd799439012")
	require.NoError(t, err)
	typed := []any{
		bson.M{"_id": bson.NewDateTimeFromTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)), "what": "date id"},
		bson.M{"_id": int32(5), "what": "int id"},
		bson.M{"_id": oid, "what": "oid id"},
		bson.M{"_id": "plain", "what": "string id"},
	}
	fix := newMongoFixture(t, map[string][]any{
		"k":   typed,
		"k3":  typed,
		"amb": {bson.M{"_id": "5", "what": "string id"}, bson.M{"_id": int32(5), "what": "int id"}, bson.M{"_id": "other"}},
	})

	t.Run("keys read back", func(t *testing.T) {
		tests := []struct {
			key  string
			want string
		}{
			{"2026-12-01T10:00:00Z", `"date id"`},
			{"5", `"int id"`},
			{"507f1f77bcf86cd799439012", `"oid id"`},
			{"plain", `"string id"`},
			{"1796119200000", "null"},
		}
		for _, tt := range tests {
			out := mustRun(t, fix.env, "--src", "k", fmt.Sprintf(`.[%q] | .what`, tt.key))
			require.Equal(t, tt.want, strings.TrimSpace(out), tt.key)
		}
	})

	t.Run("the key of a listed document reads back", func(t *testing.T) {
		out := mustRun(t, fix.env, "--src", "k", "--unbounded", "-r", "keys[]")
		for key := range strings.FieldsSeq(out) {
			got := mustRun(t, fix.env, "--src", "k", fmt.Sprintf(`.[%q] | .what`, key))
			require.NotEqualf(t, "null", strings.TrimSpace(got), "key %s", key)
		}
	})

	t.Run("a normalized write onto the same collection adds no document", func(t *testing.T) {
		_, stderr, code := run(t, fix.env, "--src", "k3", "--insert", "k3")
		require.Zerof(t, code, "insert failed: %s", stderr)
		require.Contains(t, stderr, "new 0, overwritten 4, skipped 0")
		count := mustRun(t, fix.env, "--src", "k3", "--unbounded", "length")
		require.Equal(t, "4", strings.TrimSpace(count))
	})

	t.Run("delete reaches an integer and a date _id", func(t *testing.T) {
		_, stderr, code := run(t, fix.env, "data", "delete", "k", "5", "2026-12-01T10:00:00Z")
		require.Zerof(t, code, "delete failed: %s", stderr)
		require.Contains(t, stderr, "deleted 2 key(s), 0 already absent")
	})

	t.Run("an ambiguous key is an error for read, write, and delete", func(t *testing.T) {
		const want = `mongodb: ambiguous key "5": matches 2 documents with _id types int and string`
		_, stderr, code := run(t, fix.env, "--src", "amb", `.["5"]`)
		require.Equal(t, 1, code)
		require.Contains(t, stderr, want)

		_, stderr, code = runIn(t, `{"key":"5","type":"document","value":{"n":1}}`+"\n", fix.env, "--insert", "amb")
		require.Equal(t, 1, code)
		require.Contains(t, stderr, want)

		_, stderr, code = run(t, fix.env, "data", "delete", "amb", "other", "5")
		require.Equal(t, 1, code)
		require.Contains(t, stderr, want)
		// The refused delete removed nothing, and a scan still shows both documents.
		out := mustRun(t, fix.env, "--src", "amb", ".[] | ._id", "--jsonl")
		require.ElementsMatch(t, []string{`"5"`, "5", `"other"`}, strings.Fields(out))
	})
}
