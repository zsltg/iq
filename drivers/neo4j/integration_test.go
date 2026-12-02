package neo4j

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
	"github.com/stretchr/testify/require"

	"github.com/zsltg/iq/internal/numfmt"
	"github.com/zsltg/iq/internal/predicate"
	"github.com/zsltg/iq/internal/query"
)

// integrationOrSkip skips a test under -short (no container) and returns a bounded
// context for the round-trips.
func integrationOrSkip(t *testing.T) context.Context {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping neo4j integration test in -short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// openStore opens a label/key-scoped store for a test, closing it on cleanup.
func openStore(t *testing.T, ctx context.Context, label, key string) *Store {
	t.Helper()
	u := testURL() + "?label=" + label
	if key != "" {
		u += "&key=" + key
	}
	st, err := Open(ctx, u, "", nil, numfmt.DecimalAuto)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// exec runs a setup/teardown Cypher statement through the raw path.
func exec(t *testing.T, ctx context.Context, st *Store, cypher string) {
	t.Helper()
	_, err := st.Query(ctx, []string{cypher})
	require.NoError(t, err)
}

func TestIntegrationGetScanCountFilter(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itBook_id IF NOT EXISTS FOR (b:ItBook) REQUIRE b.id IS UNIQUE")
	exec(t, ctx, admin, "MATCH (b:ItBook) DETACH DELETE b")
	exec(t, ctx, admin, `CREATE (:ItBook {id:'1', title:'Go', year:2015}),
		(:ItBook {id:'2', title:'DDIA', year:2017}),
		(:ItBook {id:'3', title:'APoSD', year:2018})`)

	st := openStore(t, ctx, "ItBook", "id")

	t.Run("get by key", func(t *testing.T) {
		got, err := st.Get(ctx, []string{"1", "3", "missing"})
		require.NoError(t, err)
		require.NotNil(t, got["1"])
		require.Equal(t, "Go", got["1"].(map[string]any)["title"])
		require.Equal(t, 2018, got["3"].(map[string]any)["year"])
		require.NotContains(t, got, "missing", "a key with no node is absent from the map")
	})

	t.Run("scan all", func(t *testing.T) {
		seen := map[string]any{}
		require.NoError(t, st.ScanBatches(ctx, func(p map[string]any) error {
			maps.Copy(seen, p)
			return nil
		}))
		require.Len(t, seen, 3)
		require.Contains(t, seen, "2")
	})

	t.Run("estimate count", func(t *testing.T) {
		c, err := st.EstimateCount(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(3), c)
	})

	t.Run("filtered scan pushes equality", func(t *testing.T) {
		seen := map[string]any{}
		require.NoError(t, st.ScanFiltered(ctx, predicate.Eq{Path: []string{"title"}, Value: "DDIA"}, func(p map[string]any) error {
			maps.Copy(seen, p)
			return nil
		}))
		require.Contains(t, seen, "2")
		require.NotContains(t, seen, "1")
	})

	t.Run("filtered scan falls back for a range", func(t *testing.T) {
		seen := map[string]any{}
		require.NoError(t, st.ScanFiltered(ctx, predicate.Cmp{Path: []string{"year"}, Op: predicate.Gt, Value: 2016.0}, func(p map[string]any) error {
			maps.Copy(seen, p)
			return nil
		}))
		// The range does not push, so the full label is scanned (correct superset).
		require.Len(t, seen, 3)
	})
}

func TestIntegrationScanPaging(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itPage_id IF NOT EXISTS FOR (p:ItPage) REQUIRE p.id IS UNIQUE")
	exec(t, ctx, admin, "MATCH (p:ItPage) DETACH DELETE p")
	// The scan makes exactly two scanBatch (100) pages. This pins the paging
	// arithmetic (skip += n, n < scanBatch). The total is an exact multiple, so
	// the final zero-row query must not emit an empty page. The page count is
	// exactly 2, not 3.
	exec(t, ctx, admin, "UNWIND range(1, 200) AS i CREATE (:ItPage {id: toString(i)})")

	st := openStore(t, ctx, "ItPage", "id")

	seen := map[string]any{}
	pages := 0
	require.NoError(t, st.ScanBatches(ctx, func(p map[string]any) error {
		pages++
		maps.Copy(seen, p)
		return nil
	}))
	require.Len(t, seen, 200)
	require.Equal(t, 2, pages, "200 nodes should stream in exactly two pages of 100, no trailing empty page")

	c, err := st.EstimateCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(200), c)
}

func TestIntegrationGetByElementID(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (n:ItEid) DETACH DELETE n")
	exec(t, ctx, admin, "CREATE (:ItEid {name:'solo'})")

	st := openStore(t, ctx, "ItEid", "") // no key -> elementId
	var eid string
	require.NoError(t, st.ScanBatches(ctx, func(p map[string]any) error {
		for k := range p {
			eid = k
		}
		return nil
	}))
	require.NotEmpty(t, eid)

	got, err := st.Get(ctx, []string{eid})
	require.NoError(t, err)
	require.NotNil(t, got[eid])
	require.Equal(t, "solo", got[eid].(map[string]any)["name"])
}

func TestIntegrationWriteRoundTrip(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itAuthor_id IF NOT EXISTS FOR (a:ItAuthor) REQUIRE a.id IS UNIQUE")
	exec(t, ctx, admin, "MATCH (a:ItAuthor) DETACH DELETE a")

	st := openStore(t, ctx, "ItAuthor", "id")

	stat, err := st.Put(ctx, []query.Record{
		{Key: "1", Value: map[string]any{"id": "1", "name": "Ada"}},
		{Key: "2", Value: map[string]any{"id": "2", "name": "Grace"}},
	}, query.Upsert)
	require.NoError(t, err)
	require.Equal(t, 2, stat.Written)
	require.Equal(t, 0, stat.Overwritten)

	// A mixed Upsert batch: one existing key (1) and one new (3). created=1, so
	// Written=1 and Overwritten = len-created = 1. A mutant using len+created (=3)
	// does not match.
	stat, err = st.Put(ctx, []query.Record{
		{Key: "1", Value: map[string]any{"id": "1", "name": "Ada L."}},
		{Key: "3", Value: map[string]any{"id": "3", "name": "Edsger"}},
	}, query.Upsert)
	require.NoError(t, err)
	require.Equal(t, 1, stat.Written)
	require.Equal(t, 1, stat.Overwritten)

	// The Upsert overwrote node 1's name.
	got, err := st.Get(ctx, []string{"1"})
	require.NoError(t, err)
	require.Equal(t, "Ada L.", got["1"].(map[string]any)["name"])

	// TypedScan reads them back tagged "node".
	var recs []query.Record
	require.NoError(t, st.TypedScan(ctx, func(batch []query.Record) error {
		recs = append(recs, batch...)
		return nil
	}))
	require.Len(t, recs, 3)
	for _, r := range recs {
		require.Equal(t, "node", r.Type)
	}

	// A mixed InsertOnly batch: one existing (1) and one new (4). created=1, so
	// Written=1 and Skipped = len-created = 1. The existing node is not changed.
	stat, err = st.Put(ctx, []query.Record{
		{Key: "1", Value: map[string]any{"id": "1", "name": "should-not-apply"}},
		{Key: "4", Value: map[string]any{"id": "4", "name": "Barbara"}},
	}, query.InsertOnly)
	require.NoError(t, err)
	require.Equal(t, 1, stat.Written)
	require.Equal(t, 1, stat.Skipped)
	got, err = st.Get(ctx, []string{"1"})
	require.NoError(t, err)
	require.Equal(t, "Ada L.", got["1"].(map[string]any)["name"], "InsertOnly must not overwrite an existing node")

	// A raw statement error is surfaced, not swallowed.
	_, err = st.Query(ctx, []string{"THIS IS NOT CYPHER @@@"})
	require.Error(t, err)

	require.NoError(t, st.Clear(ctx))
	c, err := st.EstimateCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), c)
}

func TestDeleteIntegration(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itDelete_id IF NOT EXISTS FOR (d:ItDelete) REQUIRE d.id IS UNIQUE")
	exec(t, ctx, admin, "MATCH (d:ItDelete) DETACH DELETE d")

	st := openStore(t, ctx, "ItDelete", "id")

	stat, err := st.Put(ctx, []query.Record{
		{Key: "1", Value: map[string]any{"id": "1", "name": "Ada"}},
		{Key: "2", Value: map[string]any{"id": "2", "name": "Grace"}},
		{Key: "3", Value: map[string]any{"id": "3", "name": "Edsger"}},
	}, query.Upsert)
	require.NoError(t, err)
	require.Equal(t, 3, stat.Written)

	// Delete a mix of existing (1, 3) and absent (missing) keys. Deleted counts the
	// distinct matched keys (2). Missing counts the rest (1). The two always sum to
	// the request size, so a mutant swapping either breaks the exact assertions.
	del, err := st.Delete(ctx, []string{"1", "3", "missing"})
	require.NoError(t, err)
	require.Equal(t, 2, del.Deleted)
	require.Equal(t, 1, del.Missing)
	require.Equal(t, len([]string{"1", "3", "missing"}), del.Deleted+del.Missing)

	// The deleted nodes are gone. The untouched node survives.
	got, err := st.Get(ctx, []string{"1", "2", "3"})
	require.NoError(t, err)
	require.Nil(t, got["1"])
	require.Nil(t, got["3"])
	require.NotNil(t, got["2"])
	require.Equal(t, "Grace", got["2"].(map[string]any)["name"])

	// Re-deleting the same keys is idempotent: everything is now Missing, no error.
	del, err = st.Delete(ctx, []string{"1", "3"})
	require.NoError(t, err)
	require.Equal(t, 0, del.Deleted)
	require.Equal(t, 2, del.Missing)
}

// TestDeleteIntegrationKeyless deletes by elementId on a label with no ?key=, the
// path that matches and reports by elementId rather than a property.
func TestDeleteIntegrationKeyless(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (d:ItDeleteEid) DETACH DELETE d")
	exec(t, ctx, admin, "CREATE (:ItDeleteEid {name:'a'}), (:ItDeleteEid {name:'b'})")

	st := openStore(t, ctx, "ItDeleteEid", "") // keyless: matched and deleted by elementId

	// A keyless store keys each node by its elementId. Collect both via a scan.
	var eids []string
	require.NoError(t, st.ScanBatches(ctx, func(p map[string]any) error {
		for k := range p {
			eids = append(eids, k)
		}
		return nil
	}))
	require.Len(t, eids, 2)

	// Delete one real elementId plus one that never existed: Deleted 1, Missing 1.
	del, err := st.Delete(ctx, []string{eids[0], "no-such-element-id"})
	require.NoError(t, err)
	require.Equal(t, 1, del.Deleted)
	require.Equal(t, 1, del.Missing)

	// The named node is gone. The other survives.
	got, err := st.Get(ctx, []string{eids[0], eids[1]})
	require.NoError(t, err)
	require.Nil(t, got[eids[0]])
	require.NotNil(t, got[eids[1]])
}

func TestDeleteRefusesNonUniqueKey(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	// A label with no uniqueness constraint carrying two nodes that share the ?key=
	// property value: Delete must resolve the key to more than one node and refuse,
	// rather than over-delete both, exactly as the bounded Get lookup does.
	exec(t, ctx, admin, "MATCH (n:ItDelDup) DETACH DELETE n")
	exec(t, ctx, admin, "CREATE (:ItDelDup {id:'dup', v:1}), (:ItDelDup {id:'dup', v:2})")

	st := openStore(t, ctx, "ItDelDup", "id")
	_, err := st.Delete(ctx, []string{"dup"})
	require.ErrorContains(t, err, "matches more than one")

	// The refusal left both nodes in place.
	c, err := st.EstimateCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), c)
}

func TestIntegrationClearPagesLargeLabel(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (n:ItBig) DETACH DELETE n")
	// More than scanBatch (100) nodes, so Clear must loop over more than one
	// delete batch. A mutant that stops after the first batch leaves nodes behind.
	exec(t, ctx, admin, "UNWIND range(1, 150) AS i CREATE (:ItBig {n: i})")

	st := openStore(t, ctx, "ItBig", "")
	require.NoError(t, st.Clear(ctx))
	c, err := st.EstimateCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), c)
}

// openRelStore opens a relationship-type source (?rel=TYPE) for a test.
func openRelStore(t *testing.T, ctx context.Context, relType, key string) *Store {
	t.Helper()
	u := testURL() + "?rel=" + relType
	if key != "" {
		u += "&key=" + key
	}
	st, err := Open(ctx, u, "", nil, numfmt.DecimalAuto)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestIntegrationRelationships(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (n:ItRelNode) DETACH DELETE n")
	exec(t, ctx, admin, `CREATE (a:ItRelNode {id:'a'}), (b:ItRelNode {id:'b'}), (c:ItRelNode {id:'c'}),
		(a)-[:IT_KNOWS {since: 2019}]->(b),
		(a)-[:IT_KNOWS {since: 2021}]->(c)`)

	st := openRelStore(t, ctx, "IT_KNOWS", "")

	t.Run("scan yields the relationship envelope", func(t *testing.T) {
		seen := map[string]any{}
		require.NoError(t, st.ScanBatches(ctx, func(p map[string]any) error {
			maps.Copy(seen, p)
			return nil
		}))
		require.Len(t, seen, 2)
		for _, v := range seen {
			rel := v.(map[string]any)
			require.Equal(t, "IT_KNOWS", rel["_type"])
			require.NotEmpty(t, rel["_start"])
			require.NotEmpty(t, rel["_end"])
			require.Contains(t, rel, "since")
		}
	})

	t.Run("count", func(t *testing.T) {
		c, err := st.EstimateCount(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(2), c)
	})

	t.Run("filtered scan pushes a property equality on r", func(t *testing.T) {
		seen := 0
		require.NoError(t, st.ScanFiltered(ctx, predicate.Eq{Path: []string{"since"}, Value: 2019.0}, func(p map[string]any) error {
			seen += len(p)
			return nil
		}))
		require.Equal(t, 1, seen)
	})

	t.Run("get by elementId and typed scan", func(t *testing.T) {
		var eid string
		var recs []query.Record
		require.NoError(t, st.TypedScan(ctx, func(batch []query.Record) error {
			recs = append(recs, batch...)
			return nil
		}))
		require.Len(t, recs, 2)
		for _, r := range recs {
			require.Equal(t, "relationship", r.Type)
			eid = r.Key
		}
		got, err := st.Get(ctx, []string{eid})
		require.NoError(t, err)
		require.Equal(t, "IT_KNOWS", got[eid].(map[string]any)["_type"])
	})

	t.Run("colon-marker address resolves the same relationship type", func(t *testing.T) {
		marked, err := Open(ctx, testURL(), ":IT_KNOWS", nil, numfmt.DecimalAuto)
		require.NoError(t, err)
		t.Cleanup(func() { _ = marked.Close() })
		c, err := marked.EstimateCount(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(2), c)
	})
}

func TestIntegrationInspect(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itIns_id IF NOT EXISTS FOR (p:ItInspect) REQUIRE p.id IS UNIQUE")
	exec(t, ctx, admin, "MATCH (p:ItInspect) DETACH DELETE p")
	exec(t, ctx, admin, "CREATE (a:ItInspect {id:'1'})-[:IT_LINKS]->(b:ItInspect {id:'2'})")

	st := openStore(t, ctx, "ItInspect", "id")

	server, err := st.InspectServer(ctx)
	require.NoError(t, err)
	rows, ok := server.([]any)
	require.True(t, ok)
	require.NotEmpty(t, rows)
	// Each row keeps the columns the statement yields, not an empty map.
	first, ok := rows[0].(map[string]any)
	require.True(t, ok)
	require.Contains(t, first, "name")
	require.Contains(t, first, "versions")
	require.Contains(t, first, "edition")

	dbs, err := st.InspectDatabases(ctx)
	require.NoError(t, err)
	require.Contains(t, dbs, "neo4j")

	labels, err := st.InspectLabels(ctx)
	require.NoError(t, err)
	require.Contains(t, labels, "ItInspect")

	reltypes, err := st.InspectRelationshipTypes(ctx)
	require.NoError(t, err)
	require.Contains(t, reltypes, "IT_LINKS")

	constraints, err := st.InspectConstraints(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, constraints)
}

func TestIntegrationKeyIntegrity(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")

	t.Run("write refused without a uniqueness constraint", func(t *testing.T) {
		exec(t, ctx, admin, "MATCH (n:ItNoConstraint) DETACH DELETE n")
		st := openStore(t, ctx, "ItNoConstraint", "id")
		_, err := st.Put(ctx, []query.Record{{Key: "1", Value: map[string]any{"id": "1"}}}, query.Upsert)
		require.ErrorContains(t, err, "no uniqueness constraint")
	})

	t.Run("ambiguous bounded lookup errors", func(t *testing.T) {
		exec(t, ctx, admin, "MATCH (n:ItDup) DETACH DELETE n")
		exec(t, ctx, admin, "CREATE (:ItDup {id:'dup', v:1}), (:ItDup {id:'dup', v:2})")
		st := openStore(t, ctx, "ItDup", "id")
		_, err := st.Get(ctx, []string{"dup"})
		require.ErrorContains(t, err, "matches more than one node")
	})

	t.Run("keyless node falls back to elementId on scan", func(t *testing.T) {
		exec(t, ctx, admin, "MATCH (n:ItKeyless) DETACH DELETE n")
		exec(t, ctx, admin, "CREATE (:ItKeyless {id:'has-key'}), (:ItKeyless {name:'no-key'})")
		st := openStore(t, ctx, "ItKeyless", "id")
		seen := map[string]any{}
		require.NoError(t, st.ScanBatches(ctx, func(p map[string]any) error {
			maps.Copy(seen, p)
			return nil
		}))
		require.Len(t, seen, 2)
		require.Contains(t, seen, "has-key")
		// The keyless node is keyed by its elementId, which contains ':'.
		var fellBack bool
		for k := range seen {
			if k != "has-key" {
				fellBack = strings.Contains(k, ":")
			}
		}
		require.True(t, fellBack, "keyless node should be keyed by its elementId")
	})
}

// TestIntegrationOpenReadsTheNamedDatabase pins which database a source addresses. A
// keyed source reads its constraint metadata at Open, so a database the deployment
// does not host fails Open. If a store ignored ?database=, it reads the default
// database and opens without a word.
func TestIntegrationOpenReadsTheNamedDatabase(t *testing.T) {
	ctx := integrationOrSkip(t)
	st, err := Open(ctx, testURL()+"?database=it_no_such_db&label=ItGhost&key=id", "", nil, numfmt.DecimalAuto)
	require.ErrorContains(t, err, "it_no_such_db")
	require.Nil(t, st)
}

// TestIntegrationOpenAppliesTheDecimalMode pins that Open keeps the decimal mode the
// caller chose: in string mode a fractional property comes back as its exact text.
func TestIntegrationOpenAppliesTheDecimalMode(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (n:ItDecimal) DETACH DELETE n")
	exec(t, ctx, admin, "CREATE (:ItDecimal {id:'1', ratio: 3.5})")

	st, err := Open(ctx, testURL()+"?label=ItDecimal&key=id", "", nil, numfmt.DecimalString)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	got, err := st.Get(ctx, []string{"1"})
	require.NoError(t, err)
	require.Equal(t, "3.5", got["1"].(map[string]any)["ratio"])
}

// TestIntegrationScanEndsOnAShortPage pins the keyset loop's exit and the trace
// writer Open keeps. 99 nodes are one short page. The scan runs exactly one
// statement and spends no round trip on an empty page after it.
func TestIntegrationScanEndsOnAShortPage(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (n:ItShort) DETACH DELETE n")
	exec(t, ctx, admin, "UNWIND range(1, 99) AS i CREATE (:ItShort {n: i})")

	var trace bytes.Buffer
	st, err := Open(ctx, testURL()+"?label=ItShort", "", &trace, numfmt.DecimalAuto)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	seen := 0
	require.NoError(t, st.ScanBatches(ctx, func(p map[string]any) error {
		seen += len(p)
		return nil
	}))
	require.Equal(t, 99, seen)
	require.Equal(t, 1, strings.Count(trace.String(), "cypher:"), "a short page ends the scan, so the trace holds one scan statement")
}

// TestIntegrationReadSessionRefusesAWrite pins the access mode the read paths ask
// for. The server rejects a write on a read session, so no read path can change
// data.
func TestIntegrationReadSessionRefusesAWrite(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (n:ItReadOnly) DETACH DELETE n")

	st := openStore(t, ctx, "ItReadOnly", "")
	sess := st.session(ctx, neo4j.AccessModeRead)
	defer func() { _ = sess.Close(ctx) }()

	_, err := st.run(ctx, sess, "CREATE (:ItReadOnly)", nil)
	require.ErrorContains(t, err, "read access mode")

	c, err := st.EstimateCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), c, "the refused write left the label empty")
}

// TestIntegrationRunErrorKeepsTheDriverError pins that a failed statement wraps the
// driver's error, so a caller can still read its Neo4j code.
func TestIntegrationRunErrorKeepsTheDriverError(t *testing.T) {
	ctx := integrationOrSkip(t)
	st := openStore(t, ctx, "", "")
	_, err := st.Query(ctx, []string{"THIS IS NOT CYPHER @@@"})
	var dbErr *neo4j.Neo4jError
	require.ErrorAs(t, err, &dbErr, "the run failure must wrap the driver error")
	require.Contains(t, dbErr.Code, "Statement")
}

// TestIntegrationQueryBindsTheParameterArgument pins that the second exec argument is
// the JSON parameters object and that its values reach the statement.
func TestIntegrationQueryBindsTheParameterArgument(t *testing.T) {
	ctx := integrationOrSkip(t)
	st := openStore(t, ctx, "", "")
	rows, err := st.Query(ctx, []string{"RETURN $word AS word", `{"word": "bound"}`})
	require.NoError(t, err)
	require.Equal(t, []any{map[string]any{"word": "bound"}}, rows)
}

// TestIntegrationScanReportsAStreamingFailure pins that a failure the server raises
// while a page streams stops the scan with an error. The key property here is a list,
// which Cypher cannot render as a string, so the page fails part way through.
func TestIntegrationScanReportsAStreamingFailure(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (n:ItBadKey) DETACH DELETE n")
	exec(t, ctx, admin, "CREATE (:ItBadKey {id: ['a','b']})")

	st := openStore(t, ctx, "ItBadKey", "id")
	err := st.ScanBatches(ctx, func(map[string]any) error { return nil })
	require.ErrorContains(t, err, "neo4j scan")
	var dbErr *neo4j.Neo4jError
	require.ErrorAs(t, err, &dbErr, "the scan failure keeps the driver error it wraps")
}

// TestIntegrationScanStopsOnACallbackError pins that the scan returns the caller's
// error and reads no further page.
func TestIntegrationScanStopsOnACallbackError(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "MATCH (n:ItStop) DETACH DELETE n")
	exec(t, ctx, admin, "CREATE (:ItStop {id:'1'}), (:ItStop {id:'2'})")

	st := openStore(t, ctx, "ItStop", "id")
	stop := errors.New("stop the scan")
	pages := 0
	err := st.ScanBatches(ctx, func(map[string]any) error {
		pages++
		return stop
	})
	require.ErrorIs(t, err, stop)
	require.Equal(t, 1, pages)
}

// TestIntegrationCloseReleasesTheDriver pins that Close closes the driver. The
// store cannot run another statement after it.
func TestIntegrationCloseReleasesTheDriver(t *testing.T) {
	ctx := integrationOrSkip(t)
	st, err := Open(ctx, testURL(), "", nil, numfmt.DecimalAuto)
	require.NoError(t, err)
	require.NoError(t, st.Close())

	_, err = st.Query(ctx, []string{"RETURN 1 AS one"})
	require.Error(t, err, "a closed store must not run another statement")
}

// TestIntegrationConstraintMustCoverTheKeyProperty pins which constraint backs a ?key=
// write. A uniqueness constraint on another property of the same label does not make
// the key unique, so the write stays refused.
func TestIntegrationConstraintMustCoverTheKeyProperty(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itOther_code IF NOT EXISTS FOR (n:ItOtherProp) REQUIRE n.code IS UNIQUE")
	exec(t, ctx, admin, "MATCH (n:ItOtherProp) DETACH DELETE n")

	st := openStore(t, ctx, "ItOtherProp", "id")
	_, err := st.Put(ctx, []query.Record{{Key: "1", Value: map[string]any{"id": "1"}}}, query.Upsert)
	require.ErrorContains(t, err, "no uniqueness constraint")
}

// TestIntegrationInspectServerReportsAFailedRead pins that an inspect read reports the
// failure with its own context instead of an empty answer. The source names a database
// the deployment does not host, so the metadata read fails.
func TestIntegrationInspectServerReportsAFailedRead(t *testing.T) {
	ctx := integrationOrSkip(t)
	st, err := Open(ctx, testURL()+"?database=it_no_such_db", "", nil, numfmt.DecimalAuto)
	require.NoError(t, err, "a keyless source reads no metadata at Open")
	t.Cleanup(func() { _ = st.Close() })

	_, err = st.InspectServer(ctx)
	require.ErrorContains(t, err, "neo4j server components")
	var dbErr *neo4j.Neo4jError
	require.ErrorAs(t, err, &dbErr, "the inspect failure keeps the driver error it wraps")
}

// TestIntegrationReadRowsReportsAStreamingFailure pins that the shared inspect helper
// reports a failure the server raises while the rows stream. The statement divides by
// zero on its second row, so the failure arrives after the read starts.
func TestIntegrationReadRowsReportsAStreamingFailure(t *testing.T) {
	ctx := integrationOrSkip(t)
	st := openStore(t, ctx, "", "")
	_, err := st.readRows(ctx, "UNWIND [1, 0] AS x RETURN 1/x AS v")
	require.ErrorContains(t, err, "by zero")
}

func TestPutReplacesNodePropertiesIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs a Neo4j server")
	}
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itReplace_id IF NOT EXISTS FOR (r:ItReplace) REQUIRE r.id IS UNIQUE")
	exec(t, ctx, admin, "MATCH (r:ItReplace) DETACH DELETE r")
	st := openStore(t, ctx, "ItReplace", "id")

	_, err := st.Put(ctx, []query.Record{{Key: "1", Value: map[string]any{"id": "1", "a": "x", "b": "y"}}}, query.Upsert)
	require.NoError(t, err)
	_, err = st.Put(ctx, []query.Record{{Key: "1", Value: map[string]any{"id": "1", "a": "z"}}}, query.Upsert)
	require.NoError(t, err)

	got, err := st.Get(ctx, []string{"1"})
	require.NoError(t, err)
	node := got["1"].(map[string]any)
	require.Equal(t, "z", node["a"])
	require.NotContains(t, node, "b", "an upsert must drop properties the new value lacks")
}

// TestIntegrationWriteRefusesUnstorableProperties checks that the refusal for a map
// or a mixed list property happens before the write, so no node is stored.
func TestIntegrationWriteRefusesUnstorableProperties(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itNested_id IF NOT EXISTS FOR (a:ItNested) REQUIRE a.id IS UNIQUE")
	exec(t, ctx, admin, "MATCH (a:ItNested) DETACH DELETE a")
	st := openStore(t, ctx, "ItNested", "id")

	tests := []struct {
		name  string
		value any
		want  string
	}{
		{name: "map", value: map[string]any{"a": 1}, want: "is a map"},
		{name: "mixed list", value: []any{"a", 1}, want: "more than one type"},
		{name: "nested list", value: []any{[]any{1}}, want: "map or a list"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := st.Put(ctx, []query.Record{{Key: "1", Value: map[string]any{"id": "1", "p": tt.value}}}, query.Upsert)
			require.ErrorContains(t, err, tt.want)
		})
	}
	c, err := st.EstimateCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), c)
}

// TestIntegrationStringEqualityKeepsShownStrings checks that a pushed string
// equality returns a node whose value iq shows as that string. Neo4j compares a
// date, a datetime, a duration, a byte array, and a NaN float with a string as not
// equal. The pushed WHERE must still return those nodes, so the client jq pass can
// keep them.
func TestIntegrationStringEqualityKeepsShownStrings(t *testing.T) {
	ctx := integrationOrSkip(t)
	admin := openStore(t, ctx, "", "")
	exec(t, ctx, admin, "CREATE CONSTRAINT itShown_id IF NOT EXISTS FOR (b:ItShown) REQUIRE b.id IS UNIQUE")
	exec(t, ctx, admin, "MATCH (b:ItShown) DETACH DELETE b")
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = admin.Query(cctx, []string{"MATCH (b:ItShown) DETACH DELETE b"})
	})
	exec(t, ctx, admin, `CREATE (:ItShown {id:'date', v:date('2026-12-01')}),
		(:ItShown {id:'date_s', v:'2026-12-01'}),
		(:ItShown {id:'datetime', v:datetime('2026-12-01T10:00:00Z')}),
		(:ItShown {id:'datetime_s', v:'2026-12-01T10:00:00Z'}),
		(:ItShown {id:'duration', v:duration('P1D')}),
		(:ItShown {id:'duration_s', v:'P1D'}),
		(:ItShown {id:'nan', v:0.0/0.0}),
		(:ItShown {id:'nan_s', v:'NaN'}),
		(:ItShown {id:'other', v:'unrelated'}),
		(:ItShown {id:'missing'})`)
	// A Go []byte parameter is stored as a byte array.
	sess := admin.session(ctx, neo4j.AccessModeWrite)
	defer func() { _ = sess.Close(ctx) }()
	res, err := admin.run(ctx, sess, "CREATE (:ItShown {id:'bytes', v:$b}), (:ItShown {id:'bytes_s', v:$s})",
		map[string]any{"b": []byte("abc"), "s": "YWJj"})
	require.NoError(t, err)
	_, err = res.Consume(ctx)
	require.NoError(t, err)

	st := openStore(t, ctx, "ItShown", "id")
	tests := []struct {
		name string
		text string
		want []string
	}{
		{"date", "2026-12-01", []string{"date", "date_s"}},
		{"datetime", "2026-12-01T10:00:00Z", []string{"datetime", "datetime_s"}},
		{"duration", "P1D", []string{"duration", "duration_s"}},
		{"byte array", "YWJj", []string{"bytes", "bytes_s"}},
		{"NaN", "NaN", []string{"nan", "nan_s"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen := map[string]any{}
			require.NoError(t, st.ScanFiltered(ctx, predicate.Eq{Path: []string{"v"}, Value: tt.text}, func(p map[string]any) error {
				maps.Copy(seen, p)
				return nil
			}))
			for _, id := range tt.want {
				require.Contains(t, seen, id)
			}
			require.NotContains(t, seen, "other")
			require.NotContains(t, seen, "missing")
		})
	}

	t.Run("STARTS WITH on a byte array is null, not an error", func(t *testing.T) {
		out, err := admin.Query(ctx, []string{"MATCH (n:ItShown {id:'bytes'}) RETURN (n.v STARTS WITH '') IS NULL AS isNull"})
		require.NoError(t, err)
		require.Len(t, out.([]any), 1)
		require.Equal(t, map[string]any{"isNull": true}, out.([]any)[0])
	})
}
