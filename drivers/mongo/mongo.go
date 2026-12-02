package mongo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"

	"github.com/zsltg/iq/internal/numfmt"
	"github.com/zsltg/iq/internal/predicate"
	"github.com/zsltg/iq/internal/render"
)

// scanBatch is the default page size for ScanBatches: how many documents to
// accumulate before handing a page to the caller, bounding streaming memory.
const scanBatch = 100

// errNoCollection is returned when a collection-scoped operation runs without a
// collection selected. It is a sentinel so the CLI can surface a clear hint.
var errNoCollection = errors.New("mongodb: no collection selected; address it as handle.collection or set ?collection= in the source url")

// selectionCause replaces a server selection error with its cause. The message of
// that error contains the full topology description of the driver, which is
// driver internals. The cause is the last error of the first server that has
// one, for example a refused dial, followed by the error that stopped the
// selection, for example a deadline. If no server has an error, the cause is
// only the error that stopped the selection, and the message names the topology
// kind. Both causes stay in the chain for errors.Is. Other errors are returned
// unchanged.
func selectionCause(err error) error {
	sse, ok := errors.AsType[topology.ServerSelectionError](err)
	if !ok {
		return err
	}
	for _, s := range sse.Desc.Servers {
		if s.LastError == nil {
			continue
		}
		if sse.Wrapped == nil {
			return fmt.Errorf("no reachable server: %w", s.LastError)
		}
		return fmt.Errorf("no reachable server: %w (%w)", s.LastError, sse.Wrapped)
	}
	if sse.Wrapped == nil {
		return fmt.Errorf("no suitable server (topology %s)", sse.Desc.Kind)
	}
	return fmt.Errorf("no suitable server (topology %s): %w", sse.Desc.Kind, sse.Wrapped)
}

// Store adapts one MongoDB database to the query ports. The jq path is scoped to
// a single collection (the keyspace). The raw path runs database commands and
// needs no collection.
type Store struct {
	client     *mongo.Client
	db         *mongo.Database
	collection string
	pageSize   int
	decimal    numfmt.DecimalMode
}

// collectionParam is the URI query key that a mongodb:// source uses to carry
// its default collection, for example mongodb://host/db?collection=orders. It
// mirrors the ?format= of the file driver. That is a per-source option stored
// in the location string, so the CLI core stays free of any collection
// vocabulary.
const collectionParam = "collection"

// SplitCollection separates the ?collection= default of a mongodb:// URI from
// the connection URI. It returns the URI with the param removed, which is safe
// to hand the driver. The driver rejects unknown URI options. SplitCollection
// also returns the collection that the URI carried ("" when absent). A URI that
// does not parse is returned unchanged with no collection. The parse error then
// surfaces at connect time.
func SplitCollection(uri string) (clean, collection string) {
	u, err := url.Parse(uri)
	if err != nil {
		return uri, ""
	}
	q := u.Query()
	collection = q.Get(collectionParam)
	if collection == "" {
		return uri, ""
	}
	q.Del(collectionParam)
	u.RawQuery = q.Encode()
	return u.String(), collection
}

// CollectionFromURI returns the ?collection= default a mongodb:// URI carries, or
// "" if none. The CLI uses it to display and reason about a source's default
// collection without duplicating the query-string parsing.
func CollectionFromURI(uri string) string {
	_, c := SplitCollection(uri)
	return c
}

// Open connects to the MongoDB server named by a mongodb:// URI. A ping makes a
// bad URI or unreachable server fail fast. The database comes from the URI path.
// The collection (the jq keyspace, empty for raw-only use) is the address override
// if non-empty, else the URI's ?collection= default. If trace is non-nil, each
// query command is logged to it. Handshake and auth commands are omitted, so no
// credential is written. dec chooses how Decimal128 values are presented to the
// filter.
func Open(ctx context.Context, uri, address string, trace io.Writer, dec numfmt.DecimalMode) (*Store, error) {
	uri, def := SplitCollection(uri)
	collection := address
	if collection == "" {
		collection = def
	}
	dbName, err := databaseFromURI(uri)
	if err != nil {
		return nil, err
	}
	clientOpts := options.Client().ApplyURI(uri)
	if trace != nil {
		clientOpts.SetMonitor(newCommandMonitor(trace))
	}
	client, err := mongo.Connect(clientOpts)
	if err != nil {
		return nil, fmt.Errorf("connect mongodb: %w", selectionCause(err))
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(ctx)
		return nil, fmt.Errorf("connect mongodb: %w", selectionCause(err))
	}
	return &Store{
		client:     client,
		db:         client.Database(dbName),
		collection: collection,
		pageSize:   scanBatch,
		decimal:    dec,
	}, nil
}

// databaseFromURI extracts the database name from the path of a mongodb:// URI.
// A missing database is an error, because both the jq and raw paths run against
// a specific database.
func databaseFromURI(uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("parse mongodb uri: %w", err)
	}
	db := strings.Trim(u.Path, "/")
	if db == "" || strings.Contains(db, "/") {
		return "", fmt.Errorf("mongodb uri must name a database, e.g. mongodb://host:27017/mydb")
	}
	return db, nil
}

// Get fetches the documents whose _id matches one of keys and returns them keyed
// by _id string. See KeyOf and idValues for how a key maps to an _id. A key with
// no document is absent from the map. A key that matches two documents, for
// example the string "5" and the integer 5, is an errAmbiguousKey error. Empty
// keys short-circuit with no round-trip.
func (s *Store) Get(ctx context.Context, keys []string) (map[string]any, error) {
	if s.collection == "" {
		return nil, errNoCollection
	}
	out := make(map[string]any, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	filter := bson.M{"_id": bson.M{"$in": idValues(keys)}}
	cur, err := s.db.Collection(s.collection).Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("mongodb find: %w", selectionCause(err))
	}
	defer func() { _ = cur.Close(ctx) }()
	var ids []any
	for cur.Next(ctx) {
		var doc bson.M
		if err := cur.Decode(&doc); err != nil {
			return nil, fmt.Errorf("mongodb decode: %w", err)
		}
		key, val := Document(ctx, doc, s.decimal)
		out[key] = val
		ids = append(ids, doc["_id"])
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("mongodb cursor: %w", selectionCause(err))
	}
	// Two documents can share one key. The map keeps only one of them, so refuse.
	if _, err := resolveIDs(keys, ids); err != nil {
		return nil, err
	}
	return out, nil
}

// ScanBatches streams the whole collection, handing the caller each page of
// {_id: document} as the cursor yields it. A streaming caller keeps only one
// page in memory. It is bounded by ctx and stops at the first error from fn or
// the driver.
func (s *Store) ScanBatches(ctx context.Context, fn func(batch map[string]any) error) error {
	return s.scanWith(ctx, bson.M{}, fn)
}

// ScanFiltered translates pred to a native Mongo query with toFilter. See
// query.FilteredScanner. toFilter lists the predicates that push.
func (s *Store) ScanFiltered(ctx context.Context, pred predicate.Node, fn func(batch map[string]any) error) error {
	return s.scanWith(ctx, toFilter(pred, s.decimal), fn)
}

// scanWith runs a filtered cursor and pages the results, the shared body of
// ScanBatches and ScanFiltered.
func (s *Store) scanWith(ctx context.Context, filter bson.M, fn func(batch map[string]any) error) error {
	if s.collection == "" {
		return errNoCollection
	}
	opts := options.Find().SetBatchSize(int32(s.pageSize)) //nolint:gosec // G115: pageSize is the small compile-time scanBatch constant.
	cur, err := s.db.Collection(s.collection).Find(ctx, filter, opts)
	if err != nil {
		return fmt.Errorf("mongodb find: %w", selectionCause(err))
	}
	defer func() { _ = cur.Close(ctx) }()

	pg := &pager{size: s.pageSize, fn: fn, page: make(map[string]any, s.pageSize)}
	for cur.Next(ctx) {
		var doc bson.M
		if err := cur.Decode(&doc); err != nil {
			return fmt.Errorf("mongodb decode: %w", err)
		}
		key, val := Document(ctx, doc, s.decimal)
		if err := pg.add(key, val); err != nil {
			return err
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("mongodb cursor: %w", selectionCause(err))
	}
	return pg.flushRest()
}

// pager groups documents into pages of at most size and hands each full page to fn.
type pager struct {
	size int
	fn   func(batch map[string]any) error
	page map[string]any
}

// add puts one document in the page. A page is a map, so it holds one document
// for each key. A second document with the same key starts a new page, and the
// caller sees both. A page that reaches size goes to fn at once.
func (p *pager) add(key string, val any) error {
	if _, dup := p.page[key]; dup {
		if err := p.flush(); err != nil {
			return err
		}
	}
	p.page[key] = val
	if len(p.page) >= p.size {
		return p.flush()
	}
	return nil
}

// flush hands the page to fn and starts an empty page.
func (p *pager) flush() error {
	if err := p.fn(p.page); err != nil {
		return err
	}
	p.page = make(map[string]any, p.size)
	return nil
}

// flushRest hands the last partial page to fn. An empty page sends nothing.
func (p *pager) flushRest() error {
	if len(p.page) == 0 {
		return nil
	}
	return p.fn(p.page)
}

// EstimateCount returns a cheap, approximate count of the documents of the
// collection. It reads the count from the cached metadata of the server
// (estimatedDocumentCount). So a full scan can show a rough total without a
// second pass over the data. It is meaningful only for an unfiltered
// whole-collection scan, and the engine requests it only then. It can be stale
// under concurrent writes, so the caller treats it as a hint. A missing
// collection is the same error that the scan paths return.
func (s *Store) EstimateCount(ctx context.Context) (int64, error) {
	if s.collection == "" {
		return 0, errNoCollection
	}
	n, err := s.db.Collection(s.collection).EstimatedDocumentCount(ctx)
	if err != nil {
		return 0, fmt.Errorf("mongodb estimated count: %w", selectionCause(err))
	}
	return n, nil
}

// Query runs a raw database command. args must be a single JSON command document
// (for example `{"find":"books","filter":{...}}`). The driver decodes it
// order-preserving so the command name stays first. It runs the command with
// RunCommand and normalizes the reply.
func (s *Store) Query(ctx context.Context, args []string) (any, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("mongodb raw expects one JSON command document")
	}
	var cmd bson.D
	if err := bson.UnmarshalExtJSON([]byte(args[0]), false, &cmd); err != nil {
		return nil, fmt.Errorf("parse mongodb command: %w", err)
	}
	var res bson.M
	if err := s.db.RunCommand(ctx, cmd).Decode(&res); err != nil {
		return nil, fmt.Errorf("mongodb command: %w", selectionCause(err))
	}
	return s.normalizeReply(ctx, res), nil
}

// FormatRaw renders a raw command reply as indented JSON, the natural form for a
// document store, syntax-highlighted when colored is set.
func (s *Store) FormatRaw(v any, colored bool) string {
	out, err := render.JSON(v, colored)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return out
}

// Close disconnects the client.
func (s *Store) Close() error {
	return s.client.Disconnect(context.Background())
}
