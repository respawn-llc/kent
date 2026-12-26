package jsoncontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	validator "github.com/santhosh-tekuri/jsonschema/v6"
)

type Value struct {
	value any
}

type NamedValue struct {
	Name  string
	Value Value
}

func DecodeValue(raw []byte) (Value, error) {
	value, err := validator.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return Value{}, err
	}
	return Value{value: value}, nil
}

func (v Value) Field(name string) (Value, bool) {
	object, ok := v.value.(map[string]any)
	if !ok {
		return Value{}, false
	}
	value, ok := object[name]
	if !ok {
		return Value{}, false
	}
	return Value{value: value}, true
}

func (v Value) ObjectFields() ([]NamedValue, error) {
	object, ok := v.value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("JSON value is not an object")
	}
	names := slices.Sorted(maps.Keys(object))
	fields := make([]NamedValue, 0, len(names))
	for _, name := range names {
		fields = append(fields, NamedValue{
			Name:  name,
			Value: Value{value: object[name]},
		})
	}
	return fields, nil
}

func (v Value) WithStringField(name string, value string) (Value, error) {
	object, ok := v.value.(map[string]any)
	if !ok {
		return Value{}, fmt.Errorf("JSON value is not an object")
	}
	updated := maps.Clone(object)
	updated[name] = value
	return Value{value: updated}, nil
}

type ObjectField struct {
	Name    string
	Aliases []string
}

type ObjectFieldMatcher func(name string) (canonical string, priority int, ok bool)

// ObjectFieldSelection identifies the source key selected for a projected field.
type ObjectFieldSelection struct {
	SourceName string
	Priority   int
	// Conflicting reports distinct values among equally ranked source keys.
	Conflicting bool
}

func (v Value) ProjectObjectWithMatcher(
	fields []string,
	matcher ObjectFieldMatcher,
	selectedCanonicalField *string,
) (Value, *ObjectFieldSelection, error) {
	source, ok := v.value.(map[string]any)
	if !ok {
		return Value{}, nil, fmt.Errorf("JSON value is not an object")
	}
	allowed := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		allowed[field] = struct{}{}
	}
	projected := make(map[string]any, len(fields))
	priorities := make(map[string]int, len(fields))
	var selection *ObjectFieldSelection
	for name, value := range source {
		canonical, priority, matched := matcher(name)
		if !matched {
			continue
		}
		if _, allowed := allowed[canonical]; !allowed {
			continue
		}
		if previous, exists := priorities[canonical]; exists && previous <= priority {
			if previous == priority && selectedCanonicalField != nil &&
				canonical == *selectedCanonicalField && selection != nil {
				equal, err := equalJSONValues(projected[canonical], value)
				if err != nil {
					return Value{}, nil, fmt.Errorf("compare projected field %q: %w", canonical, err)
				}
				if !equal {
					selection.Conflicting = true
				}
			}
			continue
		}
		projected[canonical] = value
		priorities[canonical] = priority
		if selectedCanonicalField != nil && canonical == *selectedCanonicalField {
			selection = &ObjectFieldSelection{SourceName: name, Priority: priority}
		}
	}
	return Value{value: projected}, selection, nil
}

func equalJSONValues(left, right any) (bool, error) {
	leftJSON, err := json.Marshal(left)
	if err != nil {
		return false, err
	}
	rightJSON, err := json.Marshal(right)
	if err != nil {
		return false, err
	}
	return bytes.Equal(leftJSON, rightJSON), nil
}

func (v Value) ProjectObject(fields []ObjectField) (Value, error) {
	source, ok := v.value.(map[string]any)
	if !ok {
		return Value{}, fmt.Errorf("JSON value is not an object")
	}
	projected := make(map[string]any, len(fields))
	for _, field := range fields {
		value, present := source[field.Name]
		if !present {
			for _, alias := range field.Aliases {
				value, present = source[alias]
				if present {
					break
				}
			}
		}
		if present {
			projected[field.Name] = value
		}
	}
	return Value{value: projected}, nil
}

func (v Value) String() (string, bool) {
	value, ok := v.value.(string)
	return value, ok
}

func (v Value) Bool() (bool, bool) {
	value, ok := v.value.(bool)
	return value, ok
}

func (v Value) NumberText() (string, bool) {
	value, ok := v.value.(json.Number)
	if !ok {
		return "", false
	}
	return value.String(), true
}

func (v Value) Int() (int, bool) {
	text, ok := v.NumberText()
	if !ok {
		return 0, false
	}
	value, err := strconv.Atoi(text)
	return value, err == nil
}

func (v Value) ArrayItems() ([]Value, error) {
	values, ok := v.value.([]any)
	if !ok {
		return nil, fmt.Errorf("JSON value is not an array")
	}
	items := make([]Value, len(values))
	for index, value := range values {
		items[index] = Value{value: value}
	}
	return items, nil
}

func (v Value) IsNull() bool {
	return v.value == nil
}

func (v Value) CompactJSON() ([]byte, error) {
	return json.Marshal(v.value)
}
