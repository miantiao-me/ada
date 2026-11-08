package ada

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
)

// Repeated keys keep their first position and take the latest value.
type orderedObject[T any] struct {
	values map[string]T
	order  []string
}

func (o *orderedObject[T]) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	start, err := decoder.Token()
	if err != nil {
		return err
	}
	if start == nil {
		*o = orderedObject[T]{}
		return nil
	}
	if start != json.Delim('{') {
		return errors.New("expected a JSON object")
	}
	if o.values == nil {
		o.values = make(map[string]T)
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		var value T
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		o.set(key.(string), value)
	}
	return nil
}

func (o *orderedObject[T]) set(name string, value T) {
	if o.values == nil {
		o.values = make(map[string]T)
	}
	if _, exists := o.values[name]; !exists {
		o.order = append(o.order, name)
	}
	o.values[name] = value
}

func (o orderedObject[T]) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, id := range o.order {
		if i > 0 {
			out.WriteByte(',')
		}
		name, _ := json.Marshal(id)
		body, err := json.Marshal(o.values[id])
		if err != nil {
			return nil, err
		}
		out.Write(name)
		out.WriteByte(':')
		out.Write(body)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func orderedKeys[V any](values map[string]V, order []string) []string {
	ids := make([]string, 0, len(values))
	for _, id := range order {
		if _, ok := values[id]; ok {
			ids = append(ids, id)
		}
	}
	if len(ids) == len(values) {
		return ids
	}
	remaining := maps.Clone(values)
	for _, id := range ids {
		delete(remaining, id)
	}
	return append(ids, slices.Sorted(maps.Keys(remaining))...)
}
