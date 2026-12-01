package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zsltg/iq/internal/query"
)

// mongoInspectCmds is the supported set of MongoDB diagnostic commands that
// `inspect` runs. With no --only, it runs them all. --only narrows to the named
// ones.
var mongoInspectCmds = []string{"dbStats", "serverStatus", "listCollections", "collStats", "buildInfo", "hostInfo"}

// redisInfoCommonSections is the set of INFO sections that a Redis server
// commonly reports. Unlike the lists of the other backends, it is advisory, not
// exhaustive. The authoritative set is whatever the live reply carries
// (redisInfoSections). So it backs only the long help and --only completion,
// never validation.
var redisInfoCommonSections = []string{"server", "clients", "memory", "persistence", "stats", "replication", "cpu", "keyspace"}

// inspectDriver is the inspect entry of one driver: the names --only and
// completion offer, and the inspector that runs them.
type inspectDriver struct {
	names []string
	run   func(ctx context.Context, req inspectRequest) error
}

// inspectDrivers maps a canonical driver name to its inspect entry. It is the
// one source for the dispatch and the completion names. A driver with no entry
// has no introspection of its own: the dispatch falls back to the mongo entry.
var inspectDrivers = map[string]inspectDriver{
	"mongo":         {mongoInspectCmds, inspectMongo},
	"redis":         {redisInfoCommonSections, inspectRedis},
	"valkey":        {redisInfoCommonSections, inspectRedis},
	"cassandra":     {cassandraInspectCmds, inspectCassandra},
	"dynamodb":      {dynamoInspectCmds, inspectDynamo},
	"hbase":         {hbaseInspectCmds, inspectHBase},
	"couchdb":       {couchInspectCmds, inspectCouch},
	"couchbase":     {couchbaseInspectCmds, inspectCouchbase},
	"neo4j":         {neo4jInspectCmds, inspectNeo4j},
	"elasticsearch": {elasticInspectCmds, inspectElastic},
	"opensearch":    {elasticInspectCmds, inspectElastic},
}

// inspectSubcommands returns the --only candidates for a driver, from the
// inspectDrivers table. It takes the canonical driver name, so the caller
// can resolve it offline from a source URL. It returns nil for a driver with
// no introspection (file) or an unknown one.
func inspectSubcommands(driver string) []string {
	return inspectDrivers[driver].names
}

// inspectLong builds the long help text of the inspect command.
func inspectLong() string {
	return "Show a source's native server/database introspection.\n\n" +
		"The positional argument names the source, like `iq inspect prod`; with none it\n" +
		"uses --src or the active source. MongoDB, Cassandra, DynamoDB, HBase, CouchDB,\n" +
		"Couchbase, and Neo4j sources accept sq-style `<source>.<collection>` / `<source>.<table>` /\n" +
		"`<source>.<database>` / `<source>.<label>` addressing (`iq inspect prod.books`) to\n" +
		"pick the collection/table/database/label, overriding the source URI's\n" +
		"?collection=/?table=/?database=/?label= default; Redis sources take no collection.\n\n" +
		"MongoDB: runs diagnostic database commands; no --only runs them all,\n" +
		"--only narrows to the named ones:\n" +
		"  " + strings.Join(mongoInspectCmds, "  ") + "\n" +
		"  (collStats needs a collection: address it as source.collection or set\n" +
		"  ?collection= on the source URI)\n\n" +
		"Cassandra: runs system-table reads; no --only runs them all, --only narrows:\n" +
		"  " + strings.Join(cassandraInspectCmds, "  ") + "\n" +
		"  (columns needs a table: address it as source.table or set ?table= on the\n" +
		"  source URI)\n\n" +
		"DynamoDB: runs introspection reads; no --only runs them all, --only narrows:\n" +
		"  " + strings.Join(dynamoInspectCmds, "  ") + "\n" +
		"  (table needs a table: address it as source.table or set ?table= on the\n" +
		"  source URI)\n\n" +
		"HBase: runs introspection reads; no --only runs them all, --only narrows:\n" +
		"  " + strings.Join(hbaseInspectCmds, "  ") + "\n" +
		"  (tables lists the source namespace's tables)\n\n" +
		"CouchDB: runs introspection reads; no --only runs them all, --only narrows:\n" +
		"  " + strings.Join(couchInspectCmds, "  ") + "\n" +
		"  (dbinfo and indexes need a database: address it as source.database or set\n" +
		"  ?database= on the source URI)\n\n" +
		"Couchbase: runs introspection reads; no --only runs them all, --only narrows:\n" +
		"  " + strings.Join(couchbaseInspectCmds, "  ") + "\n" +
		"  (collections needs a bucket: address it as source.collection or set ?bucket=\n" +
		"  on the source URI)\n\n" +
		"Neo4j: runs metadata procedures; no --only runs them all, --only narrows:\n" +
		"  " + strings.Join(neo4jInspectCmds, "  ") + "\n" +
		"  (all are database-level; labels lists the addressable collections)\n\n" +
		"Elasticsearch / OpenSearch: runs metadata reads; no --only runs them all, --only narrows:\n" +
		"  " + strings.Join(elasticInspectCmds, "  ") + "\n" +
		"  (mapping needs an index: address it as source.index or set ?index= on the\n" +
		"  source URI)\n\n" +
		"Redis: runs INFO; --only narrows it to those sections\n" +
		"(`iq inspect prod --only memory,server`), and none runs the full INFO. Common sections:\n" +
		"  " + strings.Join(redisInfoCommonSections, "  ") + "\n\n" +
		"Use -j/--json or -y/--yaml for machine-readable output, or --list to print the\n" +
		"subcommands/sections available for the source. The location header is redacted by\n" +
		"default: --reveal prints an inline password verbatim, --expand resolves a keyring-backed one."
}

// newInspectCmd builds `iq inspect [source]`: show the native
// server/database introspection of a source. The positional names the source
// (sq-style `<source>.<collection>` addressing). With none it uses --src or
// the active source. --only narrows the output. Bounded by --timeout.
func newInspectCmd(cfg *config) *cobra.Command {
	var (
		jsonOut bool
		yamlOut bool
		list    bool
		only    []string
	)
	c := &cobra.Command{
		Use:               "inspect [source]",
		ValidArgsFunction: completeSourceHandles,
		Short:             "Show a source's native server/database introspection",
		Long:              inspectLong(),
		Example: "  $ iq inspect                     # active source, database-level\n" +
			"  $ iq inspect shop                # a named source, database-level\n" +
			"  $ iq inspect shop.orders -j      # one collection (sq-style handle.collection)\n" +
			"  $ iq inspect shop --only dbStats,serverStatus # narrow db-level sections",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			if err := resolveInspectSource(cfg, arg); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), cfg.timeout)
			defer cancel()
			st, err := openStore(ctx, cfg)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()

			return dispatchInspect(ctx, inspectRequest{out: cmd.OutOrStdout(), st: st, cfg: cfg, only: only, jsonOut: jsonOut, yamlOut: yamlOut, list: list})
		},
	}
	c.Flags().BoolVarP(&jsonOut, "json", "j", false, "emit machine-readable JSON")
	c.Flags().BoolVarP(&yamlOut, "yaml", "y", false, "emit machine-readable YAML")
	c.MarkFlagsMutuallyExclusive("json", "yaml")
	c.Flags().BoolVar(&list, "list", false, "list the subcommands/sections available for the source")
	c.Flags().StringSliceVar(&only, "only", nil, "narrow to these sections or subcommands (--list names the source's set)")
	// The --only candidates depend on the backend of the source, which the
	// completion derives offline from the stored URL scheme. The error can only
	// fire for an unknown flag name, so swallowing it keeps setup panic-free (as
	// at root).
	_ = c.RegisterFlagCompletionFunc("only", completeInspectOnly)
	c.Flags().BoolVar(&cfg.reveal, "reveal", false, "print an inline-stored password verbatim in the location header instead of redacting it")
	c.Flags().BoolVar(&cfg.expand, "expand", false, "resolve a keyring-backed password and inline it in the location header")
	return c
}

// dispatchInspect routes a resolved, opened source to its driver's inspector and
// writes the rendering to out. It is the one dispatch both `iq inspect` and the
// MCP iq_inspect tool go through, so a new backend's inspector is wired once.
func dispatchInspect(ctx context.Context, req inspectRequest) error {
	name := driverName(req.cfg.url)
	if name == "file" {
		// inspect reports live server metadata, and a dump file has none. Point
		// the user at the operations that do work on a file source.
		return errors.New("inspect reports live server metadata, and a file source has none; " +
			"query it with a jq filter (`iq '.[]' --src <name>`) or compare it with `iq diff`")
	}
	d, ok := inspectDrivers[name]
	if !ok {
		d = inspectDrivers["mongo"]
	}
	return d.run(ctx, req)
}

// inspectRequest holds the inputs of one inspect run: the output, the opened
// store, the resolved source, the names from --only, and the output flags.
type inspectRequest struct {
	out     io.Writer
	st      store
	cfg     *config
	only    []string
	jsonOut bool
	yamlOut bool
	list    bool
}

// inspectRead runs one introspection read and returns its reply.
type inspectRead func(ctx context.Context) (any, error)

// inspectSpec describes the inspect subcommands of one driver for runInspect.
type inspectSpec struct {
	// names is the supported set, in run-all order.
	names []string
	// reads returns the read for each name. runInspect calls it after the list
	// return and before name validation. It returns an error when the store has
	// no introspection port. A name with no read has no target set.
	reads func(st store) (map[string]inspectRead, error)
	// scoped holds the names whose read needs a target. In run-all mode, an
	// error from such a read skips the name.
	scoped []string
	// missing is the error for an explicit name that has no read, because its
	// target is not set. Only the statement drivers use it.
	missing error
}

// runInspect runs the inspect subcommands of one driver. With list, it writes
// the supported names and does not touch the store. Else it gets the reads from
// the store, validates every requested name, runs the reads in request order,
// and renders the results. With no --only, it runs every supported name.
func runInspect(ctx context.Context, req inspectRequest, spec inspectSpec) error {
	if req.list {
		return writeInspectList(req.out, spec.names, req.jsonOut, req.yamlOut)
	}
	reads, err := spec.reads(req.st)
	if err != nil {
		return err
	}
	which, err := spec.requested(req.only)
	if err != nil {
		return err
	}
	results, err := spec.collect(ctx, req, reads, which)
	if err != nil {
		return err
	}
	return renderInspectResults(req, results)
}

// explicit reports whether --only named the subcommands, as opposed to a
// run-all.
func (r inspectRequest) explicit() bool {
	return len(r.only) > 0
}

// requested returns the names to run: the whole supported set when only is
// empty, else only, after it checks every name against the supported set.
func (s inspectSpec) requested(only []string) ([]string, error) {
	if len(only) == 0 {
		return s.names, nil
	}
	for _, sub := range only {
		if !slices.Contains(s.names, sub) {
			return nil, fmt.Errorf("unknown inspect subcommand %q; want one of %s", sub, strings.Join(s.names, ", "))
		}
	}
	return only, nil
}

// collect runs the reads of the named subcommands in order. A name with no
// read is an error for an explicit request, and skipped in a run-all.
func (s inspectSpec) collect(ctx context.Context, req inspectRequest, reads map[string]inspectRead, which []string) ([]inspectResult, error) {
	results := make([]inspectResult, 0, len(which))
	for _, sub := range which {
		read, ok := reads[sub]
		if !ok {
			if req.explicit() {
				return nil, s.missing
			}
			continue // skip in the run-all case
		}
		if res, keep := s.readOne(ctx, req, sub, read); keep {
			results = append(results, inspectResult{sub: sub, value: res})
		}
	}
	return results, nil
}

// readOne runs one read. It returns false only when it skips a scoped name in
// run-all mode. Else it returns the reply, or the redacted error as an object.
func (s inspectSpec) readOne(ctx context.Context, req inspectRequest, sub string, read inspectRead) (any, bool) {
	res, err := read(ctx)
	if err == nil {
		return res, true
	}
	if !req.explicit() && slices.Contains(s.scoped, sub) {
		return nil, false // a source with no target selected skips a scoped read in run-all
	}
	return map[string]any{"error": redactErr(err, req.cfg.url).Error()}, true
}

// methodReads builds the reads of a driver-method family: it asserts the
// store's introspection port once, then maps each name to a port method.
func methodReads[T any](reads func(T) map[string]inspectRead) func(st store) (map[string]inspectRead, error) {
	return func(st store) (map[string]inspectRead, error) {
		port, ok := st.(T)
		if !ok {
			return nil, inspectUnsupported()
		}
		return reads(port), nil
	}
}

// inspectUnsupported is the error for a store that has no introspection port.
func inspectUnsupported() error {
	return errors.New("inspect is not supported for this source")
}

// inspectResult pairs a subcommand/section name with its rendered reply, the
// unit every driver's inspector collects before rendering.
type inspectResult struct {
	sub   string
	value any
}

// renderInspectResults emits collected inspect results: a name→value map under
// -j/-y, else the redacted location header followed by each reply in the store's
// native form. It is the shared tail of every non-Redis inspector, so a new
// backend's inspector only assembles its results and calls this.
func renderInspectResults(req inspectRequest, results []inspectResult) error {
	if req.jsonOut || req.yamlOut {
		byName := make(map[string]any, len(results))
		for _, r := range results {
			byName[r.sub] = r.value
		}
		return writeStructured(req.out, byName, req.yamlOut)
	}
	if err := inspectHeader(req.out, req.cfg); err != nil {
		return err
	}
	for _, r := range results {
		if _, err := fmt.Fprintf(req.out, "%s\n%s\n\n", pal.header.Sprint("# "+r.sub), req.st.FormatRaw(r.value, colorOn())); err != nil {
			return err
		}
	}
	return nil
}

// inspectRedis runs INFO (narrowed to the given sections) and renders it. With
// list, it prints the section names the reply exposes instead of the reply.
func inspectRedis(ctx context.Context, req inspectRequest) error {
	res, err := query.NewRunner(req.st).Run(ctx, append([]string{"INFO"}, req.only...))
	if err != nil {
		return redactErr(err, req.cfg.url)
	}
	info, _ := res.(string)
	if req.list {
		return writeInspectList(req.out, redisInfoSections(info), req.jsonOut, req.yamlOut)
	}
	if req.jsonOut || req.yamlOut {
		return writeStructured(req.out, parseRedisInfo(info), req.yamlOut)
	}
	if err := inspectHeader(req.out, req.cfg); err != nil {
		return err
	}
	_, err = io.WriteString(req.out, info)
	return err
}

// redisInfoSections returns the section names present in an INFO reply, sorted.
func redisInfoSections(info string) []string {
	parsed := parseRedisInfo(info)
	names := make([]string, 0, len(parsed))
	for name := range parsed {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// parseRedisInfo turns an INFO reply into section → key → value. Lines like
// "# Server" open a section. "key:value" lines populate it.
func parseRedisInfo(info string) map[string]map[string]string {
	sections := make(map[string]map[string]string)
	section := "default"
	for line := range strings.SplitSeq(info, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if after, ok := strings.CutPrefix(line, "#"); ok {
			section = strings.TrimSpace(after)
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if sections[section] == nil {
			sections[section] = make(map[string]string)
		}
		sections[section][k] = v
	}
	return sections
}

// inspectMongo runs the requested MongoDB diagnostic commands (all supported when
// none are named) and renders each reply keyed by subcommand. With list, it prints
// the supported subcommand names instead, without touching the store.
func inspectMongo(ctx context.Context, req inspectRequest) error {
	return runInspect(ctx, req, inspectSpec{
		names: mongoInspectCmds,
		reads: func(st store) (map[string]inspectRead, error) {
			coll := mongoCollection(req.cfg)
			reads := make(map[string]inspectRead, len(mongoInspectCmds))
			for _, sub := range mongoInspectCmds {
				if sub == "collStats" && coll == "" {
					continue // collStats needs a collection
				}
				doc := mongoInspectDoc(sub, coll)
				reads[sub] = func(ctx context.Context) (any, error) {
					return query.NewRunner(st).Run(ctx, []string{doc})
				}
			}
			return reads, nil
		},
		missing: errors.New("collStats needs a collection; address it as handle.collection or set ?collection= on the source URI"),
	})
}

// mongoInspectDoc builds the JSON command document for a MongoDB diagnostic
// subcommand. collStats takes the collection name. The rest take 1.
func mongoInspectDoc(sub, collection string) string {
	if sub == "collStats" {
		return fmt.Sprintf(`{%q:%q}`, sub, collection)
	}
	return fmt.Sprintf(`{%q:1}`, sub)
}

// isMongoInspectCmd reports whether sub is a supported diagnostic command.
func isMongoInspectCmd(sub string) bool {
	return slices.Contains(mongoInspectCmds, sub)
}

// cassandraInspectCmds is the supported set of Cassandra system-table reads that
// inspect runs. With no --only it runs them all. --only narrows to the named ones.
var cassandraInspectCmds = []string{"local", "tables", "columns"}

// inspectCassandra runs the requested Cassandra system-table reads (all supported
// when none are named) and renders each reply keyed by subcommand. The "local" read
// shows the cluster and version row of the coordinator. The "tables" read lists the
// tables of the keyspace. The "columns" read describes the columns of the selected
// table. With list, it prints the supported names without touching the store.
func inspectCassandra(ctx context.Context, req inspectRequest) error {
	return runInspect(ctx, req, inspectSpec{
		names: cassandraInspectCmds,
		reads: func(st store) (map[string]inspectRead, error) {
			keyspace, table := cassandraTarget(req.cfg)
			reads := make(map[string]inspectRead, len(cassandraInspectCmds))
			for _, sub := range cassandraInspectCmds {
				stmt, ok := cassandraInspectStmt(sub, keyspace, table)
				if !ok {
					continue // columns needs a table
				}
				reads[sub] = func(ctx context.Context) (any, error) {
					return query.NewRunner(st).Run(ctx, []string{stmt})
				}
			}
			return reads, nil
		},
		missing: errors.New("columns needs a table; address it as handle.table or set ?table= on the source URI"),
	})
}

// cassandraInspectStmt builds the CQL for a Cassandra diagnostic subcommand, keyed
// off the system schema. columns needs a table and reports false when none is
// selected. The keyspace and table are interpolated as quoted string literals, so
// the statement is injection-safe.
func cassandraInspectStmt(sub, keyspace, table string) (string, bool) {
	switch sub {
	case "local":
		return "SELECT cluster_name, release_version, cql_version FROM system.local", true
	case "tables":
		return fmt.Sprintf("SELECT table_name FROM system_schema.tables WHERE keyspace_name = %s", cqlString(keyspace)), true
	case "columns":
		if table == "" {
			return "", false
		}
		return fmt.Sprintf("SELECT column_name, kind, type FROM system_schema.columns WHERE keyspace_name = %s AND table_name = %s",
			cqlString(keyspace), cqlString(table)), true
	default:
		return "", false
	}
}

// cqlString renders s as a single-quoted CQL string literal. It doubles an
// embedded quote, so an interpolated keyspace or table name cannot break out of
// the literal.
func cqlString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// dynamoInspectCmds is the supported set of DynamoDB introspection reads that inspect
// runs. With no --only it runs them all. --only narrows to the named ones.
var dynamoInspectCmds = []string{"tables", "table"}

// dynamoInspector is the introspection capability that inspectDynamo needs from the
// store. The introspection of DynamoDB is API calls (ListTables, DescribeTable), not
// a PartiQL statement. So, unlike Cassandra, it is a driver method that the CLI calls
// directly, and not a statement routed through the raw Query path.
type dynamoInspector interface {
	InspectTables(ctx context.Context) (any, error)
	InspectTable(ctx context.Context) (any, error)
}

// inspectDynamo runs the requested DynamoDB introspection reads (all supported when
// none are named) and renders each reply keyed by subcommand. The "tables" read
// lists the tables of the region. The "table" read describes the schema and size of
// the selected table. With list, it prints the supported names without touching the
// store.
func inspectDynamo(ctx context.Context, req inspectRequest) error {
	return runInspect(ctx, req, inspectSpec{
		names: dynamoInspectCmds,
		reads: methodReads(func(di dynamoInspector) map[string]inspectRead {
			return map[string]inspectRead{
				"tables": di.InspectTables,
				"table":  di.InspectTable,
			}
		}),
		scoped: []string{"table"},
	})
}

// hbaseInspectCmds is the supported set of HBase introspection reads inspect runs.
// HBase exposes no per-table column-family descriptor through the client RPC, so the
// set is table listing only.
var hbaseInspectCmds = []string{"tables"}

// hbaseInspector is the introspection capability that inspectHBase needs from the
// store. HBase introspection is an admin RPC (ListTableNames), not a query-language
// statement. So, like DynamoDB, it is a driver method that the CLI calls directly, and
// not a statement routed through Query.
type hbaseInspector interface {
	InspectTables(ctx context.Context) (any, error)
}

// inspectHBase runs the HBase introspection reads (currently only "tables", which
// lists the tables of the source namespace) and renders each reply keyed by
// subcommand. With list, it prints the supported names without touching the store.
func inspectHBase(ctx context.Context, req inspectRequest) error {
	return runInspect(ctx, req, inspectSpec{
		names: hbaseInspectCmds,
		reads: methodReads(func(hi hbaseInspector) map[string]inspectRead {
			return map[string]inspectRead{"tables": hi.InspectTables}
		}),
	})
}

// couchInspectCmds is the supported set of CouchDB introspection reads that
// `inspect` runs. "server" and "databases" are server-level. "dbinfo" and
// "indexes" need a database selected. With no --only it runs them all. --only
// narrows.
var couchInspectCmds = []string{"server", "databases", "dbinfo", "indexes"}

// couchInspector is the introspection capability that inspectCouch needs from the
// store. The introspection of CouchDB is HTTP API reads (GET /, GET /_all_dbs, GET
// /{db}, GET /{db}/_index), not a Mango query. So it is a driver method that the
// CLI calls directly, and not a statement routed through the raw Query path.
type couchInspector interface {
	InspectServer(ctx context.Context) (any, error)
	InspectDatabases(ctx context.Context) (any, error)
	InspectDBInfo(ctx context.Context) (any, error)
	InspectIndexes(ctx context.Context) (any, error)
}

// inspectCouch runs the requested CouchDB introspection reads (all supported when
// none are named) and renders each reply keyed by subcommand. The "dbinfo" and
// "indexes" reads need a database selected. Both are skipped in the run-all case
// when none is selected. With list, it prints the supported names without touching
// the store.
func inspectCouch(ctx context.Context, req inspectRequest) error {
	return runInspect(ctx, req, inspectSpec{
		names: couchInspectCmds,
		reads: methodReads(func(ci couchInspector) map[string]inspectRead {
			return map[string]inspectRead{
				"server":    ci.InspectServer,
				"databases": ci.InspectDatabases,
				"dbinfo":    ci.InspectDBInfo,
				"indexes":   ci.InspectIndexes,
			}
		}),
		scoped: []string{"dbinfo", "indexes"},
	})
}

// couchbaseInspectCmds is the supported set of Couchbase introspection reads that
// `inspect` runs. "cluster", "buckets", and "indexes" are cluster-level. "collections"
// needs a bucket selected. With no --only it runs them all. --only narrows.
var couchbaseInspectCmds = []string{"cluster", "buckets", "collections", "indexes"}

// couchbaseInspector is the introspection capability inspectCouchbase needs from the
// store: SDK manager reads (system:nodes, GetAllBuckets, GetAllScopes) and a
// system:indexes query, called directly rather than routed through the raw Query path.
type couchbaseInspector interface {
	InspectCluster(ctx context.Context) (any, error)
	InspectBuckets(ctx context.Context) (any, error)
	InspectCollections(ctx context.Context) (any, error)
	InspectIndexes(ctx context.Context) (any, error)
}

// inspectCouchbase runs the requested Couchbase introspection reads (all supported when
// none are named) and renders each reply keyed by subcommand. "collections" needs a
// bucket selected. It is skipped in the run-all case when none is. With list, it prints
// the supported names without touching the store.
func inspectCouchbase(ctx context.Context, req inspectRequest) error {
	return runInspect(ctx, req, inspectSpec{
		names: couchbaseInspectCmds,
		reads: methodReads(func(ci couchbaseInspector) map[string]inspectRead {
			return map[string]inspectRead{
				"cluster":     ci.InspectCluster,
				"buckets":     ci.InspectBuckets,
				"collections": ci.InspectCollections,
				"indexes":     ci.InspectIndexes,
			}
		}),
		scoped: []string{"collections"},
	})
}

// elasticInspectCmds is the supported set of Elasticsearch introspection reads
// that `inspect` runs. "server", "indices", and "aliases" are server-level.
// "mapping" needs an index selected. With no --only it runs them all. --only
// narrows.
var elasticInspectCmds = []string{"server", "indices", "mapping", "aliases"}

// elasticInspector is the introspection capability that inspectElastic needs from
// the store. The introspection of Elasticsearch is HTTP API reads (GET /, GET
// /_cat/indices, GET /{index}/_mapping, GET /_cat/aliases), not a search. So it is
// a driver method that the CLI calls directly, and not a query routed through the
// raw Query path.
type elasticInspector interface {
	InspectServer(ctx context.Context) (any, error)
	InspectIndices(ctx context.Context) (any, error)
	InspectMapping(ctx context.Context) (any, error)
	InspectAliases(ctx context.Context) (any, error)
}

// inspectElastic runs the requested Elasticsearch introspection reads (all supported
// when none are named) and renders each reply keyed by subcommand. "mapping" needs an
// index selected. It is skipped in the run-all case when none is. With list, it
// prints the supported names without touching the store.
func inspectElastic(ctx context.Context, req inspectRequest) error {
	return runInspect(ctx, req, inspectSpec{
		names: elasticInspectCmds,
		reads: methodReads(func(ei elasticInspector) map[string]inspectRead {
			return map[string]inspectRead{
				"server":  ei.InspectServer,
				"indices": ei.InspectIndices,
				"mapping": ei.InspectMapping,
				"aliases": ei.InspectAliases,
			}
		}),
		scoped: []string{"mapping"},
	})
}

// neo4jInspectCmds is the supported set of Neo4j introspection reads that `inspect`
// runs. All are database-level metadata procedures, so none needs a label selected.
// With no --only it runs them all. --only narrows.
var neo4jInspectCmds = []string{"server", "databases", "labels", "reltypes", "constraints"}

// neo4jInspector is the introspection capability that inspectNeo4j needs from the
// store. The introspection of Neo4j is metadata procedures (dbms.components,
// db.labels, db.relationshipTypes, SHOW DATABASES, SHOW CONSTRAINTS). The driver
// runs them itself and does not route an arbitrary statement through the raw Query
// path.
type neo4jInspector interface {
	InspectServer(ctx context.Context) (any, error)
	InspectDatabases(ctx context.Context) (any, error)
	InspectLabels(ctx context.Context) (any, error)
	InspectRelationshipTypes(ctx context.Context) (any, error)
	InspectConstraints(ctx context.Context) (any, error)
}

// inspectNeo4j runs the requested Neo4j introspection reads (all supported when none
// are named) and renders each reply keyed by subcommand. Every read is database-level,
// so none is skipped for a missing label. With list, it prints the supported names
// without touching the store.
func inspectNeo4j(ctx context.Context, req inspectRequest) error {
	return runInspect(ctx, req, inspectSpec{
		names: neo4jInspectCmds,
		reads: methodReads(func(ni neo4jInspector) map[string]inspectRead {
			return map[string]inspectRead{
				"server":      ni.InspectServer,
				"databases":   ni.InspectDatabases,
				"labels":      ni.InspectLabels,
				"reltypes":    ni.InspectRelationshipTypes,
				"constraints": ni.InspectConstraints,
			}
		}),
	})
}

// writeInspectList renders the names --list emits: a JSON or YAML array with
// jsonOut/yamlOut, else one name per line.
func writeInspectList(out io.Writer, names []string, jsonOut, yamlOut bool) error {
	if jsonOut || yamlOut {
		return writeStructured(out, names, yamlOut)
	}
	for _, name := range names {
		if _, err := fmt.Fprintln(out, name); err != nil {
			return err
		}
	}
	return nil
}

// inspectHeader writes a one-line source header: driver and location. The
// location is redacted unless --reveal (inline password) or --expand (keyring
// password) un-redacts it, rendered from the stored source like `iq ls`.
func inspectHeader(out io.Writer, cfg *config) error {
	kr := cfg.keyring
	if kr == nil {
		kr = keyringStore
	}
	loc := displayLocation(kr, cfg.source, cfg.handle, locationFlags{reveal: cfg.reveal, expand: cfg.expand})
	header := fmt.Sprintf("%s  %s", driverName(cfg.source.URL), loc)
	_, err := fmt.Fprintf(out, "%s\n\n", pal.header.Sprint(header))
	return err
}
