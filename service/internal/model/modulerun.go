package model

import (
	"errors"
	"fmt"
	"reflect"
	"time"
)

// oxgu.1: a campaign splits into a Module (authored content, owned by its author's
// sub) and a Run (one GM's play-through of a module). Plan:
// docs/plans/oxgu1-module-run-split.md.

// Module is the META item of a MODULE# partition.
type Module struct {
	ID        string    `json:"id"`
	OwnerSub  string    `json:"owner_sub,omitempty"` // left out of what a guest gets
	Name      string    `json:"name"`
	Source    *Source   `json:"source,omitempty"` // gql1.1: the book
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// OwnerName is what the owner typed for the people they invite to see (65f2k).
	OwnerName string `json:"owner_name,omitempty"`
	// CopiedFrom is the module this is a copy of.
	CopiedFrom string `json:"copied_from,omitempty"`
	// r8kxw: Open makes it readable by everyone; see open.go for these three.
	Open       *Open        `json:"open,omitempty"`
	OthersWork []OthersWork `json:"others_work,omitempty"`
	Credits    []Credit     `json:"credits,omitempty"`
	// x7072: the works it's adapted from; see adapted.go.
	AdaptedFrom []AdaptedFrom `json:"adapted_from,omitempty"`
	// Access is the caller's own, in answers only.
	Access Access `json:"access,omitempty"`
	// Via is ViaOpen when they have it only because the module is open. In answers only.
	Via string `json:"via,omitempty"`
	// Rev is as Encounter.Rev, for the owner only: it covers OwnerSub, short enough to guess from a hash.
	Rev string `json:"rev,omitempty"`
}

// Stored is what of it goes in the table: not the fields that are only in answers.
func (m Module) Stored() any           { m.Access, m.Via, m.Rev = "", "", ""; return m }
func (e Encounter) Stored() any        { e.Rev = ""; return e }
func (c Chapter) Stored() any          { c.Rev = ""; return c }
func (s CampaignSettings) Stored() any { s.Rev = ""; return s }

func (m *Module) SetRev(rev string)           { m.Rev = rev }
func (e *Encounter) SetRev(rev string)        { e.Rev = rev }
func (c *Chapter) SetRev(rev string)          { c.Rev = rev }
func (s *CampaignSettings) SetRev(rev string) { s.Rev = rev }

// Access is what a person may do with a module (65f2k; 521-architect
// docs/architecture/module-sharing.md). Each includes the ones before it; comment comes later.
type Access string

const (
	AccessRead  Access = "read"
	AccessWrite Access = "write" // change, add and delete chapters and rooms
	AccessOwner Access = "owner"
)

var accessRank = map[Access]int{AccessRead: 1, AccessWrite: 2, AccessOwner: 3}

// Allows reports whether a holds need. An unknown or empty level allows nothing, and nothing allows one.
func (a Access) Allows(need Access) bool {
	return accessRank[need] > 0 && accessRank[a] >= accessRank[need]
}

// Shareable reports whether an owner can give a to someone.
func (a Access) Shareable() bool { return a == AccessRead || a == AccessWrite }

// Member is one person a module is shared with. ID is made for this module, so an
// answer never carries their sub.
type Member struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Access   Access    `json:"access"`
	JoinedAt time.Time `json:"joined_at"`
}

// Invite is a link that works once. ID is the sha256 of its token, which we never keep.
type Invite struct {
	ID        string    `json:"id"`
	ModuleID  string    `json:"module_id"`
	Name      string    `json:"name"`
	Access    Access    `json:"access"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Run is the META item of a RUN# partition. LetsRollGameID and PartyID are the
// opt-in links (PartyID is the lets-roll game id until party-treasure re-keys).
type Run struct {
	ID             string    `json:"id"`
	ModuleID       string    `json:"module_id"`
	GMSub          string    `json:"gm_sub"`
	Name           string    `json:"name"`
	LetsRollGameID string    `json:"lets_roll_game_id,omitempty"`
	PartyID        string    `json:"party_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Outcome is the play-time state of one treasure line, coin drop or pool.
type Outcome struct {
	State     TreasureState `json:"state,omitempty"`
	StateNote string        `json:"state_note,omitempty"`
	QtyMoving *int          `json:"qty_moving,omitempty"`
	NotFound  bool          `json:"not_found,omitempty"`
	// ValueDegree is the degree picked for a value_tiers line (5nf0).
	ValueDegree Degree `json:"value_degree,omitempty"`
}

func (o Outcome) empty() bool {
	return o.State == "" && o.StateNote == "" && o.QtyMoving == nil && !o.NotFound && o.ValueDegree == ""
}

func (o Outcome) validate() error {
	if !validTreasureStates[o.State] && o.State != "" {
		return fmt.Errorf("invalid state %q", o.State)
	}
	if o.QtyMoving != nil && *o.QtyMoving < 0 {
		return errors.New("qty_moving must be >= 0")
	}
	if !validDegrees[o.ValueDegree] {
		return fmt.Errorf("invalid value_degree %q", o.ValueDegree)
	}
	return nil
}

// play sets the line's play state from its outcome.
func (t *TreasureLine) play(o Outcome) {
	t.State, t.StateNote, t.QtyMoving, t.ValueDegree = o.State, o.StateNote, o.QtyMoving, o.ValueDegree
}

// Progress is one encounter's play state within a run (RUN#/PROGRESS#<eid>).
// Outcomes are keyed by content item id, or "line:<line_id>" for a legacy
// top-level treasure line.
type Progress struct {
	EncounterID   string             `json:"encounter_id"`
	Status        Status             `json:"status"`
	CloseoutNotes string             `json:"closeout_notes,omitempty"`
	CompletedAt   *time.Time         `json:"completed_at,omitempty"`
	ReleasedAt    *time.Time         `json:"released_at,omitempty"`
	CombatPush    *CombatPush        `json:"combat_push,omitempty"`
	Kills         map[string]Kill    `json:"kills,omitempty"`
	ReleasePush   *ReleasePush       `json:"release_push,omitempty"`
	Outcomes      map[string]Outcome `json:"outcomes,omitempty"`
	Variant       string             `json:"variant,omitempty"`     // gql1.4: the run's pick
	Resolutions   []string           `json:"resolutions,omitempty"` // n4ol: the GM's ticks
	Found         []string           `json:"found,omitempty"`       // gql1.10: clues found
	Rolled        map[string][]Roll  `json:"rolled,omitempty"`      // gql1.5: rolls per table row
	Points        map[string]int     `json:"points,omitempty"`      // gql1.6: tally per subsystem row
	UpdatedAt     time.Time          `json:"updated_at"`
	// ReleasedAs is the authored part as it was released (y95w), so a later module
	// edit can't change what a released encounter says it gave the party. nil: not
	// released, or released before this was stored.
	ReleasedAs *Encounter `json:"released_as,omitempty"`
}

// Started reports whether the GM has done anything with the encounter in the run, so there's
// something to lose: not for one that's only been migrated or saved as it was prepared.
func (p Progress) Started() bool {
	for _, o := range p.Outcomes {
		if o != (Outcome{}) && o != (Outcome{State: TreasureIntact}) {
			return true
		}
	}
	p.EncounterID, p.UpdatedAt, p.Outcomes = "", time.Time{}, nil
	if p.Status.Canonical() == StatusPrepared {
		p.Status = ""
	}
	return !reflect.DeepEqual(p, Progress{})
}

const legacyLinePrefix = "line:"

// SplitEncounter separates an encounter into its authored part (play state
// cleared) and its Progress. MergeEncounter(SplitEncounter(e)) == e.
func SplitEncounter(e Encounter) (Encounter, Progress) {
	p := Progress{
		EncounterID:   e.ID,
		Status:        e.Status,
		CloseoutNotes: e.CloseoutNotes,
		CompletedAt:   e.CompletedAt,
		ReleasedAt:    e.ReleasedAt,
		CombatPush:    e.CombatPush,
		Kills:         e.Kills,
		ReleasePush:   e.ReleasePush,
		Variant:       e.Variant,
		Resolutions:   e.Resolutions,
		Found:         e.Found,
		Rolled:        e.Rolled,
		Points:        e.Points,
		UpdatedAt:     e.UpdatedAt,
	}
	a := e
	a.Status = ""
	a.CloseoutNotes, a.CompletedAt, a.ReleasedAt = "", nil, nil
	a.CombatPush, a.Kills, a.ReleasePush, a.Variant, a.Resolutions, a.Found, a.Rolled, a.Points = nil, nil, nil, "", nil, nil, nil, nil

	put := func(k string, o Outcome) {
		if o.empty() {
			return
		}
		if p.Outcomes == nil {
			p.Outcomes = map[string]Outcome{}
		}
		p.Outcomes[k] = o
	}
	if e.Content != nil {
		a.Content = make([]ContentItem, len(e.Content))
		for i, c := range e.Content {
			switch {
			case c.Treasure != nil:
				t := *c.Treasure
				put(c.ID, Outcome{State: t.State, StateNote: t.StateNote, QtyMoving: t.QtyMoving, ValueDegree: t.ValueDegree})
				t.State, t.StateNote, t.QtyMoving, t.ValueDegree = "", "", nil, ""
				c.Treasure = &t
			case c.Coin != nil:
				d := *c.Coin
				put(c.ID, Outcome{State: d.State, StateNote: d.StateNote})
				d.State, d.StateNote = "", ""
				c.Coin = &d
			case c.Pool != nil:
				h := *c.Pool
				put(c.ID, Outcome{NotFound: h.NotFound})
				h.NotFound = false
				c.Pool = &h
			}
			a.Content[i] = c
		}
	}
	if e.Treasure != nil {
		a.Treasure = make([]TreasureLine, len(e.Treasure))
		for i, t := range e.Treasure {
			put(legacyLinePrefix+t.LineID, Outcome{State: t.State, StateNote: t.StateNote, QtyMoving: t.QtyMoving, ValueDegree: t.ValueDegree})
			t.State, t.StateNote, t.QtyMoving, t.ValueDegree = "", "", nil, ""
			a.Treasure[i] = t
		}
	}
	return a, p
}

// MergeEncounter overlays a run's progress on a module's authored encounter: the
// shape the API has always served. Outcomes for items no longer in the module are
// ignored (and kept on the Progress). A released encounter reads as it was released,
// except its place in the module (chapter, exits, map), which stays the module's so it
// can still be found.
func MergeEncounter(a Encounter, p Progress) Encounter {
	if p.ReleasedAs != nil {
		was := *p.ReleasedAs
		was.ChapterID, was.Exits, was.MapRegion, was.MapImage, was.Rev = a.ChapterID, a.Exits, a.MapRegion, a.MapImage, a.Rev
		a = was
	}
	e := a
	e.Status = p.Status
	e.CloseoutNotes, e.CompletedAt, e.ReleasedAt = p.CloseoutNotes, p.CompletedAt, p.ReleasedAt
	e.CombatPush, e.Kills, e.ReleasePush, e.Variant, e.Resolutions, e.Found, e.Rolled, e.Points = p.CombatPush, p.Kills, p.ReleasePush, p.Variant, p.Resolutions, p.Found, p.Rolled, p.Points
	if p.UpdatedAt.After(e.UpdatedAt) {
		e.UpdatedAt = p.UpdatedAt
	}
	if len(p.Outcomes) == 0 {
		return e
	}
	if a.Content != nil {
		e.Content = make([]ContentItem, len(a.Content))
		for i, c := range a.Content {
			if o, ok := p.Outcomes[c.ID]; ok {
				switch {
				case c.Treasure != nil:
					t := *c.Treasure
					t.play(o)
					c.Treasure = &t
				case c.Coin != nil:
					d := *c.Coin
					d.State, d.StateNote = o.State, o.StateNote
					c.Coin = &d
				case c.Pool != nil:
					h := *c.Pool
					h.NotFound = o.NotFound
					c.Pool = &h
				}
			}
			e.Content[i] = c
		}
	}
	if a.Treasure != nil {
		e.Treasure = make([]TreasureLine, len(a.Treasure))
		for i, t := range a.Treasure {
			if o, ok := p.Outcomes[legacyLinePrefix+t.LineID]; ok {
				t.play(o)
			}
			e.Treasure[i] = t
		}
	}
	return e
}
