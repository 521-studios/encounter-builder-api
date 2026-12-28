package model

import (
	"encoding/json"
	"strings"
	"testing"
)

// evzz: only a creature row in content keeps a picture. Its key is what the API checks,
// and a table's creature reaches lets-roll once rolled.
func TestValidate_KeepsImagesOnContentCreaturesOnly(t *testing.T) {
	m := func(key string) string {
		return `{"ref":{"game_id":"g"},"count":1,"adjustment":"none","image":{"key":"` + key + `","url":"https://evil.test/x.png"}}`
	}
	body := `{"name":"x","monsters":[` + m("no1") + `],"hazards":[` + m("no2") + `],"afflictions":[` + m("no3") + `],
		"challenges":[{"type":"monster","monster":` + m("no4") + `}],
		"content":[{"id":"a","type":"monster","monster":` + m("yes") + `},{"id":"h","type":"hazard","monster":` + m("no5") + `},
			{"id":"s","type":"markdown","markdown":{"text":""},"monster":` + m("no6") + `},
			{"id":"t","type":"table","table":{"rows":[{"id":"r","from":1,"to":1,"monster":` + m("no7") + `}]}}]}`
	var in EncounterInput
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		t.Fatal(err)
	}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(in)
	if s := string(out); strings.Count(s, `"key"`) != 1 || strings.Contains(s, "evil") || !strings.Contains(s, `"image":{"key":"yes"}`) {
		t.Fatalf("kept a stray image or url: %s", s)
	}
}
