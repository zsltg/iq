package mongo

import (
	"context"
	"maps"
	"math/big"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/zsltg/iq/internal/query"
)

func TestPutUpsertIntegration(t *testing.T) {
	store := openIntegration(t, "put_upsert")
	seedDocs(t, store, nil)
	ctx := testContext(t)

	// First write: two new documents.
	stat, err := store.Put(ctx, []query.Record{
		{Key: "a", Value: map[string]any{"n": 1}},
		{Key: "b", Value: map[string]any{"n": 2}},
	}, query.Upsert)
	require.NoError(t, err)
	require.Equal(t, 2, stat.Written)
	require.Equal(t, 0, stat.Overwritten)

	// Re-write one existing and one new: one overwrite, one insert.
	stat, err = store.Put(ctx, []query.Record{
		{Key: "a", Value: map[string]any{"n": 10}},
		{Key: "c", Value: map[string]any{"n": 3}},
	}, query.Upsert)
	require.NoError(t, err)
	require.Equal(t, 1, stat.Written)
	require.Equal(t, 1, stat.Overwritten)

	got, err := store.Get(ctx, []string{"a"})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"_id": "a", "n": 10}, got["a"])
}

// TestPutBigIntegerIsADecimal128Integration pins the server side of a big integer
// write. The server stores a Decimal128, so it compares the value as a number,
// and a read gives back the same value.
func TestPutBigIntegerIsADecimal128Integration(t *testing.T) {
	store := openIntegration(t, "put_bigint")
	seedDocs(t, store, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	big30, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	big40 := new(big.Int).Exp(big.NewInt(10), big.NewInt(40), nil)

	_, err := store.Put(ctx, []query.Record{
		{Key: "a", Value: map[string]any{"n": big30}},
		{Key: "b", Value: map[string]any{"n": big40}},
	}, query.Upsert)
	require.NoError(t, err)

	coll := store.db.Collection(store.collection)
	var raw bson.M
	require.NoError(t, coll.FindOne(ctx, bson.M{"_id": "a"}).Decode(&raw))
	require.IsType(t, bson.Decimal128{}, raw["n"])

	// A numeric filter matches both, which a string would not.
	n, err := coll.CountDocuments(ctx, bson.M{"n": bson.M{"$gt": int64(9)}})
	require.NoError(t, err)
	require.Equal(t, int64(2), n)

	got, err := store.Get(ctx, []string{"a", "b"})
	require.NoError(t, err)
	require.Equal(t, "123456789012345678901234567890", got["a"].(map[string]any)["n"])
	require.Equal(t, "1E+40", got["b"].(map[string]any)["n"])
}

func TestPutUpsertMixedKeyedAndKeylessIntegration(t *testing.T) {
	store := openIntegration(t, "put_mixed")
	seedDocs(t, store, nil)
	ctx := testContext(t)

	// A keyed record is upserted by _id. A keyless record (foreign JSON) is
	// inserted with a minted _id. Both count as written, so the total sums the two
	// counts.
	stat, err := store.Put(ctx, []query.Record{
		{Key: "keyed", Value: map[string]any{"n": 1}},
		{Value: map[string]any{"n": 2}},
	}, query.Upsert)
	require.NoError(t, err)
	require.Equal(t, 2, stat.Written)
	require.Equal(t, 0, stat.Overwritten)

	n, err := store.EstimateCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
}

func TestPutInsertOnlySkipsExisting(t *testing.T) {
	store := openIntegration(t, "put_insertonly")
	seedDocs(t, store, nil)
	ctx := testContext(t)

	_, err := store.Put(ctx, []query.Record{{Key: "a", Value: map[string]any{"n": 1}}}, query.Upsert)
	require.NoError(t, err)

	stat, err := store.Put(ctx, []query.Record{
		{Key: "a", Value: map[string]any{"n": 99}},
		{Key: "b", Value: map[string]any{"n": 2}},
	}, query.InsertOnly)
	require.NoError(t, err)
	require.Equal(t, 1, stat.Written)
	require.Equal(t, 1, stat.Skipped)

	// The existing document was not clobbered.
	got, err := store.Get(ctx, []string{"a", "b"})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"_id": "a", "n": 1}, got["a"])
	// The insert is unordered, so the collision on "a" does not stop "b" from
	// landing. The reported write happened.
	require.Equal(t, map[string]any{"_id": "b", "n": 2}, got["b"])
}

func TestClearAndDropIntegration(t *testing.T) {
	store := openIntegration(t, "clear_drop")
	seedDocs(t, store, []any{map[string]any{"_id": "a", "n": 1}})
	ctx := testContext(t)

	require.NoError(t, store.Clear(ctx))
	n, err := store.EstimateCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), n)

	// Drop on an empty/existing collection is a no-op-safe removal.
	require.NoError(t, store.Drop(ctx))
}

func TestDeleteIntegration(t *testing.T) {
	store := openIntegration(t, "delete_docs")
	seedDocs(t, store, nil)
	ctx := testContext(t)

	_, err := store.Put(ctx, []query.Record{
		{Key: "d1", Value: map[string]any{"n": 1}},
		{Key: "d2", Value: map[string]any{"n": 2}},
		{Key: "keep", Value: map[string]any{"n": 3}},
	}, query.Upsert)
	require.NoError(t, err)

	// Two present keys delete, and one absent key is missing. The counts sum to
	// the
	// request size because DeletedCount is exact.
	stat, err := store.Delete(ctx, []string{"d1", "d2", "absent"})
	require.NoError(t, err)
	require.Equal(t, 2, stat.Deleted)
	require.Equal(t, 1, stat.Missing)

	got, err := store.Get(ctx, []string{"d1", "d2", "keep"})
	require.NoError(t, err)
	require.Nil(t, got["d1"], "deleted key reads as null")
	require.Nil(t, got["d2"], "deleted key reads as null")
	require.Equal(t, map[string]any{"_id": "keep", "n": 3}, got["keep"], "untouched key survives")
}

func TestDeleteEmptyIsNoOpIntegration(t *testing.T) {
	store := openIntegration(t, "delete_empty")

	stat, err := store.Delete(testContext(t), nil)

	require.NoError(t, err)
	require.Equal(t, query.DeleteStat{}, stat, "an empty delete is a zero-stat no-op")
}

func TestTypedScanRoundTripIntegration(t *testing.T) {
	store := openIntegration(t, "typed_scan")
	seedDocs(t, store, nil)
	ctx := testContext(t)

	_, err := store.Put(ctx, []query.Record{
		{Key: "a", Value: map[string]any{"n": 1}},
		{Key: "b", Value: map[string]any{"n": 2}},
	}, query.Upsert)
	require.NoError(t, err)

	var got []query.Record
	require.NoError(t, store.TypedScan(ctx, func(batch []query.Record) error {
		got = append(got, batch...)
		return nil
	}))
	sort.Slice(got, func(i, j int) bool { return got[i].Key < got[j].Key })
	require.Len(t, got, 2)
	require.Equal(t, "a", got[0].Key)
	require.Equal(t, "document", got[0].Type)
	require.Equal(t, map[string]any{"_id": "a", "n": 1}, got[0].Value)
}

func TestPutEmptyBatchIsNoOp(t *testing.T) {
	store := openIntegration(t, "put_empty")
	seedDocs(t, store, nil)

	stat, err := store.Put(testContext(t), nil, query.Upsert)

	require.NoError(t, err, "an empty batch is a no-op, not an empty bulk write")
	require.Equal(t, query.WriteStat{}, stat)
}

// TestPutRejectsNonObjectValue proves both write modes reject a scalar value
// before any write.
func TestPutRejectsNonObjectValue(t *testing.T) {
	tests := []struct {
		name string
		slug string
		mode query.WriteMode
	}{
		{"upsert", "upsert", query.Upsert},
		{"insert only", "insert_only", query.InsertOnly},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := openIntegration(t, "put_scalar_"+tt.slug)
			seedDocs(t, store, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			_, err := store.Put(ctx, []query.Record{
				{Key: "a", Value: "scalar"},
			}, tt.mode)

			require.ErrorContains(t, err, "is not a JSON object", "the value is rejected before any write")
			n, err := store.EstimateCount(ctx)
			require.NoError(t, err)
			require.Zero(t, n, "nothing was written")
		})
	}
}

// TestPutUpsertKeylessFirstMintsObjectID pins the keyless branch. A keyless
// record is inserted with a MongoDB-minted ObjectID (never replaced under an
// empty _id). The records after it in the batch are still written.
func TestPutUpsertKeylessFirstMintsObjectID(t *testing.T) {
	store := openIntegration(t, "put_keyless_first")
	seedDocs(t, store, nil)
	ctx := testContext(t)

	stat, err := store.Put(ctx, []query.Record{
		{Value: map[string]any{"n": 1}},
		{Key: "keyed", Value: map[string]any{"n": 2}},
	}, query.Upsert)
	require.NoError(t, err)
	require.Equal(t, 2, stat.Written)

	keys := map[string]any{}
	require.NoError(t, store.ScanBatches(ctx, func(batch map[string]any) error {
		maps.Copy(keys, batch)
		return nil
	}))
	require.Len(t, keys, 2, "the record after the keyless one was written too")
	require.Contains(t, keys, "keyed")
	delete(keys, "keyed")
	for k := range keys {
		_, err := bson.ObjectIDFromHex(k)
		require.NoError(t, err, "the keyless record got a minted ObjectID _id, not an empty one")
	}
}

// TestPutUpsertIsUnordered proves the bulk write is unordered: a document the
// server rejects does not stop the rest of the batch from being written.
func TestPutUpsertIsUnordered(t *testing.T) {
	store := openIntegration(t, "put_unordered")
	seedDocs(t, store, nil)
	ctx := testContext(t)

	_, err := store.db.Collection(store.collection).Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "u", Value: int32(1)}},
		Options: options.Index().SetUnique(true),
	})
	require.NoError(t, err)

	_, err = store.Put(ctx, []query.Record{{Key: "a", Value: map[string]any{"u": 1}}}, query.Upsert)
	require.NoError(t, err)

	// "dup" collides with "a" on the unique index. "c" is valid and must still
	// land.
	_, err = store.Put(ctx, []query.Record{
		{Key: "dup", Value: map[string]any{"u": 1}},
		{Key: "c", Value: map[string]any{"u": 2}},
	}, query.Upsert)
	require.Error(t, err, "the rejected document fails the batch")

	got, err := store.Get(ctx, []string{"c", "dup"})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"_id": "c", "u": 2}, got["c"], "an unordered write continues past the rejection")
	require.NotContains(t, got, "dup", "the rejected document was not written")
}

// TestDeleteChunksAccumulateCounts pins the per-chunk accounting: with more chunks
// than one, the deleted and missing counts must sum across them.
func TestDeleteChunksAccumulateCounts(t *testing.T) {
	store := openIntegration(t, "delete_chunks")
	seedDocs(t, store, nil)
	ctx := testContext(t)

	_, err := store.Put(ctx, []query.Record{
		{Key: "d1", Value: map[string]any{"n": 1}},
		{Key: "d2", Value: map[string]any{"n": 2}},
	}, query.Upsert)
	require.NoError(t, err)
	// One key per round trip, so the three keys below span three chunks: present,
	// absent, present.
	store.pageSize = 1

	stat, err := store.Delete(ctx, []string{"d1", "absent", "d2"})

	require.NoError(t, err)
	require.Equal(t, 2, stat.Deleted, "both chunks that deleted a document are counted")
	require.Equal(t, 1, stat.Missing, "the middle chunk's miss is counted")
}

// typedIDDocs holds one document for each _id type that a key can name besides a
// string: an integer, a date, and an ObjectID, plus a string.
func typedIDDocs(t *testing.T) []any {
	return []any{
		bson.M{"_id": bson.NewDateTimeFromTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)), "what": "date id"},
		bson.M{"_id": int32(5), "what": "int id"},
		bson.M{"_id": mustOID(t, "507f1f77bcf86cd799439012"), "what": "oid id"},
		bson.M{"_id": "plain", "what": "string id"},
	}
}

// idTypes returns the _id of every document of the store collection, sorted by key.
func idTypes(t *testing.T, store *Store) []any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cur, err := store.db.Collection(store.collection).Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"_id": 1}))
	require.NoError(t, err)
	var docs []bson.M
	require.NoError(t, cur.All(ctx, &docs))
	ids := make([]any, len(docs))
	for i, d := range docs {
		ids[i] = d["_id"]
	}
	sort.Slice(ids, func(i, j int) bool { return KeyOf(ids[i]) < KeyOf(ids[j]) })
	return ids
}

func TestGetReadsNonStringIDsIntegration(t *testing.T) {
	store := openIntegration(t, "key_typed_get")
	seedDocs(t, store, typedIDDocs(t))

	got, err := store.Get(testContext(t), []string{"5", "2026-12-01T10:00:00Z", "507f1f77bcf86cd799439012", "plain", "absent"})

	require.NoError(t, err)
	require.Len(t, got, 4)
	require.Equal(t, "int id", got["5"].(map[string]any)["what"])
	require.Equal(t, "date id", got["2026-12-01T10:00:00Z"].(map[string]any)["what"])
	require.Equal(t, "oid id", got["507f1f77bcf86cd799439012"].(map[string]any)["what"])
	require.Equal(t, "string id", got["plain"].(map[string]any)["what"])
}

// ambiguousDocs holds two documents that share the key "5".
func ambiguousDocs() []any {
	return []any{
		bson.M{"_id": "5", "what": "string id"},
		bson.M{"_id": int32(5), "what": "int id"},
	}
}

func TestGetRefusesAnAmbiguousKeyIntegration(t *testing.T) {
	store := openIntegration(t, "key_ambiguous_get")
	seedDocs(t, store, ambiguousDocs())

	_, err := store.Get(testContext(t), []string{"5"})

	require.ErrorIs(t, err, errAmbiguousKey)
	require.ErrorContains(t, err, `ambiguous key "5": matches 2 documents with _id types int and string`)
}

func TestDeleteRefusesAnAmbiguousKeyIntegration(t *testing.T) {
	store := openIntegration(t, "key_ambiguous_delete")
	seedDocs(t, store, append(ambiguousDocs(), bson.M{"_id": "other"}))

	_, err := store.Delete(testContext(t), []string{"other", "5"})

	require.ErrorIs(t, err, errAmbiguousKey)
	require.Len(t, idTypes(t, store), 3, "nothing was deleted")
}

func TestDeleteRefusesAnAmbiguousKeyInALaterChunkBeforeAnyDeleteIntegration(t *testing.T) {
	store := openIntegration(t, "key_ambiguous_delete_chunks")
	seedDocs(t, store, append(ambiguousDocs(), bson.M{"_id": "first"}))
	store.pageSize = 1

	_, err := store.Delete(testContext(t), []string{"first", "5"})

	require.ErrorIs(t, err, errAmbiguousKey)
	require.Len(t, idTypes(t, store), 3, "the first chunk was not deleted")
}

func TestDeleteFindsAnUpperCaseObjectIDKeyIntegration(t *testing.T) {
	store := openIntegration(t, "key_upper_hex_delete")
	oid, err := bson.ObjectIDFromHex("507f1f77bcf86cd799439011")
	require.NoError(t, err)
	seedDocs(t, store, []any{bson.M{"_id": oid}})

	stat, err := store.Delete(testContext(t), []string{"507F1F77BCF86CD799439011"})

	require.NoError(t, err)
	require.Equal(t, query.DeleteStat{Deleted: 1}, stat)
}

func TestInsertOnlyRefusesABadValueOfAnExistingKeyIntegration(t *testing.T) {
	store := openIntegration(t, "insert_only_bad_value")
	seedDocs(t, store, []any{bson.M{"_id": "a"}})

	_, err := store.Put(testContext(t), []query.Record{{Key: "a", Value: 42}}, query.InsertOnly)

	require.Error(t, err)
}

func TestPutRefusesAnAmbiguousKeyIntegration(t *testing.T) {
	modes := []struct {
		name string
		mode query.WriteMode
	}{{"upsert", query.Upsert}, {"insert only", query.InsertOnly}}
	for _, tt := range modes {
		t.Run(tt.name, func(t *testing.T) {
			store := openIntegration(t, "key_ambiguous_put_"+strings.ReplaceAll(tt.name, " ", "_"))
			seedDocs(t, store, ambiguousDocs())

			_, err := store.Put(testContext(t), []query.Record{
				{Key: "new", Value: map[string]any{"n": 1}},
				{Key: "5", Value: map[string]any{"n": 2}},
			}, tt.mode)

			require.ErrorIs(t, err, errAmbiguousKey)
			require.Len(t, idTypes(t, store), 2, "nothing was written")
		})
	}
}

func TestScanShowsBothDocumentsOfAnAmbiguousKeyIntegration(t *testing.T) {
	store := openIntegration(t, "key_ambiguous_scan")
	seedDocs(t, store, ambiguousDocs())

	var pages []map[string]any
	err := store.ScanBatches(testContext(t), func(batch map[string]any) error {
		pages = append(pages, batch)
		return nil
	})

	require.NoError(t, err)
	require.Len(t, pages, 2, "the second document of the key starts a new page")
	whats := []any{pages[0]["5"].(map[string]any)["what"], pages[1]["5"].(map[string]any)["what"]}
	require.ElementsMatch(t, []any{"string id", "int id"}, whats)
}

func TestUpsertOntoTheSameCollectionKeepsIDTypesIntegration(t *testing.T) {
	store := openIntegration(t, "key_typed_upsert")
	seedDocs(t, store, typedIDDocs(t))
	ctx := testContext(t)
	before := idTypes(t, store)

	var records []query.Record
	require.NoError(t, store.TypedScan(ctx, func(batch []query.Record) error {
		records = append(records, batch...)
		return nil
	}))
	stat, err := store.Put(ctx, records, query.Upsert)

	require.NoError(t, err)
	require.Equal(t, 0, stat.Written)
	require.Equal(t, 4, stat.Overwritten)
	require.Equal(t, before, idTypes(t, store), "no document was added and no _id changed type")
}

func TestInsertOnlySkipsAKeyUnderAnotherIDTypeIntegration(t *testing.T) {
	store := openIntegration(t, "key_typed_insertonly")
	seedDocs(t, store, typedIDDocs(t))
	ctx := testContext(t)
	before := idTypes(t, store)

	stat, err := store.Put(ctx, []query.Record{
		{Key: "5", Value: map[string]any{"what": "new"}},
		{Key: "2026-12-01T10:00:00Z", Value: map[string]any{"what": "new"}},
		{Key: "fresh", Value: map[string]any{"what": "new"}},
	}, query.InsertOnly)

	require.NoError(t, err)
	require.Equal(t, 1, stat.Written)
	require.Equal(t, 2, stat.Skipped)
	require.Len(t, idTypes(t, store), len(before)+1)
	got, err := store.Get(ctx, []string{"5"})
	require.NoError(t, err)
	require.Equal(t, "int id", got["5"].(map[string]any)["what"], "the existing document was not clobbered")
}

func TestDeleteReachesNonStringIDsIntegration(t *testing.T) {
	store := openIntegration(t, "key_typed_delete")
	seedDocs(t, store, typedIDDocs(t))

	stat, err := store.Delete(testContext(t), []string{"5", "2026-12-01T10:00:00Z", "absent"})

	require.NoError(t, err)
	require.Equal(t, 2, stat.Deleted)
	require.Equal(t, 1, stat.Missing)
	require.Len(t, idTypes(t, store), 2)
}

// testContext returns a context with a 30-second deadline for one test. The test
// cancels it when it ends.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestWholeDoubleIDReadsAndDeletesByItsKeyIntegration(t *testing.T) {
	store := openIntegration(t, "key_whole_double")
	seedDocs(t, store, []any{bson.M{"_id": 1000000.0, "what": "double id"}})

	got, err := store.Get(testContext(t), []string{"1000000"})
	require.NoError(t, err)
	require.Contains(t, got, "1000000")

	stat, err := store.Delete(testContext(t), []string{"1000000"})
	require.NoError(t, err)
	require.Equal(t, query.DeleteStat{Deleted: 1}, stat)
}
