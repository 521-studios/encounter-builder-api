package model

// Clues (gql1.10; 521-architect, encounter-lifecycle-bridge.md "Clues"): a
// `clue` content row in the scene where it's found. After names the encounters
// that must happen first (soft references, like Precondition; never the clue's
// own scene, which readers ignore). A run ticks the clues found (Progress Found).
// Nothing here reaches the release or lets-roll.

// Clue is the payload of a `clue` content row.
type Clue struct {
	Name  string      `json:"name"`
	Text  string      `json:"text,omitempty"`
	Check *SkillCheck `json:"check,omitempty"` // a clue found by a roll
	After []string    `json:"after,omitempty"` // encounter ids
}
