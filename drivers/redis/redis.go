// Package redis adapts a Redis or Valkey server to the query.Store port using
// go-redis.
package redis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zsltg/iq/internal/numfmt"
)

func init() {
	// Silence the global logger of go-redis so its internal pool messages never
	// reach the user. The CLI surfaces its own clean errors instead.
	goredis.SetLogger(noopLogger{})
}

// noopLogger discards go-redis's internal log output.
type noopLogger struct{}

func (noopLogger) Printf(_ context.Context, _ string, _ ...any) {}

// backendLabel names the backend in errors and the trace: redis or valkey.
type backendLabel string

// redisLabel and valkeyLabel are the backend names that error messages and the
// trace use: redisLabel for a redis:// or rediss:// source, valkeyLabel for a
// valkey:// or valkeys:// source.
const (
	redisLabel  backendLabel = "redis"
	valkeyLabel backendLabel = "valkey"
)

// valkeySchemes maps each Valkey scheme to the Redis scheme that go-redis
// parses. go-redis accepts only redis, rediss and unix.
var valkeySchemes = map[string]string{"valkey": "redis", "valkeys": "rediss"}

// toRedisScheme replaces a Valkey scheme with its Redis twin and returns the
// label of the backend that the scheme names. It changes only the scheme before
// "://", so the credentials, the host, the path and the query reach go-redis
// unchanged. The match ignores case, as URL schemes do.
func toRedisScheme(uri string) (string, backendLabel) {
	scheme, rest, ok := strings.Cut(uri, "://")
	if !ok {
		return uri, redisLabel
	}
	if twin, found := valkeySchemes[strings.ToLower(scheme)]; found {
		return twin + "://" + rest, valkeyLabel
	}
	return uri, redisLabel
}

// Store is a query.Store backed by Redis or Valkey.
type Store struct {
	client *goredis.Client
	// label is the backend name in error messages, for example "redis".
	label backendLabel
	// pageSize bounds how many keys ScanBatches accumulates before fetching and
	// handing off a page, so streaming memory stays O(pageSize). It defaults
	// to scanCount. Tests lower it to exercise multi-page behavior.
	pageSize int
	// decimal chooses how a RedisJSON fractional number is presented to the
	// filter: a float64 (auto/number) or its exact literal string.
	decimal numfmt.DecimalMode
	// limits holds the size limits of one key read. It defaults to the package
	// constants. Tests lower it to cover paging with small keys.
	limits limits
}

// ErrInvalidURI reports a connection URI that go-redis cannot parse.
var ErrInvalidURI = errors.New("the connection URI is not valid")

// ErrClusterMode reports a server that runs in cluster mode. Each node of a
// cluster holds only a part of the keys, and iq reads only the node that the
// source names. So a scan would be incomplete, and iq refuses the server.
var ErrClusterMode = errors.New("the server runs in cluster mode, which iq does not support yet. " +
	"A scan would read only the keys of one node. Connect to a server that does not run in cluster mode")

// ErrSentinelMode reports a Redis Sentinel. A Sentinel monitors the servers and
// holds no keys of its own.
var ErrSentinelMode = errors.New("the server is a Sentinel, which holds no keys. " +
	"Connect to the primary server that the Sentinel names")

// ErrUnknownMode reports a server that does not say that it runs in standalone
// mode. Examples are a server that is older than Redis 7.0 and a proxy that does
// not answer HELLO. iq cannot tell whether a scan of such a server is complete.
var ErrUnknownMode = errors.New("the server does not report standalone mode in its HELLO reply, " +
	"so iq cannot tell whether a scan would be complete. " +
	"Connect to a Redis 7.0 or later or a Valkey server that does not run in cluster mode")

// parseURL parses a redis:// connection URI. Open maps a valkey:// URI to a
// redis:// URI first (see toRedisScheme). The go-redis parse error can quote
// a part of the password, for example after an unescaped slash. So this function
// drops that error text and returns ErrInvalidURI. It adds a hint about
// percent-encoding only when the URI seems to hold a password that was not read
// as userinfo. The label names the backend in the message.
func parseURL(label backendLabel, uri string) (*goredis.Options, error) {
	opts, err := goredis.ParseURL(uri)
	if err != nil {
		if looksLikeUnreadPassword(uri) {
			return nil, fmt.Errorf("parse %s url: %w (percent-encode special characters in the password)", label, ErrInvalidURI)
		}
		return nil, fmt.Errorf("parse %s url: %w", label, ErrInvalidURI)
	}
	return opts, nil
}

// looksLikeUnreadPassword reports whether the URI holds an "@" that net/url did
// not read as userinfo. A password with an unescaped special character causes this.
func looksLikeUnreadPassword(uri string) bool {
	if !strings.Contains(uri, "@") {
		return false
	}
	u, err := url.Parse(uri)
	return err != nil || u.User == nil
}

// Open connects to the Redis or Valkey server named by a redis://, rediss://,
// valkey:// or valkeys:// URL. A PING fails fast on a bad URL or an unreachable
// server, at startup and not on the first query. Open then refuses a server that
// does not run in standalone mode (see verifyServer). If trace is non-nil, the
// driver logs every later command to it (the CLI's --verbose trace). The startup
// commands are not traced, because the hook attaches after they succeed. dec sets
// how the filter sees RedisJSON fractional numbers.
func Open(ctx context.Context, url string, trace io.Writer, dec numfmt.DecimalMode) (*Store, error) {
	redisURI, label := toRedisScheme(url)
	opts, err := parseURL(label, redisURI)
	if err != nil {
		return nil, err
	}
	if opts.Protocol == 0 {
		// Default to RESP2 so aggregate replies arrive as flat arrays and match
		// redis-cli's classic output rather than RESP3 maps and doubles.
		opts.Protocol = 2
	}
	client := goredis.NewClient(opts)
	if err := verifyServer(ctx, client, label, opts.Protocol); err != nil {
		_ = client.Close()
		return nil, err
	}
	if trace != nil {
		client.AddHook(newTraceHook(trace, label))
	}
	return &Store{client: client, label: label, pageSize: scanCount, decimal: dec, limits: defaultLimits()}, nil
}

// verifyServer sends PING, then HELLO, and accepts only a server whose HELLO
// reply has the mode "standalone". A server in cluster mode holds only a part of
// the keys, so a scan of it would be incomplete without an error.
//
// HELLO and not INFO, because an ACL user with read rights only can run HELLO,
// while INFO and CLUSTER INFO give NOPERM. HELLO carries the protocol version of
// the client (2 or 3), so the connection keeps its protocol: a HELLO without a
// version switches a Dragonfly connection to RESP2. An error reply to HELLO
// proves nothing about the mode, so it refuses the server too. A connection error
// stays a connection error.
func verifyServer(ctx context.Context, client *goredis.Client, label backendLabel, protocol int) error {
	if err := client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("connect %s: %w", label, err)
	}
	reply, err := client.Do(ctx, "HELLO", strconv.Itoa(protocol)).Result()
	if err != nil {
		if _, isReply := errors.AsType[goredis.Error](err); isReply {
			return fmt.Errorf("connect %s: %w", label, ErrUnknownMode)
		}
		return fmt.Errorf("connect %s: %w", label, err)
	}
	mode := serverMode(reply)
	if mode == "standalone" {
		return nil
	}
	modeErr, known := modeErrors[mode]
	if !known {
		modeErr = ErrUnknownMode
	}
	return fmt.Errorf("connect %s: %w", label, modeErr)
}

// modeErrors maps a HELLO mode other than "standalone" to its refusal. Any other
// mode gets ErrUnknownMode.
var modeErrors = map[string]error{
	"cluster":  ErrClusterMode,
	"sentinel": ErrSentinelMode,
}

// serverMode returns the value of the "mode" field of a HELLO reply, or "" if the
// reply has no such string field. A RESP2 reply is a flat list of names and
// values. A RESP3 reply is a map. The other values are strings, integers and
// nested lists, so serverMode reads only the mode.
func serverMode(reply any) string {
	switch r := reply.(type) {
	case []any:
		for i := 0; i+1 < len(r); i += 2 {
			if r[i] == "mode" {
				mode, _ := r[i+1].(string)
				return mode
			}
		}
	case map[any]any:
		mode, _ := r["mode"].(string)
		return mode
	}
	return ""
}

// clusterReply reports whether err is a reply that only a server in cluster mode
// sends: MOVED, ASK or CLUSTERDOWN. Open refuses such a server, so this is a
// second line of defense. The caller returns ErrClusterMode in place of the reply,
// because the reply names the address of another node.
func clusterReply(err error) bool {
	if _, moved := goredis.IsMovedError(err); moved {
		return true
	}
	if _, ask := goredis.IsAskError(err); ask {
		return true
	}
	return goredis.IsClusterDownError(err)
}

// Query forwards args to Redis as a single command and returns the raw result.
// A nil reply (for example a missing key) is returned as a nil result, not an
// error.
func (s *Store) Query(ctx context.Context, args []string) (any, error) {
	cmd := make([]any, len(args))
	for i, a := range args {
		cmd[i] = a
	}
	result, err := s.client.Do(ctx, cmd...).Result()
	if errors.Is(err, goredis.Nil) {
		return nil, nil
	}
	if clusterReply(err) {
		return nil, fmt.Errorf("%s: %w", s.label, ErrClusterMode)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.label, err)
	}
	return result, nil
}

// Close releases the underlying client's connection pool.
func (s *Store) Close() error {
	return s.client.Close()
}
