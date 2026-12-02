package mongo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/zsltg/iq/internal/query"
)

var errTest = errors.New("page failed")

type ctxMarker struct{}

// sentCommand is one command that the driver sent, with the context that the
// operation ran under.
type sentCommand struct {
	name      string
	raw       bson.Raw
	hasMarker bool
}

// recorder watches the commands of a monitored Store. It reports whether the
// context of each command carries the ctxMarker value. It can also cancel a
// context when a find command succeeds, so the next round trip fails.
type recorder struct {
	mu            sync.Mutex
	sent          []sentCommand
	cancelOnFind  context.CancelFunc
	sawFindResult bool
}

func (r *recorder) started(ctx context.Context, e *event.CommandStartedEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, sentCommand{
		name:      e.CommandName,
		raw:       slices.Clone(e.Command),
		hasMarker: ctx.Value(ctxMarker{}) != nil,
	})
}

func (r *recorder) succeeded(_ context.Context, e *event.CommandSucceededEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e.CommandName == "find" && r.cancelOnFind != nil {
		r.sawFindResult = true
		r.cancelOnFind()
	}
}

// commands returns the commands sent so far, in order, except the handshake and
// ping noise that the driver sends by itself.
func (r *recorder) commands(name string) []sentCommand {
	return r.matching(func(c sentCommand) bool { return c.name == name })
}

// unmarked returns the names of the commands whose context lacks the marker.
func (r *recorder) unmarked() []string {
	var names []string
	for _, c := range r.matching(func(c sentCommand) bool { return !c.hasMarker }) {
		names = append(names, c.name)
	}
	return names
}

// matching returns the sent commands that keep accepts, in order.
func (r *recorder) matching(keep func(sentCommand) bool) []sentCommand {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []sentCommand
	for _, c := range r.sent {
		if keep(c) {
			out = append(out, c)
		}
	}
	return out
}

// monitored points the store at a second client whose commands the returned
// recorder sees. Each client is disconnected once. Seed the collection before the call.
func monitored(t *testing.T, store *Store) *recorder {
	t.Helper()
	rec := &recorder{}
	opts := options.Client().ApplyURI(testURI()).SetMonitor(&event.CommandMonitor{
		Started:   rec.started,
		Succeeded: rec.succeeded,
	})
	client, err := mongo.Connect(opts)
	require.NoError(t, err)
	// The store closes the new client. The cleanup here closes the one that it replaces.
	original := store.client
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, original.Disconnect(ctx))
	})
	store.client = client
	store.db = client.Database(store.db.Name())
	return rec
}

// opContext gives one integration operation a deadline.
func opContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 30*time.Second)
}

// manyDocs returns n string-keyed documents named k0..k(n-1). More than 101 of
// them need a getMore round trip, the size of the first batch.
func manyDocs(n int) ([]any, []string) {
	docs := make([]any, n)
	keys := make([]string, n)
	for i := range n {
		keys[i] = fmt.Sprintf("k%d", i)
		docs[i] = bson.M{"_id": keys[i], "n": i, "pad": "padding that the key lookup must not read"}
	}
	return docs, keys
}

func TestResolveKeysFindsOnlyTheNamedIDsAndProjectsThemIntegration(t *testing.T) {
	store := openIntegration(t, "resolve_command")
	seedDocs(t, store, []any{bson.M{"_id": "a", "n": 1}, bson.M{"_id": "other", "n": 2}})
	rec := monitored(t, store)

	ctx, cancel := opContext(t)
	defer cancel()

	got, err := resolveKeys(ctx, store.db.Collection(store.collection), []string{"a", "absent"})

	require.NoError(t, err)
	require.Equal(t, map[string]any{"a": "a"}, got)
	finds := rec.commands("find")
	require.Len(t, finds, 1)
	projection, err := finds[0].raw.LookupErr("projection")
	require.NoError(t, err)
	require.Equal(t, bson.M{"_id": int32(1)}, rawToM(t, projection))
	in, err := finds[0].raw.LookupErr("filter", "_id", "$in")
	require.NoError(t, err)
	values, err := in.Array().Values()
	require.NoError(t, err)
	require.Len(t, values, len(idValues([]string{"a", "absent"})), "the filter names the candidate ids")
}

func rawToM(t *testing.T, v bson.RawValue) bson.M {
	t.Helper()
	var m bson.M
	require.NoError(t, bson.Unmarshal(v.Document(), &m))
	return m
}

func TestWritesKeepTheContextOnEveryCommandIntegration(t *testing.T) {
	docs, keys := manyDocs(150)
	tests := []struct {
		name string
		run  func(ctx context.Context, s *Store) error
		want []string
	}{
		{"upsert", func(ctx context.Context, s *Store) error {
			_, err := s.Put(ctx, []query.Record{{Key: "k1", Value: map[string]any{"n": 1}}}, query.Upsert)
			return err
		}, []string{"find", "update"}},
		{"insert only", func(ctx context.Context, s *Store) error {
			_, err := s.Put(ctx, []query.Record{{Key: "new", Value: map[string]any{"n": 1}}}, query.InsertOnly)
			return err
		}, []string{"find", "insert"}},
		{"delete across a getMore", func(ctx context.Context, s *Store) error {
			s.pageSize = 500
			_, err := s.Delete(ctx, keys)
			return err
		}, []string{"find", "getMore", "delete"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := openIntegration(t, "ctx_"+tt.want[len(tt.want)-1])
			seedDocs(t, store, docs)
			rec := monitored(t, store)
			base, cancel := opContext(t)
			defer cancel()
			ctx := context.WithValue(base, ctxMarker{}, true)

			require.NoError(t, tt.run(ctx, store))

			for _, name := range tt.want {
				require.NotEmpty(t, rec.commands(name), "the call sent a %s command", name)
			}
			require.Empty(t, rec.unmarked(), "every command ran under the caller context")
		})
	}
}

// TestCancelledContextStopsEachRoundTripIntegration cancels the context as soon as
// the key lookup succeeds. The next round trip must fail, and the error must name
// the step.
func TestCancelledContextStopsEachRoundTripIntegration(t *testing.T) {
	docs, keys := manyDocs(150)
	tests := []struct {
		name    string
		keys    []string
		wantErr string
	}{
		{"cursor refill of the key lookup", keys, "mongodb cursor: "},
		{"delete of the found documents", keys[:3], "mongodb delete: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := openIntegration(t, "cancel_after_find")
			seedDocs(t, store, docs)
			rec := monitored(t, store)
			base, baseCancel := opContext(t)
			defer baseCancel()
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			rec.cancelOnFind = cancel
			store.pageSize = 500

			_, err := store.Delete(ctx, tt.keys)

			require.ErrorContains(t, err, tt.wantErr)
			require.ErrorIs(t, err, context.Canceled)
			require.True(t, rec.sawFindResult)
		})
	}
}

func TestDeleteOfOnlyMissingKeysSendsNoDeleteIntegration(t *testing.T) {
	store := openIntegration(t, "delete_missing_only")
	seedDocs(t, store, []any{bson.M{"_id": "a"}})
	rec := monitored(t, store)

	ctx, cancel := opContext(t)
	defer cancel()

	stat, err := store.Delete(ctx, []string{"x", "y"})

	require.NoError(t, err)
	require.Equal(t, query.DeleteStat{Deleted: 0, Missing: 2}, stat)
	require.Empty(t, rec.commands("delete"), "no id was found, so there is nothing to delete")
}

func TestInsertOnlyWritesAndCountsSkipsIntegration(t *testing.T) {
	tests := []struct {
		name        string
		batch       []query.Record
		wantStat    query.WriteStat
		wantInserts int
	}{
		{
			name:     "every record is a skip",
			batch:    []query.Record{{Key: "a", Value: map[string]any{"n": 1}}},
			wantStat: query.WriteStat{Skipped: 1},
		},
		{
			// The native record names a key that a normalized record of the same batch
			// found. Only a normalized record is skipped before the write.
			name: "a native record is still written",
			batch: []query.Record{
				{Key: "a", Value: map[string]any{"n": 1}},
				{Key: "a", Form: query.FormMongoEJSON, Value: map[string]any{"n": 2}},
			},
			wantStat:    query.WriteStat{Skipped: 2},
			wantInserts: 1,
		},
		{
			// The native record collides in the write. The new record beside it lands.
			name: "a collision in the write beside a new record",
			batch: []query.Record{
				{Key: "a", Form: query.FormMongoEJSON, Value: map[string]any{"n": 2}},
				{Key: "b", Value: map[string]any{"n": 3}},
			},
			wantStat:    query.WriteStat{Written: 1, Skipped: 1},
			wantInserts: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := openIntegration(t, "insert_skip_no_write")
			seedDocs(t, store, []any{bson.M{"_id": "a", "n": 0}})
			rec := monitored(t, store)

			ctx, cancel := opContext(t)
			defer cancel()

			stat, err := store.Put(ctx, tt.batch, query.InsertOnly)

			require.NoError(t, err)
			require.Equal(t, tt.wantStat, stat)
			require.Len(t, rec.commands("insert"), tt.wantInserts)
		})
	}
}

func TestScanStopsWhenThePageOfADuplicateKeyFailsIntegration(t *testing.T) {
	store := openIntegration(t, "scan_dup_flush_error")
	seedDocs(t, store, ambiguousDocs())
	calls := 0
	ctx, cancel := opContext(t)
	defer cancel()

	err := store.ScanBatches(ctx, func(map[string]any) error {
		calls++
		if calls == 1 {
			return errTest
		}
		return nil
	})

	require.ErrorIs(t, err, errTest)
	require.Equal(t, 1, calls, "the scan stops at the first failed page")
}

func TestKeyOfInt32AtTheEdgesOfTheTypeIsDecimal(t *testing.T) {
	tests := []struct {
		in   int32
		want string
	}{
		{2147483647, "2147483647"},
		{-2147483648, "-2147483648"},
		{10, "10"},
		{35, "35"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			require.Equal(t, tt.want, KeyOf(tt.in))
		})
	}
}
