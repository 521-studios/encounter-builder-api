package model

import (
	"encoding/json"
	"testing"
)

// ng97m: the same cases as EB-web's creatureHeader.test.js, on a ref that carries its json.
func TestRowName(t *testing.T) {
	for _, c := range []struct{ why, row, want string }{
		{"Elite from EB's editor", `{"lab_record":{"steps":[]},"ref":{"base":{"game_id":"g"},"modifications":[{"kind":"bonus","params":{}},{"kind":"template","params":{"name":"Elite"}}],"json":{"name":"Goblin Warrior"}}}`, "Elite Goblin Warrior"},
		{"named by the GM in the Lab", `{"lab_record":{"steps":[]},"ref":{"base":{"game_id":"g"},"modifications":[{"kind":"template","params":{"name":"Elite"}},{"kind":"set","params":{"target":"/name","value":"Grub"}}],"json":{"name":"Grub"}}}`, "Grub"},
		{"handed over from the Lab", `{"ref":{"base":{"game_id":"g"},"modifications":[{"kind":"template","params":{"name":"Zombie"}}],"json":{"name":"Rotting Ogre Captain"}}}`, "Rotting Ogre Captain"},
		{"homebrew changed in EB", `{"lab_record":{"steps":[]},"ref":{"json":{"name":"Elite Bog Thing","lab":{"id":"c1"}}}}`, "Elite Bog Thing"},
		{"adjustment first, then as applied, repeats once", `{"ref":{"base":{"game_id":"g"},"modifications":[{"template_name":"Zombie"},{"template_name":"Winged"},{"template_name":"Elite"},{"template_name":"elite"},{"instance_overrides":{"ac":2}}],"json":{"name":"Ogre"}}}`, "Elite Zombie Winged Ogre"},
		{"words already in the name", `{"ref":{"base":{"game_id":"g"},"modifications":[{"template_name":"Zombie"},{"template_name":"Elite"}],"json":{"name":"Zombie Elite Ogre"}}}`, "Elite Zombie Ogre"},
		{"overrides only", `{"ref":{"base":{"game_id":"g"},"modifications":[{"instance_overrides":{"ac":2}}],"json":{"name":"Guard"}}}`, "Guard"},
		{"name in the stat block", `{"ref":{"json":{"stat_block":{"name":"Mud Wight"}}}}`, "Mud Wight"},
		{"no name", `{"ref":{"base":{"game_id":"g"},"modifications":[{"template_name":"Elite"}],"json":{}}}`, ""},
	} {
		var m MonsterEntry
		if err := json.Unmarshal([]byte(c.row), &m); err != nil {
			t.Fatal(c.why, err)
		}
		if got := m.RowName(); got != c.want {
			t.Errorf("%s: RowName = %q, want %q", c.why, got, c.want)
		}
	}
}
