// Package mongo adapts a MongoDB collection to the query ports. A collection is
// modelled as Map[key, document]: a document's _id (rendered as a string) is the
// key, the document is the value. The jq filter runs client-side over documents
// fetched by _id or streamed from the collection.
package mongo

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/zsltg/iq/internal/numfmt"
	"github.com/zsltg/iq/internal/query"
)

// Normalize converts a decoded BSON value into a JSON-ready Go value the jq
// engine accepts: nil, bool, int, float64, string, []any, map[string]any. Richer
// BSON types get their natural JSON form: an ObjectID becomes its hex string, and
// a date RFC 3339. The encoding is a frozen contract. A Decimal128 follows dec:
// exact string, or a bare number. A NaN or an infinity has no JSON form, so it
// becomes a string (see numfmt.FiniteFloat), and h records its path. h can be
// nil. Normalize is exported so a dump reader (the file backend) produces the
// same shape as a live collection scan.
func Normalize(v any, dec numfmt.DecimalMode, h *numfmt.Hits) any {
	switch t := v.(type) {
	case nil, bool, string:
		return t
	case float64:
		return h.Float(t)
	case int:
		return t
	case int32:
		return int(t)
	case int64:
		return int(t)
	case bson.ObjectID:
		return t.Hex()
	case bson.DateTime:
		return t.Time().UTC().Format(time.RFC3339Nano)
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
	case bson.Decimal128:
		return decimalValue(t, dec)
	case bson.Binary:
		return base64.StdEncoding.EncodeToString(t.Data)
	case bson.M:
		return normalizeMap(t, dec, h)
	case map[string]any:
		return normalizeMap(t, dec, h)
	case bson.D:
		return normalizeDoc(t, dec, h)
	case bson.A:
		return normalizeSlice(t, dec, h)
	case []any:
		return normalizeSlice(t, dec, h)
	default:
		// A BSON type without a first-class JSON form (timestamp, regex, and so
		// on) is rendered as its Go string form and not dropped. So nothing is
		// lost silently. Extend with a dedicated case when one needs a stable
		// shape.
		return fmt.Sprintf("%v", t)
	}
}

// normalizeDoc converts an ordered BSON document to a map. Each value goes
// through Normalize, and its key goes into the path of h.
func normalizeDoc(d bson.D, dec numfmt.DecimalMode, h *numfmt.Hits) map[string]any {
	out := make(map[string]any, len(d))
	for _, e := range d {
		h.Enter(e.Key)
		out[e.Key] = Normalize(e.Value, dec, h)
		h.Leave()
	}
	return out
}

// Document normalizes one decoded document and returns its key and value. It
// reports each NaN or infinity that it converted to the notice sink of ctx. It
// is exported so a dump reader keys and converts a document as a live scan does.
func Document(ctx context.Context, doc map[string]any, dec numfmt.DecimalMode) (string, any) {
	key := KeyOf(doc["_id"])
	h := &numfmt.Hits{}
	val := Normalize(doc, dec, h)
	query.NoteNonFinite(ctx, key, h.Fields...)
	return key, val
}

// normalizeReply normalizes the reply of a raw command. A reply has no key, so
// a conversion is reported under the name "reply".
func (s *Store) normalizeReply(ctx context.Context, res map[string]any) any {
	h := &numfmt.Hits{}
	val := Normalize(res, s.decimal, h)
	query.NoteNonFinite(ctx, "reply", h.Fields...)
	return val
}

// decimalValue renders a BSON Decimal128 per the decimal mode. In auto and string
// mode it keeps the exact decimal literal as a string. In number mode it parses
// to a float64 (lossy beyond float64). NaN and ±Infinity have no JSON-number form,
// so they stay strings.
func decimalValue(d bson.Decimal128, mode numfmt.DecimalMode) any {
	str := d.String()
	if mode != numfmt.DecimalNumber {
		return str
	}
	switch str {
	case "NaN", "Infinity", "-Infinity":
		return str
	}
	if f, err := strconv.ParseFloat(str, 64); err == nil {
		return f
	}
	return str
}

// normalizeMap normalizes every value of a document, preserving keys.
func normalizeMap(m map[string]any, dec numfmt.DecimalMode, h *numfmt.Hits) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		h.Enter(k)
		out[k] = Normalize(v, dec, h)
		h.Leave()
	}
	return out
}

// normalizeSlice normalizes every element of an array, preserving order.
func normalizeSlice(a []any, dec numfmt.DecimalMode, h *numfmt.Hits) []any {
	out := make([]any, len(a))
	for i, v := range a {
		h.EnterIndex(i)
		out[i] = Normalize(v, dec, h)
		h.Leave()
	}
	return out
}

// KeyOf renders the _id of a document to the string key that the collection is
// keyed by. idValues is its inverse: it turns a key back into the candidate _id
// values. An ObjectID becomes its hex string. A string _id is itself. An integer
// becomes its decimal text. A date becomes the same RFC 3339 text that Normalize
// shows for it. Other scalars use their natural form. It is exported so a dump
// reader keys mongodump/mongoexport documents exactly as a live collection scan
// does.
func KeyOf(id any) string {
	switch t := id.(type) {
	case bson.ObjectID:
		return t.Hex()
	case string:
		return t
	case int32:
		return strconv.FormatInt(int64(t), 10)
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	case bson.DateTime:
		return t.Time().UTC().Format(time.RFC3339Nano)
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
	default:
		return fmt.Sprintf("%v", t)
	}
}

// idValues turns the requested keys into the candidate _id values to match. A key
// is always a candidate as a string. It is also a candidate as:
//   - the ObjectID that it encodes, if it is 24-character hex.
//   - an int64, if it is the canonical decimal text of one. The server compares
//     numbers across int32, int64, and double, so one int64 covers them all.
//   - a date, if it is the canonical RFC 3339 text that KeyOf gives that date.
//
// So one key can match documents of several _id types. The caller must handle
// that case. See resolveIDs.
func idValues(keys []string) bson.A {
	out := make(bson.A, 0, len(keys))
	for _, k := range keys {
		out = append(out, k)
		if oid, err := bson.ObjectIDFromHex(k); err == nil {
			out = append(out, oid)
		}
		if n, err := strconv.ParseInt(k, 10, 64); err == nil && strconv.FormatInt(n, 10) == k {
			out = append(out, n)
		}
		if t, err := time.Parse(time.RFC3339Nano, k); err == nil {
			if d := bson.NewDateTimeFromTime(t); KeyOf(d) == k {
				out = append(out, d)
			}
		}
	}
	return out
}

// errAmbiguousKey is the cause of an error for a key that matches more than one
// document. The documents have _id values of different types that share one key
// text, for example the string "5" and the integer 5.
var errAmbiguousKey = errors.New("mongodb: ambiguous key")

// ambiguousKeyError names the key, the number of documents, and the _id types.
func ambiguousKeyError(key string, ids []any) error {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = idTypeName(id)
	}
	slices.Sort(names)
	return fmt.Errorf("%w %q: matches %d documents with _id types %s. Select one by type with select(._id == ...), or use iq exec",
		errAmbiguousKey, key, len(ids), strings.Join(names, " and "))
}

// idTypeName names the BSON type of an _id for a message.
func idTypeName(id any) string {
	switch id.(type) {
	case string:
		return "string"
	case int32:
		return "int"
	case int64:
		return "long"
	case float64:
		return "double"
	case bson.ObjectID:
		return "objectId"
	case bson.DateTime, time.Time:
		return "date"
	default:
		return "other"
	}
}

// groupByKey groups the _id values by the key that KeyOf gives each.
func groupByKey(ids []any) map[string][]any {
	out := make(map[string][]any, len(ids))
	for _, id := range ids {
		k := KeyOf(id)
		out[k] = append(out[k], id)
	}
	return out
}

// resolveIDs maps each key to the _id of the one existing document that has the
// key. ids are the _id values of the documents that matched the candidates of
// the keys. A key with no document is absent from the result. A key with more than
// one document is an errAmbiguousKey error. The first such key in keys order is
// named.
func resolveIDs(keys []string, ids []any) (map[string]any, error) {
	byKey := groupByKey(ids)
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		switch found := byKey[k]; len(found) {
		case 0:
		case 1:
			out[k] = found[0]
		default:
			return nil, ambiguousKeyError(k, found)
		}
	}
	return out, nil
}
