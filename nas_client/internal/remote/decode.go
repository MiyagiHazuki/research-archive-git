package remote

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"unicode/utf8"

	"rag.local/client/internal/protocol"
)

// The wire structs are the field lists. Plain json.Unmarshal would accept
// missing keys, case variants, duplicate keys and null for a bool or integer.
// Only pointer fields and APIError.Details may contain null.
func decode(data []byte, out any) bool {
	if !utf8.Valid(data) || !json.Valid(data) {
		return false
	}
	return decodeObject(json.NewDecoder(bytes.NewReader(data)), out)
}

func decodeObject(d *json.Decoder, out any) bool {
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return false
	}
	v := reflect.ValueOf(out).Elem()
	fields := make(map[string]reflect.StructField, v.NumField())
	for i := 0; i < v.NumField(); i++ {
		field := v.Type().Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name != "-" {
			fields[name] = field
		}
	}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		field, found := fields[name]
		if err != nil || !ok || !found || !decodeField(d, v.FieldByIndex(field.Index)) {
			return false
		}
		delete(fields, name)
	}
	if _, err := d.Token(); err != nil {
		return false
	}
	for _, field := range fields {
		if !strings.HasSuffix(field.Tag.Get("json"), ",omitempty") {
			return false
		}
	}
	return true
}

func decodeField(d *json.Decoder, field reflect.Value) bool {
	switch dst := field.Addr().Interface().(type) {
	case *protocol.Chunking:
		return decodeObject(d, dst)
	case *[]protocol.Repo:
		start, err := d.Token()
		if err != nil || start != json.Delim('[') {
			return false
		}
		*dst = []protocol.Repo{}
		for d.More() {
			var repo protocol.Repo
			if len(*dst) >= protocol.MaxListLimit || !decodeObject(d, &repo) {
				return false
			}
			*dst = append(*dst, repo)
		}
		_, err = d.Token()
		return err == nil
	case *json.RawMessage:
		return d.Decode(dst) == nil && ((*dst)[0] == '{' || string(*dst) == "null")
	default:
		var raw json.RawMessage
		if d.Decode(&raw) != nil || field.Kind() != reflect.Pointer && string(raw) == "null" {
			return false
		}
		return json.Unmarshal(raw, dst) == nil
	}
}
