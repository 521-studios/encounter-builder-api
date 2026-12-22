package model

import (
	"fmt"
	"maps"
)

// Subsystems (gql1.6; 521-architect, encounter-lifecycle-bridge.md "Subsystems"):
// a `subsystem` content row records a point-based subsystem (chase, victory
// points, influence, research...) as printed: obstacles, points per degree,
// thresholds. EB records it, never runs it: a run keeps a display-only tally
// (Progress Points), and what a threshold earns is a reward row with if_resolved.

// Subsystem is the payload of a `subsystem` content row.
type Subsystem struct {
	Kind       string               `json:"kind,omitempty"` // free text: chase, influence, ...
	Name       string               `json:"name"`
	Text       string               `json:"text,omitempty"` // markdown rules summary
	Degrees    *DegreePoints        `json:"degrees,omitempty"`
	Obstacles  []SubsystemObstacle  `json:"obstacles,omitempty"`
	Thresholds []SubsystemThreshold `json:"thresholds,omitempty"` // stored as typed
}

// DegreePoints is the points a check earns per degree of success; may be negative.
type DegreePoints struct {
	CritSuccess *int `json:"critical_success,omitempty"`
	Success     *int `json:"success,omitempty"`
	Failure     *int `json:"failure,omitempty"`
	CritFailure *int `json:"critical_failure,omitempty"`
}

// SubsystemObstacle is one obstacle (or influence skill, library section...):
// the checks that work on it and, for a chase, the points it takes to clear.
type SubsystemObstacle struct {
	Name   string        `json:"name"`
	Text   string        `json:"text,omitempty"`
	Checks []SkillOption `json:"checks,omitempty"`
	Points int           `json:"points,omitempty"`
}

// SubsystemThreshold is a printed "at N points" outcome.
type SubsystemThreshold struct {
	Points int    `json:"points"`
	Text   string `json:"text,omitempty"`
}

func validateSubsystemPayload(s *Subsystem, at string) error {
	for i, o := range s.Obstacles {
		if o.Points < 0 {
			return fmt.Errorf("%s.subsystem.obstacles[%d]: points must be >= 0", at, i)
		}
		for j, c := range o.Checks {
			if c.DC < 0 {
				return fmt.Errorf("%s.subsystem.obstacles[%d].checks[%d]: dc must be >= 0", at, i, j)
			}
		}
	}
	return nil
}

// prunePoints drops the tallies whose subsystem row the author has since
// deleted, when the save only carries them back.
func (e *Encounter) prunePoints(prev Encounter) {
	rows := e.rowIDs(ContentSubsystem)
	maps.DeleteFunc(e.Points, func(id string, n int) bool {
		p, had := prev.Points[id]
		return !rows[id] && had && p == n
	})
	if len(e.Points) == 0 {
		e.Points = nil
	}
}

func (e Encounter) validatePoints() error {
	rows := e.rowIDs(ContentSubsystem)
	for id := range e.Points {
		if !rows[id] {
			return fmt.Errorf("points: no subsystem row %q", id)
		}
	}
	return nil
}
