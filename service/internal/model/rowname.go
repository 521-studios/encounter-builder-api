package model

import (
	"encoding/json"
	"slices"
	"strings"
)

// RowName is the title of a changed or custom creature, before any nickname: the name
// Monster Lab gave it, else its book name behind its template words ("Elite Goblin
// Warrior"). "" when its json has no name. Keep in step with EB-web's rowName
// (creatureHeader.js).
func (m *MonsterEntry) RowName() string {
	var own struct {
		Name      string `json:"name"`
		StatBlock struct {
			Name string `json:"name"`
		} `json:"stat_block"`
	}
	_ = json.Unmarshal(m.Ref.JSON, &own)
	name := own.Name
	if name == "" {
		name = own.StatBlock.Name
	}
	var words []string
	named := m.Ref.Base == nil // or by a Mod that sets /name
	for _, raw := range m.Ref.Modifications {
		var mod struct {
			TemplateName string `json:"template_name"`
			Kind         string `json:"kind"`
			Params       struct {
				Name   string `json:"name"`
				Target string `json:"target"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &mod)
		named = named || mod.Kind == "set" && mod.Params.Target == "/name"
		word := mod.TemplateName
		if word == "" && mod.Kind == "template" {
			word = mod.Params.Name
		}
		word = strings.TrimSpace(word)
		if word != "" && !slices.ContainsFunc(words, func(w string) bool { return strings.EqualFold(w, word) }) {
			words = append(words, word)
		}
	}
	// A row changed in EB's own editor (it has a lab_record) keeps its book's name until the GM names it.
	if name == "" || len(words) == 0 || m.Ref.FromMonsterLab() && (len(m.LabRecord) == 0 || named) {
		return name
	}
	// Drop the words the name already leads with, then put them all back in order.
	for hit := true; hit; {
		hit = false
		for _, w := range words {
			if n := len(w) + 1; len(name) > n && strings.EqualFold(name[:n], w+" ") {
				name, hit = name[n:], true
			}
		}
	}
	slices.SortStableFunc(words, func(a, b string) int { return adjustmentFirst(a) - adjustmentFirst(b) })
	return strings.Join(append(words, name), " ")
}

func adjustmentFirst(word string) int {
	if strings.EqualFold(word, "elite") || strings.EqualFold(word, "weak") {
		return 0
	}
	return 1
}
