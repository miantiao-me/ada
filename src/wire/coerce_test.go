package wire

import "testing"

func TestCoerceToolInputUsesNestedSchemasAndLeavesStrings(t *testing.T) {
	schema := Parse(`{
	  "type":"object",
	  "$defs":{
	    "options/item":{"properties":{"label":{"type":"string"},"count":{"type":"integer"},"flags":{"type":"array","items":{"type":"boolean"}}}},
	    "cycle":{"$ref":"#/$defs/cycle"}
	  },
	  "properties":{
	    "filter":{"anyOf":[{"$ref":"#/$defs/options~1item"},{"type":"null"}]},
	    "groups":{"additionalProperties":{"type":"array","items":{"type":"integer"}}},
	    "tuple":{"type":"array","prefixItems":[{"type":"boolean"},{"type":"string"}],"items":{"type":"number"}},
	    "legacy":{"items":[{"type":"boolean"},{"type":"integer"}]},
	    "enabled":{"allOf":[{"type":"boolean"},{"description":"metadata"}]},
	    "nullable":{"type":["boolean","null"]},
	    "literal":{"type":["object","string"]},
	    "unknown":{"anyOf":[{"type":"object"},{}]},
	    "ambiguous":{"oneOf":[{"type":"object","properties":{"count":{"type":"integer"}}},{"type":"object","properties":{"count":{"type":"string"}}}]},
	    "integer":{"type":"integer"},
	    "malformed":{"type":"object"},
	    "cycle":{"$ref":"#/$defs/cycle"}
	  }
	}`)
	input := Parse(`{
	  "filter":"{\"label\":\"12\",\"count\":\"12\",\"flags\":\"[\\\"false\\\",true]\"}",
	  "groups":{"eng":"[\"2\",3,9007199254740993]"},
	  "tuple":"[\"false\",\"23\",\"2.5\"]",
	  "legacy":["true","9"],
	  "enabled":"true",
	  "nullable":"null",
	  "literal":"{\"kept\":true}",
	  "unknown":"{\"kept\":true}",
	  "ambiguous":{"count":"11"},
	  "integer":"1.5",
	  "malformed":"{broken}",
	  "cycle":"{}"
	}`)
	want := ParseExact([]byte(`{
	  "filter":{"label":"12","count":12,"flags":[false,true]},
	  "groups":{"eng":[2,3,9007199254740993]},
	  "tuple":[false,"23",2.5],
	  "legacy":[true,9],
	  "enabled":true,
	  "nullable":"null",
	  "literal":"{\"kept\":true}",
	  "unknown":"{\"kept\":true}",
	  "ambiguous":{"count":"11"},
	  "integer":"1.5",
	  "malformed":"{broken}",
	  "cycle":"{}"
	}`))
	original := JSON(input)
	got := CoerceToolInput(input, schema)
	if got, want := JSON(got), JSON(want); got != want {
		t.Fatalf("input = %s, want %s", got, want)
	}
	if JSON(input) != original {
		t.Fatalf("conversation history input was mutated: %s", JSON(input))
	}
}
