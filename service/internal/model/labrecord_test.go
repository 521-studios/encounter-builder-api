package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckLabRecords(t *testing.T) {
	rec := json.RawMessage(`{"name":"Grik","steps":[]}`)
	row := func() *MonsterEntry { return &MonsterEntry{Count: 1, Ref: ContentRef{GameID: "m:1"}, LabRecord: rec} }
	in := EncounterInput{
		Name: "Den", Monsters: []MonsterEntry{*row()}, Hazards: []MonsterEntry{*row()}, Afflictions: []MonsterEntry{*row()},
		Challenges: []ChallengeItem{{Type: ChallengeMonster, Monster: row()}},
		Content: []ContentItem{
			{ID: "m", Type: ContentMonster, Monster: row()},
			{ID: "h", Type: ContentHazard, Monster: row()},
			{ID: "a", Type: ContentAffliction, Monster: row(), Table: &Table{Rows: []TableRow{{Monster: row()}}}},
			{ID: "t", Type: ContentTable, Table: &Table{Die: "d4", Rows: []TableRow{{Min: 1, Max: 4, Monster: row()}}}},
		},
	}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	if string(in.Content[0].Monster.LabRecord) != string(rec) {
		t.Fatalf("creature row lost its record: %s", in.Content[0].Monster.LabRecord)
	}
	if string(in.Content[3].Table.Rows[0].Monster.LabRecord) != string(rec) {
		t.Fatal("a table's creature lost its record")
	}
	in.Content[0].Monster.LabRecord, in.Content[3].Table.Rows[0].Monster.LabRecord = nil, nil
	if b, _ := json.Marshal(in); strings.Contains(string(b), "lab_record") {
		t.Fatalf("a record stayed on another kind of row: %s", b)
	}

	for name, c := range map[string]struct {
		rec  string
		ok   bool
		kept bool
	}{
		"null clears":   {"null", true, false},
		"not an object": {`["x"]`, false, false},
		"at the limit":  {`{"n":"` + strings.Repeat("a", MaxLabRecord-8) + `"}`, true, true},
		"over it":       {`{"n":"` + strings.Repeat("a", MaxLabRecord-7) + `"}`, false, false},
	} {
		m := row()
		m.LabRecord = json.RawMessage(c.rec)
		in := EncounterInput{Name: "Den", Content: []ContentItem{{ID: "m", Type: ContentMonster, Monster: m}}}
		if err := in.Validate(); (err == nil) != c.ok || (c.ok && (len(m.LabRecord) > 0) != c.kept) {
			t.Errorf("%s: err %v, kept %d bytes", name, err, len(m.LabRecord))
		}
		m = row()
		m.LabRecord = json.RawMessage(c.rec)
		in = EncounterInput{Name: "Den", Content: []ContentItem{{ID: "t", Type: ContentTable, Table: &Table{Rows: []TableRow{{}, {Monster: m}}}}}}
		if err := in.Validate(); (err == nil) != c.ok || (c.ok && (len(m.LabRecord) > 0) != c.kept) || (err != nil && !strings.HasPrefix(err.Error(), "content[0].table.rows[1]: lab_record ")) {
			t.Errorf("in a table, %s: err %v, kept %d bytes", name, err, len(m.LabRecord))
		}
	}
}

func TestDropStaleLabRecords(t *testing.T) {
	enc := func(ref, rec string) *Encounter {
		return &Encounter{Content: []ContentItem{{ID: "m", Type: ContentMonster, Monster: &MonsterEntry{Ref: ContentRef{GameID: ref}, LabRecord: json.RawMessage(rec)}}}}
	}
	for name, c := range map[string]struct {
		prev, next *Encounter
		kept       bool
	}{
		"nothing changed":           {enc("a", `{"steps":[1]}`), enc("a", `{"steps":[1]}`), true},
		"ref changed, record left":  {enc("a", `{"name":"<é/>","steps":[1]}`), enc("b", `{ "steps": [1], "name": "\u003c\u00e9\/>" }`), false},
		"both changed":              {enc("a", `{"steps":[1]}`), enc("b", `{"steps":[2]}`), true},
		"only a switched-off step":  {enc("a", `{"steps":[1]}`), enc("a", `{"steps":[2]}`), true},
		"first record, ref with it": {enc("a", ""), enc("b", `{"steps":[1]}`), true},
		"a new row":                 {&Encounter{}, enc("b", `{"steps":[1]}`), true},
	} {
		DropStaleLabRecords(c.prev, c.next)
		if got := len(c.next.Content[0].Monster.LabRecord) > 0; got != c.kept {
			t.Errorf("%s: kept = %v, want %v", name, got, c.kept)
		}
	}
}

// The GM's pronouns, initiative note and alignment sit in ref but not in the record.
func TestDropStaleLabRecords_IdentityOverrides(t *testing.T) {
	const (
		step  = `{"kind":"bonus","id":"A","v":1,"params":{}}`
		step2 = `{"kind":"bonus","id":"B","v":1,"params":{}}`
		she   = `{"instance_overrides":{"pronouns":"she/her"}}`
		he    = `{"instance_overrides":{"pronouns":"he/him"}}`
	)
	plain := ContentRef{GameID: "m:1", Version: "1.4"}
	made := func(json string, mods ...string) ContentRef {
		r := ContentRef{Base: &plain, JSON: []byte(json)}
		for _, m := range mods {
			r.Modifications = append(r.Modifications, []byte(m))
		}
		return r
	}
	row := func(ref ContentRef) *Encounter {
		return &Encounter{Content: []ContentItem{{ID: "a", Type: ContentMonster, Monster: &MonsterEntry{Ref: ref, LabRecord: []byte(`{"steps":[]}`)}}}}
	}
	for name, c := range map[string]struct {
		prev, next ContentRef
		kept       bool
	}{
		"added":                 {made(`{}`, step), made(`{}`, step, she), true},
		"changed":               {made(`{}`, step, she), made(`{}`, step, he), true},
		"added to a plain ref":  {plain, made(`{"name":"x"}`, she), true},
		"another step too":      {made(`{}`, step), made(`{}`, step2, she), false},
		"other json too":        {made(`{}`, step), made(`{"name":"x"}`, step, she), false},
		"another creature":      {plain, ContentRef{GameID: "m:2"}, false},
		"steps gone, overrides": {made(`{}`, step, she), made(`{}`, she), false},
	} {
		next := row(c.next)
		DropStaleLabRecords(row(c.prev), next)
		if got := len(next.Content[0].Monster.LabRecord) > 0; got != c.kept {
			t.Errorf("%s: kept = %v, want %v", name, got, c.kept)
		}
	}
}

// i8je: a table's rows have no ids, so the old row is found by its record.
func TestDropStaleLabRecords_Table(t *testing.T) {
	row := func(id, rec string, mods ...string) TableRow {
		m := &MonsterEntry{Ref: ContentRef{Base: &ContentRef{GameID: id}, JSON: []byte(`{"name":"` + id + `"}`)}, LabRecord: json.RawMessage(rec)}
		for _, x := range mods {
			m.Ref.Modifications = append(m.Ref.Modifications, []byte(x))
		}
		return TableRow{Monster: m}
	}
	const elite, weak = `{"steps":["elite"]}`, `{"steps":["weak"]}`
	text := TableRow{Text: "nothing"}
	for name, c := range map[string]struct {
		prev, next []TableRow
		kept       string // per next row: y, n, or - for no creature
	}{
		"two alike, one changed":  {[]TableRow{row("a", elite), row("a", elite)}, []TableRow{row("a", elite), row("b", elite)}, "yn"},
		"reordered":               {[]TableRow{row("a", elite), row("b", weak)}, []TableRow{row("b", weak), row("a", elite)}, "yy"},
		"one removed above":       {[]TableRow{text, row("a", elite), row("b", weak)}, []TableRow{row("a", elite), row("b", weak)}, "yy"},
		"copied":                  {[]TableRow{row("a", elite)}, []TableRow{row("a", elite), text, row("a", elite)}, "y-y"},
		"pronouns only":           {[]TableRow{row("a", elite)}, []TableRow{row("a", elite, `{"instance_overrides":{"pronouns":"she/her"}}`)}, "y"},
		"changed, and its record": {[]TableRow{row("a", elite)}, []TableRow{row("b", weak)}, "y"},
		"swapped creatures":       {[]TableRow{row("a", elite), row("b", weak)}, []TableRow{row("b", elite), row("a", weak)}, "nn"},
	} {
		table := func(id string, rows []TableRow) ContentItem {
			return ContentItem{ID: id, Type: ContentTable, Table: &Table{Rows: rows}}
		}
		next := &Encounter{Content: []ContentItem{table("t", c.next)}}
		// Another table with the same record and another creature has no say.
		DropStaleLabRecords(&Encounter{Content: []ContentItem{table("u", []TableRow{row("z", elite)}), table("t", c.prev)}}, next)
		got := ""
		for _, r := range next.Content[0].Table.Rows {
			switch {
			case r.Monster == nil:
				got += "-"
			case len(r.Monster.LabRecord) > 0:
				got += "y"
			default:
				got += "n"
			}
		}
		if got != c.kept {
			t.Errorf("%s: kept %s, want %s", name, got, c.kept)
		}
	}
}
