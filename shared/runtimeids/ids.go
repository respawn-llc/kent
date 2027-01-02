package runtimeids

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

type uuidv4Value struct {
	value uuid.UUID
}

func uuidv4ValueFromProto(raw string) (uuidv4Value, error) {
	value, err := uuid.Parse(raw)
	return uuidv4Value{value: value}, err
}

func parseUUIDv4Value(raw string, field string) (uuidv4Value, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return uuidv4Value{}, fmt.Errorf("%s is required", field)
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil {
		return uuidv4Value{}, fmt.Errorf("%s must be a UUID", field)
	}
	if parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 {
		return uuidv4Value{}, fmt.Errorf("%s must be a UUIDv4", field)
	}
	return uuidv4Value{value: parsed}, nil
}

func ValidateUUIDv4(raw string, field string) error {
	_, err := parseUUIDv4Value(raw, field)
	return err
}

// ParseCanonicalUUIDv4 accepts the exact UUIDv4 text form used by CLI
// selectors. Unlike internal ID validation, selector input cannot normalize
// whitespace or non-canonical UUID spellings.
func ParseCanonicalUUIDv4(raw string, field string) (uuid.UUID, error) {
	if strings.TrimSpace(raw) == "" {
		return uuid.Nil, fmt.Errorf("%s is required", field)
	}
	if strings.TrimSpace(raw) != raw {
		return uuid.Nil, fmt.Errorf("%s must not have leading or trailing whitespace", field)
	}
	parsed, err := uuid.Parse(raw)
	if err != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 || parsed.String() != raw {
		return uuid.Nil, fmt.Errorf("%s must be a UUIDv4", field)
	}
	return parsed, nil
}

func newUUIDv4Value() uuidv4Value {
	return uuidv4Value{value: uuid.New()}
}

func parseCanonicalUUIDv4Value(raw, field string) (uuidv4Value, error) {
	value, err := ParseCanonicalUUIDv4(raw, field)
	return uuidv4Value{value: value}, err
}

func (id uuidv4Value) marshalCanonicalText(field string) ([]byte, error) {
	if id.IsZero() {
		return nil, fmt.Errorf("%s is required", field)
	}
	return []byte(id.String()), nil
}

func (id *uuidv4Value) unmarshalCanonicalJSON(data []byte, field string) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	return id.unmarshalCanonicalText([]byte(raw), field)
}

func (id *uuidv4Value) unmarshalCanonicalText(text []byte, field string) error {
	parsed, err := parseCanonicalUUIDv4Value(string(text), field)
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

func (id uuidv4Value) blobValue(field string) (driver.Value, error) {
	if id.IsZero() {
		return nil, fmt.Errorf("%s is required", field)
	}
	return id.value[:], nil
}

func (id *uuidv4Value) scanBlob(src any, field string) error {
	raw, ok := src.([]byte)
	if !ok || len(raw) != len(uuid.Nil) {
		return fmt.Errorf("%s must be a 16-byte UUIDv4 BLOB", field)
	}
	parsed, err := uuid.FromBytes(raw)
	if err != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 {
		return fmt.Errorf("%s must be a non-zero UUIDv4 BLOB", field)
	}
	*id = uuidv4Value{value: parsed}
	return nil
}

func (id uuidv4Value) String() string {
	return id.value.String()
}

func (id uuidv4Value) IsZero() bool {
	return id.value == uuid.Nil
}

func (id uuidv4Value) MarshalJSON() ([]byte, error) {
	if id.IsZero() {
		return nil, fmt.Errorf("runtime UUID is required")
	}
	return json.Marshal(id.String())
}

func (id *uuidv4Value) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := parseUUIDv4Value(raw, "runtime UUID")
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}
