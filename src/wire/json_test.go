package wire

import "testing"

func TestJSONValidation(t *testing.T) {
	for _, test := range []struct {
		input          string
		document, text bool
	}{
		{` {"a":[null,1e999999,true],"A":"\ud83d\udc69"} `, true, true},
		{`{"a":0,"\u0061":1}`, false, true},
		{`[{"x":1,"x":2}]`, false, true},
		{`["\ud800"]`, false, false},
		{`{"\udc00":1}`, false, false},
		{"\"\xff\"", false, false},
		{`"\\ud800"`, true, true},
		{``, false, false},
		{"null\n{}", false, false},
		{`{"x":}`, false, false},
	} {
		data := []byte(test.input)
		if document, text := ValidJSONDocument(data), ValidJSONText(data); document != test.document || text != test.text {
			t.Errorf("%q valid document=%t, text=%t, want %t, %t", test.input, document, text, test.document, test.text)
		}
	}
}
