package redis

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	goredis "github.com/redis/go-redis/v9"
)

// traceHook logs every Redis command to a writer, backing the CLI's --verbose
// command trace. Writes are serialized so commands issued from a pipeline never
// tear each other's lines. Credentials are never logged (see formatRedisCmd).
type traceHook struct {
	mu sync.Mutex
	w  io.Writer
	// label names the backend in the line prefix, for example "valkey> ".
	label backendLabel
}

// newTraceHook returns a hook that writes each command to w under the prompt of
// label.
func newTraceHook(w io.Writer, label backendLabel) *traceHook { return &traceHook{w: w, label: label} }

// DialHook passes through: connection dialing is not part of the query trace.
func (h *traceHook) DialHook(next goredis.DialHook) goredis.DialHook { return next }

// ProcessHook logs a single command before it runs.
func (h *traceHook) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		h.log(cmd)
		return next(ctx, cmd)
	}
}

// ProcessPipelineHook logs each command of a pipeline before the batch runs.
func (h *traceHook) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []goredis.Cmder) error {
		for _, cmd := range cmds {
			h.log(cmd)
		}
		return next(ctx, cmds)
	}
}

// log writes one command line under the lock.
func (h *traceHook) log(cmd goredis.Cmder) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, _ = fmt.Fprintf(h.w, "%s> %s\n", h.label, formatRedisCmd(cmd.Args()))
}

// traceShownCommands lists the commands whose operands are only keys, cursors,
// counts, index ranges, stream IDs, or SCAN patterns. PING is not listed,
// because its optional message is echoed data, and ZRANGE is not listed,
// because its BYLEX bounds are stored members. The trace prints their operands as they are.
// A key is a name, not a stored value, so the trace shows it.
var traceShownCommands = map[string]bool{
	"DBSIZE": true, "DEL": true, "EXISTS": true, "GET": true, "HGETALL": true,
	"HLEN": true, "HSCAN": true, "JSON.GET": true, "JSON.TYPE": true, "LLEN": true,
	"LRANGE": true, "MGET": true, "PTTL": true, "SCAN": true,
	"SCARD": true, "SELECT": true, "SMEMBERS": true, "SSCAN": true, "STRLEN": true,
	"TTL": true, "TYPE": true, "UNLINK": true, "XLEN": true, "XRANGE": true,
	"ZCARD": true, "ZSCAN": true, "MULTI": true, "EXEC": true,
	"DISCARD": true, "FLUSHDB": true, "INFO": true,
}

// traceKeyFirstCommands lists the write commands whose first operand is a key.
// The trace prints that key and masks every operand after it.
var traceKeyFirstCommands = map[string]bool{
	"APPEND": true, "EXPIRE": true, "HSET": true, "JSON.SET": true, "LPUSH": true,
	"PEXPIRE": true, "RESTORE": true, "RPUSH": true, "SADD": true, "SET": true,
	"SETEX": true, "XADD": true, "ZADD": true, "ZRANGE": true,
}

// formatRedisCmd renders the args of a command for the trace: the uppercased
// command name, then the operands as shapes. It never writes a stored value or a
// credential:
//   - AUTH is fully masked.
//   - HELLO shows its protocol version and keywords, and masks the credentials
//     after AUTH and the name after SETNAME.
//   - MSET shows each key and masks each value.
//   - The commands in traceShownCommands show all operands.
//   - The commands in traceKeyFirstCommands show the key and mask the rest.
//   - Any other command (EVAL, FT.SEARCH, a raw iq exec command) masks every
//     operand.
//
// A masked operand prints as <value:N bytes>.
func formatRedisCmd(args []any) string {
	if len(args) == 0 {
		return ""
	}
	name := strings.ToUpper(fmt.Sprint(args[0]))
	if name == "AUTH" {
		return "AUTH (redacted)"
	}
	ops := args[1:]
	parts := make([]string, 0, len(args))
	parts = append(parts, name)
	for i, a := range ops {
		parts = append(parts, traceOperand(name, ops, i, a))
	}
	return strings.Join(parts, " ")
}

// traceOperand renders operand i of the command name, either as it is or as a
// masked shape.
func traceOperand(name string, ops []any, i int, a any) string {
	if name == "HELLO" && helloSecretFollows(ops, i) {
		return "(redacted)"
	}
	if showOperand(name, i, a) {
		return fmt.Sprint(a)
	}
	return fmt.Sprintf("<value:%d bytes>", operandLen(a))
}

// showOperand reports whether operand i of the command name is a key, keyword,
// or count that the trace may print as it is.
func showOperand(name string, i int, a any) bool {
	switch {
	case name == "HELLO":
		return i == 0 || helloKeyword(a)
	case name == "MSET":
		return i%2 == 0
	case traceShownCommands[name]:
		return true
	case traceKeyFirstCommands[name]:
		return i == 0
	}
	return false
}

// helloKeyword reports whether a is one of the HELLO option keywords.
func helloKeyword(a any) bool {
	s, ok := a.(string)
	return ok && (strings.EqualFold(s, "AUTH") || strings.EqualFold(s, "SETNAME"))
}

// helloSecretFollows reports whether operand i of a HELLO command is an AUTH
// username or password. Every operand after an AUTH token counts, so a malformed
// handshake still never shows its credentials.
func helloSecretFollows(ops []any, i int) bool {
	for _, a := range ops[:i] {
		if s, ok := a.(string); ok && strings.EqualFold(s, "AUTH") {
			return true
		}
	}
	return false
}

// operandLen returns the byte length of an operand as the client sends it.
func operandLen(a any) int {
	switch v := a.(type) {
	case string:
		return len(v)
	case []byte:
		return len(v)
	default:
		return len(fmt.Sprint(v))
	}
}
