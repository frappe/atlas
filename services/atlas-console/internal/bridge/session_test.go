package bridge

import (
	"encoding/json"
	"testing"
)

func TestParseResizeKeepsTheTerminalSizeInRange(t *testing.T) {
	cases := map[string]string{
		`{"resize":{"cols":120,"rows":40}}`:       `{"resize":{"cols":120,"rows":40}}`,
		`{"resize":{"cols":0,"rows":-5}}`:         `{"resize":{"cols":1,"rows":1}}`,
		`{"resize":{"cols":70000,"rows":1001}}`:   `{"resize":{"cols":1000,"rows":1000}}`,
		`{"resize":{"cols":80,"rows":24},"x":[]}`: `{"resize":{"cols":80,"rows":24}}`,
	}

	for input, want := range cases {
		got, err := parseResize([]byte(input))
		if err != nil || string(got) != want {
			t.Errorf("parseResize(%s) = %s, %v, want %s", input, got, err, want)
		}
	}
}

func FuzzParseResize(f *testing.F) {
	f.Add([]byte(`{"resize":{"cols":120,"rows":40}}`))
	f.Add([]byte(`{"resize":null}`))
	f.Add([]byte(`[]`))

	f.Fuzz(func(t *testing.T, input []byte) {
		output, err := parseResize(input)
		if err != nil {
			return
		}

		var message map[string]map[string]int
		if err := json.Unmarshal(output, &message); err != nil {
			t.Fatalf("Metal cannot read %s: %v", output, err)
		}
		for name, value := range message["resize"] {
			if value < 1 || value > 1000 {
				t.Fatalf("%s is %d for the input %s", name, value, input)
			}
		}
	})
}
