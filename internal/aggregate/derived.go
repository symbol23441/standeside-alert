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

// build joins one derived alert in a fixed field order: ts, src, kind, host,
// aggregate, type, then extra in the caller's order, then the rule's emit_fields
// in key order. Values are encoded with encoding/json so the line is valid JSON
// while the order stays the one the caller chose.
func (r *rule) build(at int64, host string, extra []field) string {
	var b []byte
	b = append(b, '{')
	b = appendField(b, "ts", jsonString(formatTime(at)))
	b = appendField(b, "src", jsonString("alert-dispatch"))
	b = appendField(b, "kind", jsonString(r.emitKind))
	b = appendField(b, "host", jsonString(host))
	b = appendField(b, "aggregate", jsonString(r.name))
	b = appendField(b, "type", jsonString(r.typ))
	for _, f := range extra {
		b = appendField(b, f.key, f.value)
	}
	for _, f := range r.emitFields {
		b = appendField(b, f.key, f.value)
	}
	b = append(b, '}')
	return string(b)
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
