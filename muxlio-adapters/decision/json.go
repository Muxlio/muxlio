package decision

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

const (
	MaxJSONBytes = adapter.MaxCaptureBytes
	MaxJSONDepth = 64
)

// Match complete surrogate pairs before lone surrogates, consuming escaped
// backslashes so literal text such as "\\ud800" remains valid.
var unicodeEscape = regexp.MustCompile(`\\(?:u[dD][89aAbB][0-9a-fA-F]{2}\\u[dD][cCdDeEfF][0-9a-fA-F]{2}|u[dD][89a-fA-F][0-9a-fA-F]{2}|.)`)

// ValidateJSON checks the raw wire data before map decoding can hide duplicates.
func ValidateJSON(raw []byte) error {
	if len(raw) > MaxJSONBytes {
		return fmt.Errorf("decision JSON exceeds %d bytes", MaxJSONBytes)
	}
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return fmt.Errorf("invalid decision JSON document")
	}
	if bytes.Contains(raw, []byte(`\u`)) {
		for remaining := raw; ; {
			match := unicodeEscape.FindIndex(remaining)
			if match == nil {
				break
			}
			if match[1]-match[0] == 6 {
				return fmt.Errorf("decision JSON contains an unpaired surrogate")
			}
			remaining = remaining[match[1]:]
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return scanValue(decoder, 0)
}

func scanValue(decoder *json.Decoder, depth int) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token := token.(type) {
	case json.Number:
		if _, err := token.Float64(); err != nil {
			return fmt.Errorf("decision JSON number exceeds finite range")
		}
	case json.Delim:
		if depth >= MaxJSONDepth {
			return fmt.Errorf("decision JSON exceeds %d levels", MaxJSONDepth)
		}
		keys := make(map[string]struct{})
		for decoder.More() {
			if token == '{' {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name := key.(string) // json.Valid checked the object grammar.
				if _, exists := keys[name]; exists {
					return fmt.Errorf("decision JSON contains a duplicate object key")
				}
				keys[name] = struct{}{}
			}
			if err := scanValue(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	}
	return nil
}

func readJSON(reader io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, MaxJSONBytes+1))
	if err != nil {
		return nil, fmt.Errorf("could not read decision JSON")
	}
	if err := ValidateJSON(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

type object map[string]json.RawMessage

func decodeObject(raw []byte) (object, bool) {
	var fields object
	err := contract.DecodeJSON(raw, &fields)
	return fields, err == nil && fields != nil
}

func hasOnly(fields object, names ...string) bool {
	for field := range fields {
		found := false
		for _, name := range names {
			if name == field {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func nonblank(raw json.RawMessage) (string, bool) {
	var value string
	err := json.Unmarshal(raw, &value)
	return value, err == nil && strings.TrimSpace(value) != ""
}

func stringMap(raw json.RawMessage) (map[string]string, bool) {
	fields, ok := decodeObject(raw)
	if !ok {
		return nil, false
	}
	values := make(map[string]string, len(fields))
	for key, field := range fields {
		value, ok := nonblank(field)
		if !ok || strings.TrimSpace(key) == "" {
			return nil, false
		}
		values[key] = value
	}
	return values, true
}
