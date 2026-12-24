package model

import "fmt"

// Objects (28se): a `object` content row for a stated interactive object that
// isn't a creature, hazard or affliction, e.g. a throne with AC 10, Hardness 2,
// HP 3 that collapses when broken. Recorded only: no XP, never released or
// pushed to lets-roll.

// Object is the payload of an `object` content row. A nil stat is unset; 0 is a
// printed value (6lh0: a fragile object's Hardness 0). Rows stored before 6lh0
// never held a 0 (it was the unset value and omitted), so they read the same.
type Object struct {
	Name     string `json:"name"`
	AC       *int   `json:"ac,omitempty"`
	Hardness *int   `json:"hardness,omitempty"`
	HP       *int   `json:"hp,omitempty"`
	BT       *int   `json:"bt,omitempty"`   // Broken Threshold
	Text     string `json:"text,omitempty"` // markdown: what it is, what breaking it does
}

func validateObjectPayload(o *Object, at string) error {
	for _, v := range []*int{o.AC, o.Hardness, o.HP, o.BT} {
		if v != nil && *v < 0 {
			return fmt.Errorf("%s: object stats must be >= 0", at)
		}
	}
	return nil
}
