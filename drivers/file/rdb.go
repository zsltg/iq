package file

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"

	"github.com/zsltg/rdb/core"
	"github.com/zsltg/rdb/parser"

	"github.com/zsltg/iq/internal/numfmt"
	"github.com/zsltg/iq/internal/query"
)

// rdbSource streams a Redis or Valkey RDB snapshot as typed records. The decoder reads
// Redis RDB versions 1 to 15 (Redis 8.10) and Valkey RDB versions 80 and 81 (Valkey 9.0
// to 9.2). A hash
// that a Redis 8.10 hash template encodes is a plain hash here. Each object converts to
// the Type/Value shape that the typed read of the live Redis adapter produces (see
// drivers/redis: string→string, hash→object, list/set→array, zset→[{member,score}],
// stream→[{id,fields}]). So for these types an RDB restore round-trips losslessly,
// and a jq query over a dump matches a query over the live server. The reader skips
// RDB metadata (aux, resizedb, functions), which carries no keyspace value. It also
// skips opaque module types, so a module value does not round-trip. A native type that
// the decoder does not read, such as the array type of Redis 8.8 and later, stops the
// read with an error that names the key, the type id and the RDB version. The decoder
// cannot skip such a key, because it does not know the length of the value. A path
// hash of Valkey 9.2 stops the read with ErrUnsupportedType, as a live scan does,
// because iq has no record form for it. A Valkey dump with whole-file compression
// (rdbcompression lz4 or zstd) stops the read at the header.
// A key with more than query.MaxValueElements elements is refused, unless the context is
// unbounded (see rdbSourceLimit).
func rdbSource(r io.Reader, size int) query.RecordSource {
	return rdbSourceLimit(r, size, query.MaxValueElements)
}

// ErrUnsupportedType reports a key of a type that iq has no record form for. The
// live Redis adapter refuses the same types.
var ErrUnsupportedType = errors.New("unsupported redis type")

// ErrKeyTooLarge reports a key with more elements than the limit, read without
// the unbounded opt-in.
var ErrKeyTooLarge = errors.New("too many elements")

// rdbSourceLimit is rdbSource with a limit on the elements of one key. The decoder
// stops at the limit before it builds the key, so a huge key never fills the memory.
// An unbounded context lifts the limit.
func rdbSourceLimit(r io.Reader, size, maxElements int) query.RecordSource {
	return func(ctx context.Context, fn func(batch []query.Record) error) error {
		page := make([]query.Record, 0, size)
		var cbErr error
		parseErr := newRDBDecoder(ctx, r, maxElements).Parse(func(o parser.RedisObject) bool {
			rec, ok, err := nextRecord(ctx, o)
			if err != nil {
				cbErr = err
				return false
			}
			if !ok {
				return true
			}
			page = append(page, rec)
			if len(page) >= size {
				if err := fn(page); err != nil {
					cbErr = err
					return false
				}
				page = page[:0]
			}
			return true
		})
		if cbErr != nil {
			return cbErr
		}
		if parseErr != nil {
			return rdbParseError(parseErr)
		}
		if len(page) > 0 {
			return fn(page)
		}
		return nil
	}
}

// nextRecord converts one RDB object to a typed record. It returns the error of a
// cancelled context, and an ErrUnsupportedType error for a path hash of Valkey 9.2.
// It reports false for an object that carries no keyspace value.
func nextRecord(ctx context.Context, o parser.RedisObject) (query.Record, bool, error) {
	if err := ctx.Err(); err != nil {
		return query.Record{}, false, err
	}
	if o.GetType() == parser.PathHashType {
		return query.Record{}, false, fmt.Errorf("read key %q: %w %q", o.GetKey(), ErrUnsupportedType, parser.PathHashType)
	}
	rec, ok := recordForObject(ctx, o)
	return rec, ok, nil
}

// newRDBDecoder builds the decoder for r. It sets the element limit unless ctx is
// unbounded.
func newRDBDecoder(ctx context.Context, r io.Reader, maxElements int) *core.Decoder {
	dec := parser.NewDecoder(r)
	if !query.Unbounded(ctx) {
		dec.WithMaxElements(maxElements)
	}
	return dec
}

// rdbParseError converts the error of the parser. A key over the limit gets a
// message that names the key, the type and the way out. A hash template of Redis
// 8.10 is not a key, so its message names the template instead. The message never
// holds a value. Any other error keeps the parse prefix.
func rdbParseError(err error) error {
	var tooMany *parser.TooManyElementsError
	if !errors.As(err, &tooMany) {
		return fmt.Errorf("parse rdb: %w", err)
	}
	if tooMany.Type == core.HashTemplateType {
		return fmt.Errorf("read a hash template: %w: it has %d fields and the limit is %d, so read the dump with --unbounded",
			ErrKeyTooLarge, tooMany.Count, tooMany.Limit)
	}
	count := fmt.Sprintf("%d elements", tooMany.Count)
	if !tooMany.Exact {
		count = fmt.Sprintf("more than %d elements", tooMany.Limit)
	}
	return fmt.Errorf("read key %q: %w: the %s has %s and the limit is %d, so read it with --unbounded",
		tooMany.Key, ErrKeyTooLarge, tooMany.Type, count, tooMany.Limit)
}

// recordForObject converts one RDB object to a typed record, reporting false for an
// object that carries no keyspace value (metadata or an unsupported module type).
func recordForObject(ctx context.Context, o parser.RedisObject) (query.Record, bool) {
	key := o.GetKey()
	switch obj := o.(type) {
	case *parser.StringObject:
		return query.Record{Key: key, Type: "string", Value: string(obj.Value)}, true
	case *parser.ListObject:
		return query.Record{Key: key, Type: "list", Value: bytesToAny(obj.Values)}, true
	case *parser.SetObject:
		members := bytesToStrings(obj.Members)
		sort.Strings(members) // a set has no order; the live adapter sorts lexically.
		return query.Record{Key: key, Type: "set", Value: stringsToAny(members)}, true
	case *parser.HashObject:
		m := make(map[string]any, len(obj.Hash))
		for k, v := range obj.Hash {
			m[k] = string(v)
		}
		return query.Record{Key: key, Type: "hash", Value: m}, true
	case *parser.ZSetObject:
		h := &numfmt.Hits{}
		val := zsetValue(obj, h)
		query.NoteNonFinite(ctx, key, h.Fields...)
		return query.Record{Key: key, Type: "zset", Value: val}, true
	case *parser.StreamObject:
		return query.Record{Key: key, Type: "stream", Value: streamValue(obj)}, true
	default:
		return query.Record{}, false
	}
}

// zsetValue renders a sorted set as [{member, score}] in score-ascending order,
// with ties broken lexically by member. This is the order that ZRANGEWITHSCORES
// returns, which the live adapter's canonical encoding preserves.
func zsetValue(obj *parser.ZSetObject, h *numfmt.Hits) []any {
	// The parsed object is single-use, so sorting its entries in place is safe and
	// avoids naming the (non-re-exported) entry type.
	sort.SliceStable(obj.Entries, func(i, j int) bool {
		si, sj := obj.Entries[i].Score, obj.Entries[j].Score
		// A NaN score sorts after every other score. Two NaN scores count as
		// equal here. Equal scores fall through to the member order, so the
		// order is deterministic.
		ni, nj := math.IsNaN(si), math.IsNaN(sj)
		if ni != nj {
			return nj
		}
		if cmp.Less(si, sj) {
			return true
		}
		if cmp.Less(sj, si) {
			return false
		}
		return obj.Entries[i].Member < obj.Entries[j].Member
	})
	out := make([]any, len(obj.Entries))
	for i, e := range obj.Entries {
		h.EnterIndex(i)
		h.Enter("score")
		out[i] = map[string]any{"member": e.Member, "score": h.Score(e.Score)}
		h.Leave()
		h.Leave()
	}
	return out
}

// streamValue renders a stream as [{id, fields}] in id order, skipping
// tombstoned messages. This matches XRANGE, the encoding of the live adapter.
// Consumer groups are stream metadata that the record model does not carry.
func streamValue(obj *parser.StreamObject) []any {
	type msg struct {
		ms, seq uint64
		fields  map[string]any
	}
	var msgs []msg
	for _, entry := range obj.Entries {
		for _, m := range entry.Msgs {
			if m.Deleted || m.Id == nil {
				continue
			}
			fields := make(map[string]any, len(m.Fields))
			for k, v := range m.Fields {
				fields[k] = v
			}
			msgs = append(msgs, msg{ms: m.Id.Ms, seq: m.Id.Sequence, fields: fields})
		}
	}
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].ms != msgs[j].ms {
			return msgs[i].ms < msgs[j].ms
		}
		return msgs[i].seq < msgs[j].seq
	})
	out := make([]any, len(msgs))
	for i, m := range msgs {
		out[i] = map[string]any{
			"id":     fmt.Sprintf("%d-%d", m.ms, m.seq),
			"fields": m.fields,
		}
	}
	return out
}

// bytesToStrings widens a [][]byte to []string.
func bytesToStrings(bs [][]byte) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = string(b)
	}
	return out
}

// bytesToAny widens a [][]byte to []any of strings so it marshals as a JSON array.
func bytesToAny(bs [][]byte) []any {
	out := make([]any, len(bs))
	for i, b := range bs {
		out[i] = string(b)
	}
	return out
}

// stringsToAny widens a []string to []any.
func stringsToAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
