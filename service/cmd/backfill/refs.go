package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	ambiguous = "ambiguous"
	entryGone = "the entry is gone"
	noMatch   = "no match"
)

// The entry types that each place in an encounter can name.
var (
	creatureTypes   = []string{"monsters", "npcs"}
	hazardTypes     = []string{"hazards", "weatherhazards"}
	afflictionTypes = []string{"curses", "diseases", "equipment"} // a poison is equipment
	itemTypes       = []string{"equipment", "weapons", "armor", "shields"}
	effectTypes     = slices.Concat(itemTypes, []string{"spells"}) // a rune or material, or a scroll's spell
	templateTypes   = []string{"monster_templates"}

	// under these keys, a plain game_id names one of these
	keyTypes = map[string][]string{
		"monsters": creatureTypes, "hazards": hazardTypes, "afflictions": afflictionTypes,
		"loadout": itemTypes, "treasure": itemTypes,
		"modifications": nil, // each says by its kind or its key
	}
	// a content row's "monster", by the row's type
	rowTypes = map[string][]string{"hazard": hazardTypes, "affliction": afflictionTypes}
	// a Monster Lab step's params, or a modification's, by its kind
	kindTypes = map[string][]string{
		"template": templateTypes, "equip": itemTypes, "unequip": itemTypes, "item_effect": effectTypes,
		"add": slices.Concat(creatureTypes, itemTypes), // from: who it's borrowed from, or a Strike's weapon
	}
	prefixTypes = map[string][]string{"template_": templateTypes, "effect_": effectTypes, "replacement_": {"spells"}}

	// copies of published JSON, or anything a GM typed: never changed
	snapshots = []string{"json", "item", "value"}
)

// left is a game_id that stays without an entry id, and where it is.
type left struct {
	path, name, gameID, reason string
	candidates                 []candidate
}

// result counts one encounter's ids. filled is how many this pass gave an entry id.
type result struct {
	had, filled int
	left        []left
}

// fill returns an encounter's JSON with each missing entry id that answers settle. With
// nothing to fill it returns b itself.
func fill(b json.RawMessage, answers map[string]answer) (json.RawMessage, result, error) {
	var res result
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // keep numbers exactly as stored
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return nil, res, err
	}
	res.walk(v, "", nil, answers)
	if res.filled == 0 {
		return b, res, nil
	}
	out, err := json.Marshal(v)
	return out, res, err
}

// walk fills v in place, at any depth outside a snapshot. types are what a plain game_id
// can name here; nil means the place doesn't say, so only a sole match fills it.
func (r *result) walk(v any, path string, types []string, answers map[string]answer) {
	switch v := v.(type) {
	case []any:
		for i, e := range v {
			r.walk(e, fmt.Sprintf("%s[%d]", path, i), types, answers)
		}
	case map[string]any:
		r.walkObject(v, path, types, answers)
	}
}

func (r *result) walkObject(obj map[string]any, path string, types []string, answers map[string]answer) {
	if kind, ok := obj["kind"].(string); ok {
		types = kindTypes[kind]
	}
	for _, k := range slices.Sorted(maps.Keys(obj)) { // sorted: the same report every run
		if slices.Contains(snapshots, k) {
			continue
		}
		at := strings.TrimPrefix(path+"."+k, ".")
		if s, ok := obj[k].(string); ok {
			r.fillID(obj, k, s, at, types, answers)
			continue
		}
		r.walk(obj[k], at, typesUnder(obj, k, types), answers)
	}
}

// typesUnder is what a plain game_id can name inside obj[key], where types is what one can
// name in obj.
func typesUnder(obj map[string]any, key string, types []string) []string {
	if key == "monster" {
		t, _ := obj["type"].(string)
		if by, ok := rowTypes[t]; ok {
			return by
		}
		return creatureTypes // a table's rows have no type
	}
	if by, ok := keyTypes[key]; ok {
		return by
	}
	return types
}

// fillID puts the entry id beside obj[key], if that's a game_id without one.
func (r *result) fillID(obj map[string]any, key, gameID, path string, types []string, answers map[string]answer) {
	prefix, ok := strings.CutSuffix(key, "game_id")
	if !ok || gameID == "" || (prefix != "" && !strings.HasSuffix(prefix, "_")) {
		return
	}
	if prefix != "" {
		types = prefixTypes[prefix]
	}
	if have, _ := obj[prefix+"entry_id"].(string); have != "" {
		r.had++
		return
	}
	if id := r.pick(path, nameIn(obj, prefix), gameID, types, answers); id != "" {
		obj[prefix+"entry_id"] = id
	}
}

// nameIn is what a ref calls its entry, for the report. A plain ref has no name.
func nameIn(obj map[string]any, prefix string) string {
	name, _ := obj[prefix+"name"].(string)
	return name
}

// pick returns the entry id for gameID, or "" after noting why there is none. The index
// settles an id that only one entry has; types choose between several.
func (r *result) pick(path, name, gameID string, types []string, answers map[string]answer) string {
	a := answers[gameID]
	id := a.EntryID
	if id == "" {
		id = choose(a.Candidates, types)
	}
	if id != "" {
		r.filled++
		return id
	}
	l := left{path: path, name: name, gameID: gameID, reason: noMatch, candidates: a.Candidates}
	if a.Gone {
		l.reason = entryGone
	} else if len(a.Candidates) > 0 {
		l.reason = ambiguous
	}
	r.left = append(r.left, l)
	return ""
}

// choose returns the one candidate that types allow, or "". Of an equipment and a weapon it
// takes the weapon, the record the API has always served for that id.
func choose(all []candidate, types []string) string {
	fit := slices.DeleteFunc(slices.Clone(all), func(c candidate) bool { return !slices.Contains(types, c.Type) })
	slices.SortFunc(fit, func(a, b candidate) int { return strings.Compare(b.Type, a.Type) }) // weapons before equipment
	if len(fit) == 1 || len(fit) == 2 && fit[0].Type == "weapons" && fit[1].Type == "equipment" {
		return fit[0].EntryID
	}
	return ""
}
