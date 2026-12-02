package mongo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/zsltg/iq/internal/query"
)

// duplicateKeyCode is MongoDB's error code for a unique-index (including _id)
// collision, used to count InsertOnly skips without treating them as failures.
const duplicateKeyCode = 11000

// Put writes a batch of records into the collection, keyed by _id. A record is in
// normalized JSON or in canonical Extended JSON (query.FormMongoEJSON), which
// keeps every BSON type exactly. A record in any other form is refused. Upsert
// replaces an existing document and inserts a new one. InsertOnly inserts new
// documents and skips (counts) those whose _id already exists. A normalized
// record matches the existing document by key, whatever the type of its _id (see
// resolveKeys), so a write onto the same collection never makes a second document
// for a key. Every value is
// marshalled through bson and is never built as a string. A value that is not a
// JSON object is a returned error. So a scalar is never silently wrapped and a
// copy round-trips exactly.
func (s *Store) Put(ctx context.Context, batch []query.Record, mode query.WriteMode) (query.WriteStat, error) {
	if err := query.CheckForms("mongo", s.WritesForm(), batch); err != nil {
		return query.WriteStat{}, err
	}
	if s.collection == "" {
		return query.WriteStat{}, errNoCollection
	}
	if len(batch) == 0 {
		return query.WriteStat{}, nil
	}
	coll := s.db.Collection(s.collection)
	if mode == query.InsertOnly {
		return insertOnly(ctx, coll, batch)
	}
	return upsert(ctx, coll, batch)
}

// upsert replaces each record's document by _id, creating it when absent. The bulk
// result's matched count is the number overwritten, the upserted count the number
// newly inserted. A normalized record keeps the _id type of the document that
// it replaces.
func upsert(ctx context.Context, coll *mongo.Collection, batch []query.Record) (query.WriteStat, error) {
	existing, err := resolveKeys(ctx, coll, normalizedKeys(batch))
	if err != nil {
		return query.WriteStat{}, err
	}
	models := make([]mongo.WriteModel, len(batch))
	for i, r := range batch {
		doc, id, err := recordDocument(r, existing)
		if err != nil {
			return query.WriteStat{}, err
		}
		if r.Key == "" {
			// A keyless record has no identity to replace by, so it is always a fresh
			// insert with a minted _id (foreign JSON into MongoDB).
			models[i] = mongo.NewInsertOneModel().SetDocument(doc)
			continue
		}
		models[i] = mongo.NewReplaceOneModel().
			SetFilter(bson.M{"_id": id}).
			SetReplacement(doc).
			SetUpsert(true)
	}
	res, err := coll.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	if err != nil {
		return query.WriteStat{}, fmt.Errorf("mongodb bulk write: %w", selectionCause(err))
	}
	return query.WriteStat{
		Written:     int(res.UpsertedCount + res.InsertedCount),
		Overwritten: int(res.MatchedCount),
	}, nil
}

// insertOnly inserts new documents and counts duplicate-key collisions as skips.
// A normalized record whose key already has a document, of any _id type, is a
// skip too. The unordered insert continues past a collision. Any non-duplicate
// write error fails the batch.
func insertOnly(ctx context.Context, coll *mongo.Collection, batch []query.Record) (query.WriteStat, error) {
	existing, err := resolveKeys(ctx, coll, normalizedKeys(batch))
	if err != nil {
		return query.WriteStat{}, err
	}
	docs, skipped, err := insertDocs(batch, existing)
	if err != nil {
		return query.WriteStat{}, err
	}
	if len(docs) == 0 {
		return query.WriteStat{Skipped: skipped}, nil
	}
	res, err := coll.InsertMany(ctx, docs, options.InsertMany().SetOrdered(false))
	if err == nil {
		return query.WriteStat{Written: len(res.InsertedIDs), Skipped: skipped}, nil
	}
	collisions, err := countCollisions(err)
	if err != nil {
		return query.WriteStat{}, err
	}
	return query.WriteStat{Written: len(docs) - collisions, Skipped: skipped + collisions}, nil
}

// insertDocs builds the document of each record to insert. It also counts the
// records that it skips because their key already has a document.
func insertDocs(batch []query.Record, existing map[string]any) ([]any, int, error) {
	docs := make([]any, 0, len(batch))
	skipped := 0
	for _, r := range batch {
		// Build the document first, so a bad value is an error even when the key exists.
		doc, _, err := recordDocument(r, existing)
		if err != nil {
			return nil, 0, err
		}
		if _, found := existing[r.Key]; found && usesKey(r) {
			skipped++
			continue
		}
		docs = append(docs, doc)
	}
	return docs, skipped, nil
}

// countCollisions returns the number of duplicate-key write errors in the error
// of an unordered insert. Any other error is returned as a wrapped failure.
func countCollisions(err error) (int, error) {
	var bwe mongo.BulkWriteException
	if !errors.As(err, &bwe) {
		return 0, fmt.Errorf("mongodb insert: %w", selectionCause(err))
	}
	collisions := 0
	for _, we := range bwe.WriteErrors {
		if we.Code != duplicateKeyCode {
			return 0, fmt.Errorf("mongodb insert: %w", err)
		}
		collisions++
	}
	return collisions, nil
}

// usesKey reports whether the key of the record sets the _id of its document.
// That is true for a normalized record with a key. A native record keeps the
// typed _id of its value.
func usesKey(r query.Record) bool {
	return r.Form != query.FormMongoEJSON && r.Key != ""
}

// normalizedKeys lists the keys of the records that usesKey accepts.
func normalizedKeys(batch []query.Record) []string {
	keys := make([]string, 0, len(batch))
	for _, r := range batch {
		if usesKey(r) {
			keys = append(keys, r.Key)
		}
	}
	return keys
}

// resolveKeys finds the existing _id of each key in one query. It matches the
// candidate _id values of idValues, so a key can name a document with a string,
// ObjectID, integer, or date _id. A key with no document is absent from the
// result. A key with two or more documents is an errAmbiguousKey error, and the
// caller writes nothing. The query uses ctx and projects only the _id.
func resolveKeys(ctx context.Context, coll *mongo.Collection, keys []string) (map[string]any, error) {
	if len(keys) == 0 {
		return map[string]any{}, nil
	}
	opts := options.Find().SetProjection(bson.M{"_id": 1})
	cur, err := coll.Find(ctx, bson.M{"_id": bson.M{"$in": idValues(keys)}}, opts)
	if err != nil {
		return nil, fmt.Errorf("mongodb find: %w", selectionCause(err))
	}
	var docs []struct {
		ID any `bson:"_id"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("mongodb cursor: %w", selectionCause(err))
	}
	ids := make([]any, len(docs))
	for i, d := range docs {
		ids[i] = d.ID
	}
	return resolveIDs(keys, ids)
}

// recordDocument builds the BSON document of one record, and returns the _id that
// the document holds. The form of the record picks the reading of its value:
// normalized JSON, or Extended JSON. CheckForms has already refused any other
// form. An upsert matches on the returned _id, so a typed _id in a native record
// replaces the document that has the same typed _id and not a string one. A
// normalized record with a key takes the _id of existing[key], the document that
// already has the key, if there is one. Else it takes idValue(key).
func recordDocument(r query.Record, existing map[string]any) (doc any, id any, err error) {
	if r.Form == query.FormMongoEJSON {
		return nativeDocument(r)
	}
	if r.Key != "" {
		id = idValue(r.Key)
		if e, found := existing[r.Key]; found {
			id = e
		}
	}
	m, err := documentFor(r, id)
	if err != nil {
		return nil, nil, err
	}
	return m, m["_id"], nil
}

// documentFor builds the BSON document to write for a record, with _id set to id.
// So the record key, not the value, supplies the identity. A keyless record
// (foreign JSON with no key field) has a nil id and lets MongoDB mint the _id. The
// value must be a JSON object. A scalar is rejected and not wrapped as
// {value: ...}, so a successful Put round-trips exactly.
func documentFor(r query.Record, id any) (bson.M, error) {
	obj, ok := r.Value.(map[string]any)
	if !ok {
		return nil, query.NonObjectValueError("mongodb", r.Key)
	}
	// Identity comes from the record key, replacing any read _id.
	rest := maps.Clone(obj)
	delete(rest, "_id")
	doc, err := bsonWalk{key: r.Key}.object("", rest)
	if err != nil {
		return nil, err
	}
	if id != nil {
		doc["_id"] = id
	}
	return doc, nil
}

// maxDecimal128Digits is the number of significant digits that a Decimal128
// holds exactly. A longer coefficient would round.
const maxDecimal128Digits = 34

// bsonWalk converts the values of one record. It carries the record key, which
// every error names.
type bsonWalk struct{ key string }

// bsonPath names a value inside a record value, like "a.b[2]". The top level has
// an empty path.
type bsonPath string

// field is the path of the entry name in the object at p.
func (p bsonPath) field(name string) bsonPath {
	if p == "" {
		return bsonPath(name)
	}
	return p + "." + bsonPath(name)
}

// element is the path of the entry i in the array at p.
func (p bsonPath) element(i int) bsonPath {
	return p + "[" + bsonPath(strconv.Itoa(i)) + "]"
}

// label names the path in an error.
func (p bsonPath) label() string {
	if p == "" {
		return "the value"
	}
	return "field " + strconv.Quote(string(p))
}

// value converts the JSON-ready value at path into a BSON-encodable one. It
// recurses into objects and arrays. BSON cannot encode a big integer. So a big
// integer becomes an int64 if it fits, else a Decimal128 with the exact value.
// An integer that a Decimal128 cannot hold is an error.
func (w bsonWalk) value(path bsonPath, v any) (any, error) {
	switch t := v.(type) {
	case *big.Int:
		return w.integer(path, t)
	case map[string]any:
		return w.object(path, t)
	case []any:
		return w.array(path, t)
	default:
		return t, nil
	}
}

// object converts the entries of the object at path. It goes through the names in
// sorted order, so the same input always gives the same error.
func (w bsonWalk) object(path bsonPath, obj map[string]any) (bson.M, error) {
	out := make(bson.M, len(obj))
	for _, name := range slices.Sorted(maps.Keys(obj)) {
		e, err := w.value(path.field(name), obj[name])
		if err != nil {
			return nil, err
		}
		out[name] = e
	}
	return out, nil
}

// array converts the elements of the array at path in order.
func (w bsonWalk) array(path bsonPath, list []any) (bson.A, error) {
	out := make(bson.A, len(list))
	for i, e := range list {
		c, err := w.value(path.element(i), e)
		if err != nil {
			return nil, err
		}
		out[i] = c
	}
	return out, nil
}

// integer converts the big integer n at path. An int64 stays an int64. Any other
// integer becomes a Decimal128 with the same value, or an error when it has more
// than 34 significant digits or is larger than a Decimal128 holds.
func (w bsonWalk) integer(path bsonPath, n *big.Int) (any, error) {
	if n.IsInt64() {
		return n.Int64(), nil
	}
	text := n.String()
	digits := strings.TrimLeft(text, "-")
	coefficient := strings.TrimRight(digits, "0")
	zeros := len(digits) - len(coefficient)
	if len(coefficient) > maxDecimal128Digits {
		return nil, fmt.Errorf("mongodb: key %q: %s: integer %s (%d digits) has more digits than a Decimal128 holds (%d)",
			w.key, path.label(), shortDigits(digits), len(digits), maxDecimal128Digits)
	}
	if len(digits) > maxDecimal128Digits {
		// Keep the trailing zeros as an exponent: the coefficient is too short for them.
		text = text[:len(text)-zeros] + "E+" + strconv.Itoa(zeros)
	}
	// The parse accepts every value that a Decimal128 holds, up to
	// 9.999999999999999999999999999999999E+6144, and fails above that. Its error
	// quotes the whole input, which can hold thousands of digits, so it is not kept.
	d, err := bson.ParseDecimal128(text)
	if err != nil {
		return nil, fmt.Errorf("mongodb: key %q: %s: integer %s (%d digits) is too large for a Decimal128",
			w.key, path.label(), shortDigits(digits), len(digits))
	}
	return d, nil
}

// shortDigits shortens a digit string for an error: the first 10 digits, then
// "...". An integer in an error always has more than 10 digits.
func shortDigits(digits string) string {
	return digits[:10] + "..."
}

// idValue turns a string key into the _id to insert when no document has the key
// yet. It returns the ObjectID that the key encodes when the key is 24-character
// hex (restoring the identity of an ObjectID-keyed collection). Otherwise it
// returns the string itself. Compare resolveKeys, which finds the _id of an
// existing document.
func idValue(key string) any {
	if oid, err := bson.ObjectIDFromHex(key); err == nil {
		return oid
	}
	return key
}

// Clear empties the collection, keeping it and its indexes (the `iq data clear`
// semantics for a document store).
func (s *Store) Clear(ctx context.Context) error {
	if s.collection == "" {
		return errNoCollection
	}
	if _, err := s.db.Collection(s.collection).DeleteMany(ctx, bson.M{}); err != nil {
		return fmt.Errorf("mongodb delete: %w", selectionCause(err))
	}
	return nil
}

// Drop removes the collection entirely: documents and indexes (the `iq data
// drop` semantics). The Store implements Dropper because a MongoDB collection is
// a removable container, unlike a Redis DB index.
func (s *Store) Drop(ctx context.Context) error {
	if s.collection == "" {
		return errNoCollection
	}
	if err := s.db.Collection(s.collection).Drop(ctx); err != nil {
		return fmt.Errorf("mongodb drop: %w", selectionCause(err))
	}
	return nil
}

// Delete removes the named keys. Each chunk of pageSize keys first finds the
// existing _id of each key with resolveKeys, so a key reaches a document with an
// integer or date _id too. Every chunk is resolved before the first delete. So a
// key with two documents is an errAmbiguousKey error, and the call deletes
// nothing, even in a later chunk. Then deleteMany({_id: {$in: ids}}) removes the
// found documents of each chunk. A key with no document counts as Missing. The
// caller dedupes the keys, so the count maps one-to-one. The ids ride as a bound
// bson value and are never concatenated.
func (s *Store) Delete(ctx context.Context, keys []string) (query.DeleteStat, error) {
	if s.collection == "" {
		return query.DeleteStat{}, errNoCollection
	}
	coll := s.db.Collection(s.collection)
	plans, err := planDeletes(ctx, coll, keys, s.pageSize)
	if err != nil {
		return query.DeleteStat{}, err
	}
	return runDeletes(ctx, coll, plans)
}

// planDeletes resolves every chunk of keys, so no delete starts before all
// the chunks are known to be unambiguous.
func planDeletes(ctx context.Context, coll *mongo.Collection, keys []string, size int) ([]deletePlan, error) {
	var plans []deletePlan
	for chunk := range slices.Chunk(keys, size) {
		plan, err := planDelete(ctx, coll, chunk)
		if err != nil {
			return nil, err
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

// runDeletes runs the plans in order and sums their counts.
func runDeletes(ctx context.Context, coll *mongo.Collection, plans []deletePlan) (query.DeleteStat, error) {
	var stat query.DeleteStat
	for _, plan := range plans {
		if err := plan.run(ctx, coll, &stat); err != nil {
			return query.DeleteStat{}, err
		}
	}
	return stat, nil
}

// deletePlan is the resolved delete of one chunk of keys: the _id of each found
// document, and the number of keys in the chunk.
type deletePlan struct {
	ids  bson.A
	keys int
}

// planDelete resolves the keys of one chunk to the _id values to delete.
func planDelete(ctx context.Context, coll *mongo.Collection, chunk []string) (deletePlan, error) {
	existing, err := resolveKeys(ctx, coll, chunk)
	if err != nil {
		return deletePlan{}, err
	}
	ids := make(bson.A, 0, len(existing))
	for _, k := range chunk {
		if id, found := existing[k]; found {
			ids = append(ids, id)
		}
	}
	return deletePlan{ids: ids, keys: len(chunk)}, nil
}

// run deletes the documents of the plan and adds the counts to stat. A plan with
// no found document sends no command.
func (p deletePlan) run(ctx context.Context, coll *mongo.Collection, stat *query.DeleteStat) error {
	if len(p.ids) > 0 {
		res, err := coll.DeleteMany(ctx, bson.M{"_id": bson.M{"$in": p.ids}})
		if err != nil {
			return fmt.Errorf("mongodb delete: %w", selectionCause(err))
		}
		stat.Deleted += int(res.DeletedCount)
		stat.Missing -= int(res.DeletedCount)
	}
	stat.Missing += p.keys
	return nil
}

// TypedScan streams the whole collection as typed records, reusing the
// ScanBatches cursor. Every item is a document, so the type tag is "document".
// The key is the _id string and the value is the normalized document.
func (s *Store) TypedScan(ctx context.Context, fn func(batch []query.Record) error) error {
	return s.ScanBatches(ctx, func(batch map[string]any) error {
		recs := make([]query.Record, 0, len(batch))
		for k, v := range batch {
			recs = append(recs, query.Record{Key: k, Type: "document", Value: v})
		}
		return fn(recs)
	})
}
