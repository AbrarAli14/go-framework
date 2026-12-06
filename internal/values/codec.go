package values

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"strconv"
)

// encodeObject encodes attributes as a JSON object, in their order. A group
// is an object of its own.
func encodeObject(attrs []slog.Attr) (jsontext.Value, error) {
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	if err := writeObject(enc, attrs); err != nil {
		return nil, err
	}

	return bytes.TrimSpace(buf.Bytes()), nil
}

func writeObject(enc *jsontext.Encoder, attrs []slog.Attr) error {
	_ = enc.WriteToken(jsontext.BeginObject)
	for _, attr := range attrs {
		value := attr.Value.Resolve()
		_ = enc.WriteToken(jsontext.String(attr.Key))
		if value.Kind() == slog.KindGroup {
			if err := writeObject(enc, value.Group()); err != nil {
				return err
			}
			continue
		}

		if err := enc.WriteValue(encodeValue(value)); err != nil {
			return err
		}
	}

	return enc.WriteToken(jsontext.EndObject)
}

// encodeValue returns a value as JSON. A value that JSON can't encode, or
// can't encode as a log line shows it, such as a duration or an error, is
// its text, so a value added for the log lines never stops a dispatch.
func encodeValue(value slog.Value) jsontext.Value {
	if value.Kind() != slog.KindDuration {
		v := value.Any()
		if _, isErr := v.(error); !isErr {
			if raw, err := json.Marshal(v); err == nil {
				return raw
			}
		}
	}
	raw, _ := json.Marshal(value.String())

	return raw
}

// decodeObject reads a JSON object as attributes, in its order. A nested
// object is a group, a whole number an int64, or a uint64 beyond an int64's
// range, and an array a []any.
func decodeObject(dec *jsontext.Decoder) ([]slog.Attr, error) {
	if token, err := dec.ReadToken(); err != nil {
		return nil, err
	} else if token.Kind() != '{' {
		return nil, fmt.Errorf("context values are a JSON %s, not an object", token.Kind())
	}

	var attrs []slog.Attr
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		key := name.String()
		value, err := decodeValue(dec)
		if err != nil {
			return nil, err
		}
		attrs = append(attrs, slog.Attr{Key: key, Value: value})
	}
	_, err := dec.ReadToken()

	return attrs, err
}

func decodeValue(dec *jsontext.Decoder) (slog.Value, error) {
	if dec.PeekKind() == '{' {
		attrs, err := decodeObject(dec)

		return slog.GroupValue(attrs...), err
	}

	raw, err := dec.ReadValue()
	if err != nil {
		return slog.Value{}, err
	}
	if raw.Kind() == '0' {
		if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
			return slog.Int64Value(n), nil
		}
		if n, err := strconv.ParseUint(string(raw), 10, 64); err == nil {
			return slog.Uint64Value(n), nil
		}
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return slog.Value{}, err
	}

	return slog.AnyValue(value), nil
}
