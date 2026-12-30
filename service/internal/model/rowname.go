package model

import (
	"cmp"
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
	_ = json.Unmarshal(m.Ref.JSON, &own) // unreadable is "no name"
	name := cmp.Or(own.Name, own.StatBlock.Name)
	words, named := templateWords(m.Ref.Modifications)
	// A row changed in EB's own editor (it has a lab_record) keeps its book's name until the GM names it.
	if m.Ref.FromMonsterLab() && (len(m.LabRecord) == 0 || m.Ref.Base == nil || named) {
		return name
	}
	return withTemplates(name, words)
}

// templateWords lists the applied templates' names, Elite or Weak first, then in the order
// applied, each once; named says a Mod sets the creature's name.
func templateWords(mods []json.RawMessage) (words []string, named bool) {
	for _, raw := range mods {
		var mod struct {
			TemplateName string `json:"template_name"`
			Kind         string `json:"kind"`
			Params       struct {
				Name   string `json:"name"`
				Target string `json:"target"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &mod) // an unreadable Mod adds no word
		if mod.Kind == "set" && mod.Params.Target == "/name" {
			named = true
		}
		if mod.Kind != "template" {
			mod.Params.Name = ""
		}
		word := strings.TrimSpace(cmp.Or(mod.TemplateName, mod.Params.Name))
		if word != "" && !slices.ContainsFunc(words, func(w string) bool { return strings.EqualFold(w, word) }) {
			words = append(words, word)
		}
	}
	slices.SortStableFunc(words, func(a, b string) int { return adjustmentFirst(a) - adjustmentFirst(b) })
	return words, named
}

func adjustmentFirst(word string) int {
	if strings.EqualFold(word, "elite") || strings.EqualFold(word, "weak") {
		return 0
	}
	return 1
}

// withTemplates puts words before name, dropping those it already leads with.
func withTemplates(name string, words []string) string {
	if name == "" {
		return ""
	}
	leads := func(w string) bool { return len(name) > len(w) && strings.EqualFold(name[:len(w)+1], w+" ") }
	for i := slices.IndexFunc(words, leads); i >= 0; i = slices.IndexFunc(words, leads) {
		name = name[len(words[i])+1:]
	}
	return strings.Join(append(words, name), " ")
}
