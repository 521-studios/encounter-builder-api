package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
)

// MaxLabRecord caps one creature's LabRecord, in bytes. monster-lab measured 67 KB for
// borrowing every part of the largest published creature.
const MaxLabRecord = 96 << 10

// checkLabRecords validates the records on creature rows and clears any on other
// rows, so a stray one can't persist.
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
		if c.Table != nil {
			for _, r := range c.Table.Rows {
				if r.Monster != nil {
					r.Monster.LabRecord = nil
				}
			}
		}
		if c.Monster == nil {
			continue
		}
		rec := bytes.TrimSpace(c.Monster.LabRecord)
		switch {
		case c.Type != ContentMonster || len(rec) == 0 || string(rec) == "null":
			c.Monster.LabRecord = nil
		case rec[0] != '{':
			return fmt.Errorf("content[%d]: lab_record must be an object", i)
		case len(rec) > MaxLabRecord:
			return fmt.Errorf("content[%d]: lab_record is over %d KB", i, MaxLabRecord>>10)
		}
	}
	return nil
}

// DropStaleLabRecords clears a record the save left alone while changing the row's
// ref: reopening it would bring back the steps of the old creature. The GM's pronouns,
// initiative note and alignment sit in ref too (instance_overrides), but the record never
// holds those, so a change to them alone keeps it.
func DropStaleLabRecords(prev, next *Encounter) {
	was := map[string]*MonsterEntry{}
	for _, c := range prev.Content {
		if c.Monster != nil && len(c.Monster.LabRecord) > 0 {
			was[c.ID] = c.Monster
		}
	}
	for _, c := range next.Content {
		if c.Monster == nil || len(c.Monster.LabRecord) == 0 {
			continue
		}
		if p := was[c.ID]; p != nil && madeKey(p.Ref) != madeKey(c.Monster.Ref) && SameJSON(p.LabRecord, c.Monster.LabRecord) {
			c.Monster.LabRecord = nil
		}
	}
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
