package redis

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
)

// The HELLO replies below are real. They were read with go-redis from
// redis:8.10.3 and valkey/valkey-bundle:9.2.0 on 2026-11-28, once with RESP2 and
// once with ?protocol=3, from a standalone server and from a node with
// cluster-enabled yes. The cluster replies differ from the standalone replies
// only in the mode, so they are built with withMode.

// redisHello2 is the RESP2 HELLO reply of a standalone redis:8.10.3.
var redisHello2 = []any{
	"server", "redis", "version", "8.10.3", "proto", int64(2), "id", int64(4),
	"mode", "standalone", "role", "master",
	"modules",
	[]any{[]any{"name", "vectorset", "ver", int64(1), "path", "", "args", []any{}}},
}

// redisHello3 is the RESP3 HELLO reply of a standalone redis:8.10.3.
var redisHello3 = map[any]any{
	"server": "redis", "version": "8.10.3", "proto": int64(3), "id": int64(5),
	"mode": "standalone", "role": "master",
	"modules": []any{map[any]any{"name": "vectorset", "ver": int64(1), "path": "", "args": []any{}}},
}

// valkeyHello2 is the RESP2 HELLO reply of a standalone valkey/valkey-bundle:9.2.0.
var valkeyHello2 = []any{
	"server", "valkey", "version", "9.2.0", "proto", int64(2), "id", int64(3),
	"mode", "standalone", "role", "master",
	"modules",
	[]any{[]any{"name", "lua", "ver", int64(1), "path", "lua", "args", []any{}}},
}

// valkeyHello3 is the RESP3 HELLO reply of a standalone valkey/valkey-bundle:9.2.0.
var valkeyHello3 = map[any]any{
	"server": "valkey", "version": "9.2.0", "proto": int64(3), "id": int64(4),
	"mode": "standalone", "role": "master",
	"modules": []any{map[any]any{"name": "lua", "ver": int64(1), "path": "lua", "args": []any{}}},
}

// withMode returns a copy of a HELLO reply with another mode.
func withMode(reply any, mode string) any {
	switch r := reply.(type) {
	case []any:
		out := append([]any(nil), r...)
		for i := 0; i+1 < len(out); i += 2 {
			if out[i] == "mode" {
				out[i+1] = mode
			}
		}
		return out
	case map[any]any:
		out := maps.Clone(r)
		out["mode"] = mode
		return out
	}
	panic("withMode: not a HELLO reply")
}

// replyError is an error reply of the server, as go-redis reads it: it has the
// RedisError marker method of goredis.Error.
type replyError string

func (e replyError) Error() string { return string(e) }

func (replyError) RedisError() {}

func TestServerMode(t *testing.T) {
	tests := []struct {
		name  string
		reply any
		want  string
	}{
		{"redis resp2 standalone", redisHello2, "standalone"},
		{"redis resp3 standalone", redisHello3, "standalone"},
		{"valkey resp2 standalone", valkeyHello2, "standalone"},
		{"valkey resp3 standalone", valkeyHello3, "standalone"},
		{"redis resp2 cluster", withMode(redisHello2, "cluster"), "cluster"},
		{"redis resp3 cluster", withMode(redisHello3, "cluster"), "cluster"},
		{"valkey resp2 cluster", withMode(valkeyHello2, "cluster"), "cluster"},
		{"valkey resp3 cluster", withMode(valkeyHello3, "cluster"), "cluster"},
		{"resp2 mode in the last pair", []any{"proto", int64(2), "mode", "sentinel"}, "sentinel"},
		{"resp2 without a mode", []any{"server", "redis", "proto", int64(2)}, ""},
		{"resp3 without a mode", map[any]any{"server": "redis"}, ""},
		{"resp2 mode as a value, not a name", []any{"role", "mode", "x", "cluster"}, ""},
		{"resp2 name without a value", []any{"server", "redis", "mode"}, ""},
		{"resp2 mode that is not a string", []any{"mode", int64(1)}, ""},
		{"resp3 mode that is not a string", map[any]any{"mode": []any{"cluster"}}, ""},
		{"nil reply", nil, ""},
		{"string reply", "OK", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, serverMode(tt.reply))
		})
	}
}

func TestVerifyServer(t *testing.T) {
	boom := errors.New("connection reset by peer")
	tests := []struct {
		name     string
		protocol int
		hello    any
		fail     map[int]error
		wantIs   error
		wantMsg  string
		wantCmds [][]any
	}{
		{
			name: "redis resp2 standalone opens", protocol: 2, hello: redisHello2,
			wantCmds: [][]any{{"ping"}, {"HELLO", "2"}},
		},
		{
			name: "valkey resp3 standalone opens", protocol: 3, hello: valkeyHello3,
			wantCmds: [][]any{{"ping"}, {"HELLO", "3"}},
		},
		{
			name: "cluster node is refused", protocol: 2, hello: withMode(valkeyHello2, "cluster"),
			wantIs: ErrClusterMode,
			wantMsg: "connect redis: the server runs in cluster mode, which iq does not support yet. " +
				"A scan would read only the keys of one node. Connect to a server that does not run in cluster mode",
			wantCmds: [][]any{{"ping"}, {"HELLO", "2"}},
		},
		{
			name: "resp3 cluster node is refused", protocol: 3, hello: withMode(redisHello3, "cluster"),
			wantIs: ErrClusterMode, wantCmds: [][]any{{"ping"}, {"HELLO", "3"}},
		},
		{
			name: "sentinel is refused", protocol: 2, hello: withMode(redisHello2, "sentinel"),
			wantIs:   ErrSentinelMode,
			wantMsg:  "connect redis: the server is a Sentinel, which holds no keys. Connect to the primary server that the Sentinel names",
			wantCmds: [][]any{{"ping"}, {"HELLO", "2"}},
		},
		{
			name: "unknown mode is refused", protocol: 2, hello: withMode(redisHello2, "proxy"),
			wantIs: ErrUnknownMode, wantCmds: [][]any{{"ping"}, {"HELLO", "2"}},
		},
		{
			name: "missing mode is refused", protocol: 2, hello: []any{"server", "redis", "proto", int64(2)},
			wantIs: ErrUnknownMode,
			wantMsg: "connect redis: the server does not report standalone mode in its HELLO reply, " +
				"so iq cannot tell whether a scan would be complete. " +
				"Connect to a Redis 7.0 or later or a Valkey server that does not run in cluster mode",
			wantCmds: [][]any{{"ping"}, {"HELLO", "2"}},
		},
		{
			// A server older than HELLO, or a proxy such as Twemproxy, answers
			// with an error reply. The reply text is not shown to the user.
			name: "unknown command reply to HELLO is refused", protocol: 2,
			fail:     map[int]error{1: replyError("ERR unknown command 'HELLO', with args beginning with: '2' ")},
			wantIs:   ErrUnknownMode,
			wantCmds: [][]any{{"ping"}, {"HELLO", "2"}},
		},
		{
			name: "NOPERM reply to HELLO is refused", protocol: 3,
			fail:     map[int]error{1: replyError("NOPERM User u has no permissions to run the 'hello' command")},
			wantIs:   ErrUnknownMode,
			wantCmds: [][]any{{"ping"}, {"HELLO", "3"}},
		},
		{
			name: "connection error on HELLO stays a connection error", protocol: 2,
			fail:     map[int]error{1: boom},
			wantIs:   boom,
			wantMsg:  "connect redis: connection reset by peer",
			wantCmds: [][]any{{"ping"}, {"HELLO", "2"}},
		},
		{
			name: "PING error stops before HELLO", protocol: 2, hello: redisHello2,
			fail:     map[int]error{0: boom},
			wantIs:   boom,
			wantMsg:  "connect redis: connection reset by peer",
			wantCmds: [][]any{{"ping"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRedis{hello: tt.hello, fail: tt.fail}
			s := newFakeStore(t, f, scanCount)

			err := verifyServer(context.Background(), s.client, redisLabel, tt.protocol)

			if tt.wantIs == nil && tt.wantMsg == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			}
			if tt.wantMsg != "" {
				require.EqualError(t, err, tt.wantMsg)
			}
			var reply replyError
			require.NotErrorAs(t, err, &reply, "the server reply text stays hidden")
			var got [][]any
			for _, c := range f.snapshot() {
				got = append(got, c.cmds...)
			}
			require.Equal(t, tt.wantCmds, got)
		})
	}
}

// TestClusterReplyIsRefused proves that a MOVED, ASK or CLUSTERDOWN reply becomes
// ErrClusterMode at the adapter boundary, and that the message holds no address
// of another node.
func TestClusterReplyIsRefused(t *testing.T) {
	moved := errors.New("MOVED 12439 127.0.0.1:7002")
	ask := errors.New("ASK 12439 127.0.0.1:7002")
	down := errors.New("CLUSTERDOWN Hash slot not served")
	query := func(s *Store) error {
		_, err := s.Query(context.Background(), []string{"GET", "k"})
		return err
	}
	get := func(s *Store) error {
		_, err := s.Get(context.Background(), []string{"k"})
		return err
	}
	tests := []struct {
		name    string
		fail    map[int]error
		call    func(*Store) error
		wantMsg string
	}{
		{"exec MOVED", map[int]error{0: moved}, query, "redis: " + ErrClusterMode.Error()},
		{"exec ASK", map[int]error{0: ask}, query, "redis: " + ErrClusterMode.Error()},
		{"exec CLUSTERDOWN", map[int]error{0: down}, query, "redis: " + ErrClusterMode.Error()},
		{"type pipeline MOVED", map[int]error{0: moved}, get, "redis type: " + ErrClusterMode.Error()},
		{"type pipeline CLUSTERDOWN", map[int]error{0: down}, get, "redis type: " + ErrClusterMode.Error()},
		{"value pipeline MOVED", map[int]error{1: moved}, get, "redis read: " + ErrClusterMode.Error()},
		{"value pipeline ASK", map[int]error{1: ask}, get, "redis read: " + ErrClusterMode.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRedis{keys: map[string]fakeKey{"k": {typ: "string", val: "v"}}, fail: tt.fail}
			s := newFakeStore(t, f, scanCount)

			err := tt.call(s)

			require.ErrorIs(t, err, ErrClusterMode)
			require.EqualError(t, err, tt.wantMsg)
			require.NotContains(t, err.Error(), "127.0.0.1")
		})
	}
}

// TestOtherReplyErrorPassesThrough proves that an error reply that is not a
// cluster reply keeps its text, so the mapping above is not too wide.
func TestOtherReplyErrorPassesThrough(t *testing.T) {
	f := &fakeRedis{fail: map[int]error{0: replyError("WRONGTYPE Operation against a key holding the wrong kind of value")}}
	s := newFakeStore(t, f, scanCount)

	_, err := s.Query(context.Background(), []string{"GET", "k"})

	require.NotErrorIs(t, err, ErrClusterMode)
	require.EqualError(t, err, "redis: WRONGTYPE Operation against a key holding the wrong kind of value")
}

// stubReader is a reader that returns a fixed result.
type stubReader struct {
	val     any
	present bool
	err     error
}

func (r stubReader) normalize() (any, bool, error) { return r.val, r.present, r.err }

// TestNormalizeAllMapsClusterReply proves that a cluster reply from a later
// paged request becomes ErrClusterMode without the address of another node, and
// that other results pass through unchanged.
func TestNormalizeAllMapsClusterReply(t *testing.T) {
	tests := []struct {
		name    string
		r       stubReader
		wantErr string
		cluster bool
		want    map[string]any
	}{
		{"MOVED", stubReader{err: errors.New("MOVED 12439 127.0.0.1:7002")}, `read key "k": ` + ErrClusterMode.Error(), true, nil},
		{"ASK", stubReader{err: errors.New("ASK 12439 127.0.0.1:7002")}, `read key "k": ` + ErrClusterMode.Error(), true, nil},
		{"CLUSTERDOWN", stubReader{err: errors.New("CLUSTERDOWN Hash slot not served")}, `read key "k": ` + ErrClusterMode.Error(), true, nil},
		{"other error keeps its text", stubReader{err: errors.New("boom")}, `read key "k": boom`, false, nil},
		{"present value", stubReader{val: "v", present: true}, "", false, map[string]any{"k": "v"}},
		{"missing key", stubReader{present: false}, "", false, map[string]any{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeAll([]string{"k"}, []reader{tt.r})

			if tt.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, tt.want, got)
				return
			}
			require.EqualError(t, err, tt.wantErr)
			require.NotContains(t, err.Error(), "127.0.0.1")
			if tt.cluster {
				require.ErrorIs(t, err, ErrClusterMode)
			} else {
				require.NotErrorIs(t, err, ErrClusterMode)
			}
		})
	}
}
