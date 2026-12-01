package redis

import (
	"bytes"
	"context"
	"errors"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/zsltg/iq/internal/query"
)

// TestToRedisScheme pins the scheme rewrite. Only the scheme token changes, so
// the credentials, the host, the path and the query stay byte for byte.
func TestToRedisScheme(t *testing.T) {
	tests := []struct {
		name  string
		uri   string
		want  string
		label backendLabel
	}{
		{"valkey", "valkey://h:6380/2", "redis://h:6380/2", valkeyLabel},
		{"valkeys", "valkeys://h:6380/2", "rediss://h:6380/2", valkeyLabel},
		{"upper case", "VALKEY://h/0", "redis://h/0", valkeyLabel},
		{"mixed case TLS", "ValKeyS://h/0", "rediss://h/0", valkeyLabel},
		{"credentials and query kept", "valkey://u:p%2Fw@h:1/3?protocol=3&dial_timeout=2s", "redis://u:p%2Fw@h:1/3?protocol=3&dial_timeout=2s", valkeyLabel},
		{"a valkey word later in the URI", "redis://valkey://h/0", "redis://valkey://h/0", redisLabel},
		{"redis unchanged", "redis://h:6379/0", "redis://h:6379/0", redisLabel},
		{"rediss unchanged", "rediss://h:6379/0", "rediss://h:6379/0", redisLabel},
		{"unix unchanged", "unix:///tmp/redis.sock", "unix:///tmp/redis.sock", redisLabel},
		{"no scheme", "h:6379", "h:6379", redisLabel},
		{"a bare scheme word without ://", "valkey", "valkey", redisLabel},
		{"prefix is not the scheme", "valkeyx://h/0", "valkeyx://h/0", redisLabel},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, label := toRedisScheme(tt.uri)

			require.Equal(t, tt.want, got)
			require.Equal(t, tt.label, label)
		})
	}
}

// parseMapped parses uri as Open does: it maps the scheme, then parses.
func parseMapped(uri string) (*goredis.Options, backendLabel, error) {
	redisURI, label := toRedisScheme(uri)
	opts, err := parseURL(label, redisURI)
	return opts, label, err
}

// TestParseURLReadsValkeySchemes proves that go-redis gets every part of a
// valkey URI: the address, the database, the credentials, the protocol option,
// and TLS for valkeys.
func TestParseURLReadsValkeySchemes(t *testing.T) {
	opts, label, err := parseMapped("valkey://u:p%40ss@host:6380/2?protocol=3")
	require.NoError(t, err)
	require.Equal(t, valkeyLabel, label)
	require.Equal(t, "host:6380", opts.Addr)
	require.Equal(t, 2, opts.DB)
	require.Equal(t, "u", opts.Username)
	require.Equal(t, "p@ss", opts.Password)
	require.Equal(t, 3, opts.Protocol)
	require.Nil(t, opts.TLSConfig)

	opts, label, err = parseMapped("valkeys://host:6380/0?skip_verify=true")
	require.NoError(t, err)
	require.Equal(t, valkeyLabel, label)
	require.NotNil(t, opts.TLSConfig, "valkeys is the TLS scheme")
	require.True(t, opts.TLSConfig.InsecureSkipVerify)
	require.Equal(t, "host", opts.TLSConfig.ServerName)
}

// TestParseURLNamesTheBackend pins the prefix of a parse error. The error keeps
// ErrInvalidURI and never quotes the password.
func TestParseURLNamesTheBackend(t *testing.T) {
	tests := []struct {
		uri  string
		want string
	}{
		{"redis://host:bad/0", "parse redis url: the connection URI is not valid"},
		{"valkey://host:bad/0", "parse valkey url: the connection URI is not valid"},
		{"valkeys://u:/dummysecret@host/0", "parse valkey url: the connection URI is not valid (percent-encode"},
	}
	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			_, _, err := parseMapped(tt.uri)

			require.ErrorIs(t, err, ErrInvalidURI)
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, err.Error(), "dummysecret")
		})
	}
}

// TestTraceHookNamesTheBackend pins the prompt of the --verbose trace.
func TestTraceHookNamesTheBackend(t *testing.T) {
	for _, label := range []backendLabel{redisLabel, valkeyLabel} {
		t.Run(string(label), func(t *testing.T) {
			var buf bytes.Buffer
			h := newTraceHook(&buf, label)

			h.log(goredis.NewCmd(context.Background(), "ping"))

			require.Equal(t, string(label)+"> PING\n", buf.String())
		})
	}
}

// TestStoreErrorsNameTheBackend proves that each failure of a store call names
// the backend of the source, for Redis and for Valkey. The fake fails the call
// with the given index, so no server runs.
func TestStoreErrorsNameTheBackend(t *testing.T) {
	boom := errors.New("boom")
	good := query.Record{Key: "a", Type: "string", Value: "v"}
	tests := []struct {
		name   string
		keys   map[string]fakeKey
		fail   map[int]error
		run    func(s *Store) error
		prefix string
	}{
		{"query", nil, map[int]error{0: boom}, func(s *Store) error {
			_, err := s.Query(context.Background(), []string{"PING"})
			return err
		}, ": boom"},
		{"type pipeline", nil, map[int]error{0: boom}, func(s *Store) error {
			_, err := s.Get(context.Background(), []string{"a"})
			return err
		}, " type: boom"},
		{"read pipeline", map[string]fakeKey{"a": {typ: "string", val: "v"}}, map[int]error{1: boom}, func(s *Store) error {
			_, err := s.Get(context.Background(), []string{"a"})
			return err
		}, " read: boom"},
		{"scan", nil, map[int]error{0: boom}, func(s *Store) error {
			return s.ScanBatches(context.Background(), func(map[string]any) error { return nil })
		}, " scan: boom"},
		{"dbsize", nil, map[int]error{0: boom}, func(s *Store) error {
			_, err := s.EstimateCount(context.Background())
			return err
		}, " dbsize: boom"},
		{"write", nil, map[int]error{0: boom}, func(s *Store) error {
			_, err := s.Put(context.Background(), []query.Record{good}, query.Upsert)
			return err
		}, " write: boom"},
		{"exists", nil, map[int]error{0: boom}, func(s *Store) error {
			_, err := s.Put(context.Background(), []query.Record{good}, query.InsertOnly)
			return err
		}, " exists: boom"},
		{"flushdb", nil, map[int]error{0: boom}, func(s *Store) error {
			return s.Clear(context.Background())
		}, " flushdb: boom"},
		{"del", nil, map[int]error{0: boom}, func(s *Store) error {
			_, err := s.Delete(context.Background(), []string{"a"})
			return err
		}, " del: boom"},
	}
	for _, b := range []backendLabel{redisLabel, valkeyLabel} {
		for _, tt := range tests {
			t.Run(string(b)+" "+tt.name, func(t *testing.T) {
				store := newFakeStore(t, &fakeRedis{keys: tt.keys, fail: tt.fail}, 10)
				store.label = b

				err := tt.run(store)

				require.ErrorIs(t, err, boom)
				require.ErrorContains(t, err, string(b)+tt.prefix)
			})
		}
	}
}

// TestRefusalsNameTheBackend proves that the refusals that come before any
// command name the backend too: a native form, a key of an unknown module type,
// a record type that cannot be written, and JSON text with an invalid byte.
func TestRefusalsNameTheBackend(t *testing.T) {
	for _, b := range []backendLabel{redisLabel, valkeyLabel} {
		t.Run(string(b), func(t *testing.T) {
			store := newFakeStore(t, &fakeRedis{keys: map[string]fakeKey{"bf": {typ: "bloomfltr"}}}, 10)
			store.label = b

			_, err := store.Put(context.Background(), []query.Record{{Key: "a", Form: query.FormMongoEJSON, Value: map[string]any{}}}, query.Upsert)
			require.ErrorContains(t, err, string(b)+`: record "a" has form`)

			_, err = store.Get(context.Background(), []string{"bf"})
			require.ErrorContains(t, err, "unsupported "+string(b)+` type "bloomfltr" for key "bf"`)

			err = queueWrite(context.Background(), newPipeline(t), query.Record{Key: "a", Type: "bloom", Value: "x"}, b)
			require.ErrorContains(t, err, `key "a": unsupported `+string(b)+` type "bloom"`)

			err = queueWrite(context.Background(), newPipeline(t), query.Record{Key: "a", Type: "json", Value: "\xff"}, b)
			require.ErrorContains(t, err, string(b)+": ")
			require.ErrorContains(t, err, "not valid UTF-8")
		})
	}
}
