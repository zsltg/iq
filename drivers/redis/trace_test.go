package redis

import (
	"bytes"
	"context"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestFormatRedisCmd(t *testing.T) {
	tests := []struct {
		name string
		args []any
		want string
	}{
		{name: "empty", args: nil, want: ""},
		{name: "simple get", args: []any{"get", "book:1"}, want: "GET book:1"},
		{name: "type", args: []any{"TYPE", "user:1"}, want: "TYPE user:1"},
		{name: "scan", args: []any{"scan", 0, "match", "*", "count", 100}, want: "SCAN 0 match * count 100"},
		{name: "auth fully masked", args: []any{"AUTH", "s3cr3t"}, want: "AUTH (redacted)"},
		{name: "auth with user masked", args: []any{"auth", "alice", "s3cr3t"}, want: "AUTH (redacted)"},
		{
			name: "hello auth credentials masked",
			args: []any{"HELLO", "3", "AUTH", "alice", "s3cr3t"},
			want: "HELLO 3 AUTH (redacted) (redacted)",
		},
		{
			name: "hello setname value masked",
			args: []any{"hello", "3", "setname", "app-01"},
			want: "HELLO 3 setname <value:6 bytes>",
		},
		{
			name: "set shows key and masks value",
			args: []any{"set", "book:1", `{"title":"Dune"}`},
			want: "SET book:1 <value:16 bytes>",
		},
		{
			name: "set with ttl masks every operand after the key",
			args: []any{"set", "k", "secret", "ex", 60},
			want: "SET k <value:6 bytes> <value:2 bytes> <value:2 bytes>",
		},
		{name: "byte slice value", args: []any{"SET", "k", []byte("abc")}, want: "SET k <value:3 bytes>"},
		{
			name: "mset shows keys and masks values",
			args: []any{"mset", "a", "secret-a", "b", "secret-bb"},
			want: "MSET a <value:8 bytes> b <value:9 bytes>",
		},
		{
			name: "hset masks fields and values",
			args: []any{"hset", "user:1", "email", "a@b.c"},
			want: "HSET user:1 <value:5 bytes> <value:5 bytes>",
		},
		{
			name: "json set masks path and document",
			args: []any{"JSON.SET", "doc:1", "$", `{"pin":1234}`},
			want: "JSON.SET doc:1 <value:1 bytes> <value:12 bytes>",
		},
		{
			name: "eval masks script and arguments",
			args: []any{"eval", "return ARGV[1]", 0, "secret"},
			want: "EVAL <value:14 bytes> <value:1 bytes> <value:6 bytes>",
		},
		{
			name: "ft search masks the query",
			args: []any{"FT.SEARCH", "idx", "@email:{a@b.c}"},
			want: "FT.SEARCH <value:3 bytes> <value:14 bytes>",
		},
		{
			name: "unknown command masks every operand",
			args: []any{"config", "set", "requirepass", "s3cr3t"},
			want: "CONFIG <value:3 bytes> <value:11 bytes> <value:6 bytes>",
		},
		{
			// Only a HELLO handshake carries credentials after an AUTH token, so an
			// "auth" operand of any other command is not treated as a credential.
			name: "auth operand outside hello is not redacted",
			args: []any{"SCAN", 0, "match", "auth", "count", 10},
			want: "SCAN 0 match auth count 10",
		},
		{name: "ping message masked", args: []any{"ping", "hello"}, want: "PING <value:5 bytes>"},
		{name: "bare ping", args: []any{"ping"}, want: "PING"},
		{
			name: "zrange bylex bounds masked",
			args: []any{"zrange", "z", "[alice", "[bob", "bylex"},
			want: "ZRANGE z <value:6 bytes> <value:4 bytes> <value:5 bytes>",
		},
		{name: "exec has no operands", args: []any{"exec"}, want: "EXEC"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, formatRedisCmd(tt.args))
		})
	}
}

// TestTraceCommandTables checks every entry of the two command tables, so a
// removed entry changes what the trace shows.
func TestTraceCommandTables(t *testing.T) {
	shown := []string{
		"DBSIZE", "DEL", "EXISTS", "GET", "HGETALL", "HLEN", "HSCAN", "JSON.GET",
		"JSON.TYPE", "LLEN", "LRANGE", "MGET", "PTTL", "SCAN", "SCARD",
		"SELECT", "SMEMBERS", "SSCAN", "STRLEN", "TTL", "TYPE", "UNLINK", "XLEN",
		"XRANGE", "ZCARD", "ZSCAN", "MULTI", "EXEC", "DISCARD", "FLUSHDB",
		"INFO",
	}
	keyFirst := []string{
		"APPEND", "EXPIRE", "HSET", "JSON.SET", "LPUSH", "PEXPIRE", "RESTORE",
		"RPUSH", "SADD", "SET", "SETEX", "XADD", "ZADD", "ZRANGE",
	}
	require.Len(t, traceShownCommands, len(shown))
	require.Len(t, traceKeyFirstCommands, len(keyFirst))
	for _, name := range shown {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, name+" k 1", formatRedisCmd([]any{name, "k", "1"}))
		})
	}
	for _, name := range keyFirst {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, name+" k <value:1 bytes>", formatRedisCmd([]any{name, "k", "1"}))
		})
	}
}

// TestTraceHookPipelineHidesValues checks that a pipelined write, the path that
// iq data write and copy use, never prints the stored payload.
func TestTraceHookPipelineHidesValues(t *testing.T) {
	var out bytes.Buffer
	h := newTraceHook(&out, redisLabel)
	run := h.ProcessPipelineHook(func(context.Context, []goredis.Cmder) error { return nil })
	ctx := context.Background()
	cmds := []goredis.Cmder{
		goredis.NewCmd(ctx, "multi"),
		goredis.NewStatusCmd(ctx, "set", "book:1", "payload-PAYLOAD-marker"),
		goredis.NewIntCmd(ctx, "rpush", "list:1", "payload-PAYLOAD-marker"),
		goredis.NewSliceCmd(ctx, "exec"),
	}
	require.NoError(t, run(ctx, cmds))
	require.NotContains(t, out.String(), "PAYLOAD")
	require.Equal(t,
		"redis> MULTI\nredis> SET book:1 <value:22 bytes>\nredis> RPUSH list:1 <value:22 bytes>\nredis> EXEC\n",
		out.String())
}

// TestTraceHookProcessHidesValues checks the single-command path.
func TestTraceHookProcessHidesValues(t *testing.T) {
	var out bytes.Buffer
	h := newTraceHook(&out, redisLabel)
	run := h.ProcessHook(func(context.Context, goredis.Cmder) error { return nil })
	ctx := context.Background()
	require.NoError(t, run(ctx, goredis.NewCmd(ctx, "JSON.SET", "doc:1", "$", `{"pin":"PAYLOAD"}`)))
	require.Equal(t, "redis> JSON.SET doc:1 <value:1 bytes> <value:17 bytes>\n", out.String())
}
