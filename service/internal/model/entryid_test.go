package model

import (
	"encoding/json"
	"fmt"
	"testing"
)

func parseRef(t *testing.T, s string) (r ContentRef) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// quck: a ref that only gained entry ids is the same ref, at every level.
func TestRefKey_IgnoresAddedEntryIDs(t *testing.T) {
	for name, c := range map[string]struct {
		a, b string
		same bool
	}{
		"added to a plain ref": {`{"game_id":"g","version":"1.4"}`, `{"entry_id":"e","game_id":"g","version":"1.4"}`, true},
		"added everywhere": {
			`{"base":{"game_id":"g"},"modifications":[{"effect_game_id":"r","grade":2},{"kind":"template","params":{"game_id":"t","swaps":[{"replacement_game_id":"s"}]}}],"json":{"name":"x"}}`,
			`{"base":{"entry_id":"e","game_id":"g"},"modifications":[{"effect_entry_id":"re","effect_game_id":"r","grade":2},{"kind":"template","params":{"entry_id":"te","game_id":"t","swaps":[{"replacement_entry_id":"se","replacement_game_id":"s"}]}}],"json":{"name":"x"}}`, true},
		"another entry":                {`{"entry_id":"e","game_id":"g"}`, `{"entry_id":"e","game_id":"h"}`, false},
		"another rune":                 {`{"base":{"game_id":"g"},"modifications":[{"effect_game_id":"r"}]}`, `{"base":{"game_id":"g"},"modifications":[{"effect_game_id":"q"}]}`, false},
		"two with only an entry_id":    {`{"entry_id":"e"}`, `{"entry_id":"f"}`, false},
		"two mods with only entry ids": {`{"base":{"game_id":"g"},"modifications":[{"effect_entry_id":"r"}]}`, `{"base":{"game_id":"g"},"modifications":[{"effect_entry_id":"q"}]}`, false},
	} {
		a, b := parseRef(t, c.a), parseRef(t, c.b)
		if got := refKey(a) == refKey(b); got != c.same {
			t.Errorf("%s: same = %v, want %v", name, got, c.same)
		}
		if after, _ := json.Marshal(b); string(after) != c.b {
			t.Errorf("%s: comparing changed the ref to %s", name, after)
		}
	}
}

// A save that only adds entry ids to a loadout adds no second treasure line, and keeps
// the creature's lab_record.
func TestSaveAddingEntryIDs(t *testing.T) {
	n := 0
	id := func() string { n++; return fmt.Sprint("g", n) }
	prev := gearEnc(1, LoadoutItem{Ref: ContentRef{GameID: "Weapons:1"}, Qty: 1})
	prev.Content[0].Monster.LabRecord = json.RawMessage(`{"base":{"game_id":"Monsters:1"},"steps":[]}`)
	next := gearEnc(1, LoadoutItem{Ref: ContentRef{EntryID: "e-sword", GameID: "Weapons:1"}, Qty: 1})
	next.Content[0].Monster.Ref.EntryID = "e-ogre"
	next.Content[0].Monster.LabRecord = prev.Content[0].Monster.LabRecord
	if AddGearLines(&prev, &next, id) {
		t.Errorf("added a line: %v", gearLines(next))
	}
	DropStaleLabRecords(&prev, &next)
	if len(next.Content[0].Monster.LabRecord) == 0 {
		t.Error("dropped the lab_record")
	}

	// Another creature, with ids added to the old record: still the old creature's record.
	next.Content[0].Monster.Ref = ContentRef{EntryID: "e-imp", GameID: "Monsters:2"}
	next.Content[0].Monster.LabRecord = json.RawMessage(`{"base":{"entry_id":"e-ogre","game_id":"Monsters:1"},"steps":[]}`)
	DropStaleLabRecords(&prev, &next)
	if len(next.Content[0].Monster.LabRecord) != 0 {
		t.Error("kept another creature's lab_record")
	}
}

func TestEntryIDAloneNamesContent(t *testing.T) {
	r := ContentRef{EntryID: "e"}
	if r.IsEmpty() || r.IsCustom() || r.CustomIncomplete() {
		t.Errorf("empty=%v custom=%v incomplete=%v, want all false", r.IsEmpty(), r.IsCustom(), r.CustomIncomplete())
	}
}
