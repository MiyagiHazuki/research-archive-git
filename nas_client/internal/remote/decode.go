package remote

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"unicode/utf8"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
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
	case *protocol.Chunking, *protocol.Repo, *protocol.Descriptor, *protocol.CommitRecord:
		return decodeObject(d, dst)
	case *[]protocol.CommitRecord:
		return decodeList(d, dst)
	case *[]protocol.Descriptor:
		return decodeList(d, dst)
	case *[]protocol.Repo:
		return decodeList(d, dst)
	case *[]objectfmt.ID:
		return decodeList(d, dst)
	case *[]byte:
		return decodePayload(d, dst)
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

// Descriptor payloads must be padded standard Base64. A plain []byte
// unmarshal also accepts integer arrays, line breaks and loose pad bits.
func decodePayload(d *json.Decoder, dst *[]byte) bool {
	var text string
	if d.Decode(&text) != nil || text == "" || len(text) > base64.StdEncoding.EncodedLen(objectfmt.MaxPayloadBytes) || strings.ContainsAny(text, "\r\n") {
		return false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(text)
	if err != nil || len(raw) > objectfmt.MaxPayloadBytes {
		return false
	}
	*dst = raw
	return true
}

// Decode each element under the same null and shape rules as a required
// field. Unmarshalling a whole []objectfmt.ID would accept null as a zero ID.
func decodeList[T any](d *json.Decoder, dst *[]T) bool {
	start, err := d.Token()
	if err != nil || start != json.Delim('[') {
		return false
	}
	*dst = []T{}
	for d.More() {
		var item T
		if len(*dst) >= protocol.MaxListLimit || !decodeField(d, reflect.ValueOf(&item).Elem()) {
			return false
		}
		*dst = append(*dst, item)
	}
	_, err = d.Token()
	return err == nil
}
