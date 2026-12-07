package aggregate

import (
	"encoding/json"
	"strconv"
	"time"
)

// jsonKey encodes a field name as a JSON string. encoding/json, not
// strconv.Quote: a key with a control character must stay valid JSON.
func jsonKey(key string) []byte {
	b, _ := json.Marshal(key)
	return b
}

// formatTime writes a Unix-millisecond moment as UTC with millisecond precision.
func formatTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// derivedKind is the kind every derived alert of a rule type carries. It is fixed so
// a derived alert never looks like one a writer wrote; which rule produced it is
// the rule field of its block.
func derivedKind(typ string) string {
	return "agg_" + typ + "_alert"
}

// build joins one derived alert in a fixed field order: ts, kind, the rule's
// block under its type ("window_burst", "window_count" or "pair", fields in the caller's order), the
// rule's emit_fields in key order, then original, the alert it came from, as
// written. The dispatcher adds nothing else: every other field a person wants
// comes from original or emit_fields.
func (r *rule) build(at int64, block []field, original json.RawMessage) string {
	var b []byte
	b = append(b, '{')
	b = appendField(b, "ts", jsonString(formatTime(at)))
	b = appendField(b, "kind", jsonString(derivedKind(r.typ)))
	b = appendField(b, r.typ, object(block))
	for _, f := range r.emitFields {
		b = appendField(b, f.key, f.value)
	}
	b = appendField(b, "original", original)
	b = append(b, '}')
	return string(b)
}

// object joins fields into a JSON object in the given order.
func object(fields []field) json.RawMessage {
	b := []byte{'{'}
	for _, f := range fields {
		b = appendField(b, f.key, f.value)
	}
	return append(b, '}')
}

func appendField(b []byte, key string, value json.RawMessage) []byte {
	if len(b) > 1 {
		b = append(b, ',')
	}
	b = append(b, jsonKey(key)...)
	b = append(b, ':')
	return append(b, value...)
}

func jsonString(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

func jsonInt(n int) json.RawMessage {
	return json.RawMessage(strconv.Itoa(n))
}
