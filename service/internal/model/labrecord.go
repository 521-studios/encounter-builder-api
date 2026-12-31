package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
)

// MaxLabRecord caps one creature's LabRecord, in bytes. monster-lab measured 67 KB for
// borrowing every part of the largest published creature.
const MaxLabRecord = 96 << 10

// checkLabRecords validates the records on creature rows and random tables' creatures, and
// clears any on other rows, so a stray one can't persist.
func (in *EncounterInput) checkLabRecords() error {
	for _, rows := range [][]MonsterEntry{in.Monsters, in.Hazards, in.Afflictions} {
		for i := range rows {
			rows[i].LabRecord = nil
		}
	}
	for _, c := range in.Challenges {
		if c.Monster != nil {
			c.Monster.LabRecord = nil
		}
	}
	for i, c := range in.Content {
		at := fmt.Sprintf("content[%d]", i)
		if c.Table != nil {
			for j, r := range c.Table.Rows {
				if r.Monster != nil && c.Type != ContentTable {
					r.Monster.LabRecord = nil
				}
				if err := r.Monster.checkLabRecord(fmt.Sprintf("%s.table.rows[%d]", at, j)); err != nil {
					return err
				}
			}
		}
		if c.Monster != nil && c.Type != ContentMonster {
			c.Monster.LabRecord = nil
		}
		if err := c.Monster.checkLabRecord(at); err != nil {
			return err
		}
	}
	return nil
}

// EB web's errors.js matches "lab_record is over".
func (m *MonsterEntry) checkLabRecord(at string) error {
	if m == nil {
		return nil
	}
	rec := bytes.TrimSpace(m.LabRecord)
	switch {
	case len(rec) == 0 || string(rec) == "null":
		m.LabRecord = nil
	case rec[0] != '{':
		return fmt.Errorf("%s: lab_record must be an object", at)
	case len(rec) > MaxLabRecord:
		return fmt.Errorf("%s: lab_record is over %d KB", at, MaxLabRecord>>10)
	}
	return nil
}

// DropStaleLabRecords clears a record the save left alone while changing the row's
// ref: reopening it would bring back the steps of the old creature. The GM's pronouns,
// initiative note and alignment sit in ref too (instance_overrides), but the record never
// holds those, so a change to them alone keeps it. A table's rows have no ids, so within one
// table the old row is any with the same record: stale when none of those had this creature.
func DropStaleLabRecords(prev, next *Encounter) {
	type rec struct{ item, record string }
	was := map[rec][]string{} // the creatures (madeKey) that had it
	eachLabRecord(prev, func(id string, m *MonsterEntry) {
		k := rec{id, recordKey(m.LabRecord)}
		was[k] = append(was[k], madeKey(m.Ref))
	})
	eachLabRecord(next, func(id string, m *MonsterEntry) {
		if made := was[rec{id, recordKey(m.LabRecord)}]; len(made) > 0 && !slices.Contains(made, madeKey(m.Ref)) {
			m.LabRecord = nil
		}
	})
}

// eachLabRecord calls fn for every creature with a record, with its content item's id.
func eachLabRecord(e *Encounter, fn func(id string, m *MonsterEntry)) {
	for _, c := range e.Content {
		rows := []*MonsterEntry{c.Monster}
		if c.Table != nil {
			for _, r := range c.Table.Rows {
				rows = append(rows, r.Monster)
			}
		}
		for _, m := range rows {
			if m != nil && len(m.LabRecord) > 0 {
				fn(c.ID, m)
			}
		}
	}
}

// recordKey is equal for records that are SameJSON.
func recordKey(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, _ := json.Marshal(dropEntryIDs(v)) // it came from JSON
	return string(b)
}

// madeKey is refKey for what the record makes: r without the GM's instance_overrides. The
// first of those turns a published creature's ref into {base, modifications, json}, so with
// no other modification it's that creature again.
func madeKey(r ContentRef) string {
	var mods []json.RawMessage
	for _, m := range r.Modifications {
		var o struct {
			Overrides json.RawMessage `json:"instance_overrides"`
		}
		if json.Unmarshal(m, &o) != nil || len(o.Overrides) == 0 {
			mods = append(mods, m)
		}
	}
	if len(mods) == 0 && r.Base != nil {
		return refKey(*r.Base)
	}
	r.Modifications = mods
	return refKey(r)
}

// SameJSON compares parsed values, so spacing, escapes, key order and added entry ids
// don't count.
func SameJSON(a, b json.RawMessage) bool {
	var va, vb any
	return json.Unmarshal(a, &va) == nil && json.Unmarshal(b, &vb) == nil && reflect.DeepEqual(dropEntryIDs(va), dropEntryIDs(vb))
}
