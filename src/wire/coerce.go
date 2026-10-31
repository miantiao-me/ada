package wire

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
)

const maxCoerceDepth = 16

type jsonKind uint8

const (
	kindString jsonKind = 1 << iota
	kindObject
	kindArray
	kindBoolean
	kindInteger
	kindNumber
	kindAny
)

// CoerceToolInput repairs JSON-encoded strings where the tool schema
// excludes strings. The original input is retained for conversation history.
func CoerceToolInput(input, schema Object) Object {
	if len(input) == 0 || len(schema) == 0 {
		return input
	}
	value, _ := (inputCoercion{root: schema}).children(input, schema, 0)
	return Obj(value)
}

type inputCoercion struct{ root Object }

var unescapePointer = strings.NewReplacer("~1", "/", "~0", "~")

func (c inputCoercion) deref(schema Object) Object {
	for range 8 {
		ref := Str(schema["$ref"])
		if ref == "" {
			return schema
		}
		path, ok := strings.CutPrefix(ref, "#/")
		if !ok {
			return nil
		}
		var node any = c.root
		for part := range strings.SplitSeq(path, "/") {
			key := unescapePointer.Replace(part)
			switch parent := node.(type) {
			case Object:
				node = parent[key]
			case []any:
				i, err := strconv.Atoi(key)
				if err != nil || i < 0 || i >= len(parent) {
					return nil
				}
				node = parent[i]
			default:
				return nil
			}
		}
		schema = Obj(node)
	}
	return nil
}

func namedKind(name string) jsonKind {
	switch name {
	case "string":
		return kindString
	case "object":
		return kindObject
	case "array":
		return kindArray
	case "boolean":
		return kindBoolean
	case "integer":
		return kindInteger
	case "number":
		return kindNumber
	case "null":
		return 0
	default:
		return kindAny
	}
}

func declaredKinds(value any) jsonKind {
	var kinds jsonKind
	switch types := value.(type) {
	case string:
		return namedKind(types)
	case []string:
		if len(types) == 0 {
			return kindAny
		}
		for _, item := range types {
			kinds |= namedKind(item)
		}
	case []any:
		if len(types) == 0 {
			return kindAny
		}
		for _, item := range types {
			kinds |= namedKind(Str(item))
		}
	default:
		return kindAny
	}
	return kinds
}

func (c inputCoercion) expected(schema Object, depth int) jsonKind {
	if depth >= maxCoerceDepth {
		return kindAny
	}
	schema = c.deref(schema)
	if schema == nil {
		return kindAny
	}
	if value, exists := schema["type"]; exists {
		return declaredKinds(value)
	}
	var kinds jsonKind
	constant, constrained := schema["const"]
	if _, ok := constant.(string); ok {
		kinds |= kindString
	}
	switch values := schema["enum"].(type) {
	case []string:
		if len(values) != 0 {
			kinds, constrained = kinds|kindString, true
		}
	case []any:
		if len(values) != 0 {
			constrained = true
		}
		for _, value := range values {
			if _, ok := value.(string); ok {
				kinds |= kindString
			}
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		for _, branch := range Arr(schema[key]) {
			kinds |= c.expected(Obj(branch), depth+1)
			constrained = true
		}
	}
	for _, branch := range Arr(schema["allOf"]) {
		options := c.expected(Obj(branch), depth+1)
		if options&kindAny == 0 {
			kinds |= options
			constrained = true
		} else {
			kinds |= options & kindString
		}
	}
	if !constrained {
		if Obj(schema["properties"]) != nil || Obj(schema["additionalProperties"]) != nil {
			kinds |= kindObject
		}
		if Obj(schema["items"]) != nil || Arr(schema["items"]) != nil || Arr(schema["prefixItems"]) != nil {
			kinds |= kindArray
		}
		if kinds&(kindObject|kindArray) == 0 {
			kinds |= kindAny
		}
	}
	return kinds
}

func convertJSONString(text string, kinds jsonKind) (any, bool) {
	text = strings.TrimSpace(text)
	if text == "" || kinds&(kindString|kindAny) != 0 || kinds == 0 {
		return nil, false
	}
	var value any
	if UnmarshalExact([]byte(text), &value) != nil {
		return nil, false
	}
	switch value.(type) {
	case Object:
		return value, kinds&kindObject != 0
	case []any:
		return value, kinds&kindArray != 0
	case bool:
		return value, kinds&kindBoolean != 0
	case json.Number:
		return value, kinds&kindNumber != 0 || kinds&kindInteger != 0 && !strings.ContainsAny(text, ".eE")
	default:
		return nil, false
	}
}

func (c inputCoercion) value(value any, schema Object, depth int) (any, bool) {
	if depth >= maxCoerceDepth || schema == nil {
		return value, false
	}
	converted := false
	if text, ok := value.(string); ok {
		if parsed, ok := convertJSONString(text, c.expected(schema, depth)); ok {
			value, converted = parsed, true
		}
	}
	out, changed := c.children(value, schema, depth)
	return out, changed || converted
}

func (c inputCoercion) children(value any, schema Object, depth int) (any, bool) {
	if depth >= maxCoerceDepth {
		return value, false
	}
	schema = c.deref(schema)
	if schema == nil {
		return value, false
	}
	var kind jsonKind
	changed := false
	switch values := value.(type) {
	case Object:
		kind = kindObject
		props, additional := Obj(schema["properties"]), Obj(schema["additionalProperties"])
		out := values
		for key, item := range values {
			field, explicit := props[key]
			if !explicit {
				field = additional
			}
			if next, ok := c.value(item, Obj(field), depth+1); ok {
				if !changed {
					out, changed = maps.Clone(values), true
				}
				out[key] = next
			}
		}
		value = out
	case []any:
		kind = kindArray
		prefix, tuple := Arr(schema["prefixItems"]), Arr(schema["items"])
		out := values
		for i, item := range values {
			field := Obj(schema["items"])
			if i < len(prefix) {
				field = Obj(prefix[i])
			} else if i < len(tuple) {
				field = Obj(tuple[i])
			}
			if next, ok := c.value(item, field, depth+1); ok {
				if !changed {
					out, changed = slices.Clone(values), true
				}
				out[i] = next
			}
		}
		value = out
	default:
		return value, false
	}
	for _, branch := range Arr(schema["allOf"]) {
		if next, ok := c.children(value, Obj(branch), depth+1); ok {
			value, changed = next, true
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		var selected Object
		for _, branch := range Arr(schema[key]) {
			branch := Obj(branch)
			if c.expected(branch, depth+1)&kind == 0 {
				continue
			}
			if selected != nil {
				selected = nil
				break
			}
			selected = branch
		}
		if selected != nil {
			if next, ok := c.children(value, selected, depth+1); ok {
				value, changed = next, true
			}
		}
	}
	return value, changed
}
