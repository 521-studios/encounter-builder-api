package model

import (
	"encoding/json"
	"strings"
	"testing"
)

// 3qik: every list that stores a creature-shaped row keeps complexity on a hazard
// (simple or complex only) and drops it anywhere else.
func TestValidate_ComplexityOnEveryPath(t *testing.T) {
	const row = `{"count":1,"ref":{"game_id":"x"},"complexity":"VALUE"}`
	for _, tc := range []struct {
		name, body string
		hazard     bool
	}{
		{"monsters", `"monsters":[ROW]`, false},
		{"hazards", `"hazards":[ROW]`, true},
		{"afflictions", `"afflictions":[ROW]`, false},
		{"challenge monster", `"challenges":[{"type":"monster","monster":ROW}]`, false},
		{"challenge hazard", `"challenges":[{"type":"hazard","monster":ROW}]`, true},
		{"challenge affliction", `"challenges":[{"type":"affliction","monster":ROW}]`, false},
		{"content monster", `"content":[{"type":"monster","monster":ROW}]`, false},
		{"content hazard", `"content":[{"type":"hazard","monster":ROW}]`, true},
		{"content affliction", `"content":[{"type":"affliction","monster":ROW}]`, false},
		{"table row", `"content":[{"type":"table","table":{"rows":[{"monster":ROW}]}}]`, false},
	} {
		validate := func(value string) (string, error) {
			var in EncounterInput
			body := `{"name":"n",` + strings.ReplaceAll(strings.ReplaceAll(tc.body, "ROW", row), "VALUE", value) + `}`
			if err := json.Unmarshal([]byte(body), &in); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			err := in.Validate()
			out, _ := json.Marshal(in)
			return string(out), err
		}
		out, err := validate("simple")
		if err != nil {
			t.Errorf("%s: simple refused: %v", tc.name, err)
		}
		if kept := strings.Contains(out, `"complexity":"simple"`); kept != tc.hazard {
			t.Errorf("%s: complexity kept = %v, want %v", tc.name, kept, tc.hazard)
		}
		if _, err := validate("tricky"); (err != nil) != tc.hazard {
			t.Errorf("%s: bad value error = %v, want an error: %v", tc.name, err, tc.hazard)
		}
	}
}
