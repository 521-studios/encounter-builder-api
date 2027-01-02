// Package model holds the Encounter aggregate and the contentRef convention
// shared across the 521 cluster. The API stores and passes contentRefs
// opaquely — rendering and derivation (rune/template application) happen in
// pfsrd2-data-api / the display library, not here.
package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// ContentRef references a monster or item in one of three shapes (see
// 521-architect encounter-treasure-cluster.md §4):
//   - pristine:  {entry_id?, game_id, version?}
//   - derived:   {base:{entry_id?,game_id,version?}, modifications:[…], json:{…resolved}}
//   - custom:    {json:{…}}
//
// Derived keeps base+modifications as provenance so a future builder can
// re-open it rather than treating the snapshot as opaque.
type ContentRef struct {
	// EntryID is the entry's permanent id; two entries can share a GameID (quck).
	// Older refs have none.
	EntryID       string            `json:"entry_id,omitempty"`
	GameID        string            `json:"game_id,omitempty"`
	Version       string            `json:"version,omitempty"`
	Base          *ContentRef       `json:"base,omitempty"`
	Modifications []json.RawMessage `json:"modifications,omitempty"`
	JSON          json.RawMessage   `json:"json,omitempty"`
	// PriceCp is the composed copper price of a derived item (base + runes), computed
	// by the builder and carried here so the treasure budget reads it directly. Opaque
	// to the API — stored and round-tripped, not interpreted. Declared so the strict
	// (DisallowUnknownFields) decoder accepts a priced composed ref.
	PriceCp *int `json:"price_cp,omitempty"`
}

// isEmpty reports whether a ref names nothing — no pristine entry_id or game_id, no custom
// json, and no derived base that itself references content. A non-nil but empty
// base ({"base":{}}) still points at nothing, so the check recurses.
func (r ContentRef) isEmpty() bool {
	baseEmpty := r.Base == nil || r.Base.isEmpty()
	return !r.pristine() && baseEmpty && len(r.Modifications) == 0 && len(r.JSON) == 0
}

// pristine reports a ref that names a dataset entry itself.
func (r ContentRef) pristine() bool { return r.EntryID != "" || r.GameID != "" }

// ErrLabAdjustment: elite/weak on a Monster Lab creature. The Lab's block level
// already counts its templates, so XP would count them twice (h1hn.36). 422.
var ErrLabAdjustment = errors.New("elite/weak can't go on a Monster Lab creature: add templates in Monster Lab")

// LabAdjustment returns ErrLabAdjustment when any monster row of the validated input
// (legacy monsters/challenges, content, content tables) is a Monster Lab creature
// with elite/weak. Only an authored (module) write runs it: a run's save echoes the
// stored authored rows, and play state must never be stuck on one (show, don't block).
func (in *EncounterInput) LabAdjustment() error {
	lab := func(m *MonsterEntry, at string) error {
		if m != nil && m.Adjustment != "" && m.Adjustment != AdjustmentNone && m.Ref.FromMonsterLab() {
			return fmt.Errorf("%s: %w", at, ErrLabAdjustment)
		}
		return nil
	}
	for i := range in.Monsters {
		if err := lab(&in.Monsters[i], fmt.Sprintf("monster[%d]", i)); err != nil {
			return err
		}
	}
	for i, c := range in.Challenges {
		if err := lab(c.Monster, fmt.Sprintf("challenge[%d]", i)); err != nil {
			return err
		}
	}
	for i, c := range in.Content {
		at := fmt.Sprintf("content[%d]", i)
		if err := lab(c.Monster, at); err != nil {
			return err
		}
		if c.Table != nil {
			for j := range c.Table.Rows {
				if err := lab(c.Table.Rows[j].Monster, fmt.Sprintf("%s.table.rows[%d]", at, j)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// FromMonsterLab reports whether the ref came from Monster Lab: json.lab is set, or a
// Mod has a string `kind` (the Lab's Mod shape). Same test as EB-web's fromMonsterLab.
func (r ContentRef) FromMonsterLab() bool {
	var j struct {
		Lab json.RawMessage `json:"lab"`
	}
	if json.Unmarshal(r.JSON, &j) == nil && len(j.Lab) > 0 && string(j.Lab) != "null" {
		return true
	}
	for _, m := range r.Modifications {
		var mod struct {
			Kind any `json:"kind"`
		}
		if json.Unmarshal(m, &mod) == nil {
			if _, ok := mod.Kind.(string); ok {
				return true
			}
		}
	}
	return false
}

// IsEmpty reports whether the ref names no content — the exported form of isEmpty
// for cross-package loot filtering (the partytreasure release push skips blank
// treasure lines).
func (r ContentRef) IsEmpty() bool { return r.isEmpty() }

// IsCustom reports a GM-written block (gql1.7, content-ref.md "Fully custom
// blocks"): json with no entry_id, game_id or base.
func (r ContentRef) IsCustom() bool { return !r.pristine() && r.Base == nil }

// CustomIncomplete reports a custom creature lets-roll would refuse (giow,
// lets-roll #288): it takes name and max HP from the block, needs both, and
// fails the whole push without them. The SPA names these to the GM.
func (r ContentRef) CustomIncomplete() bool {
	if !r.IsCustom() {
		return false
	}
	var b struct {
		Name      string `json:"name"`
		StatBlock struct {
			Defense struct {
				Hitpoints []struct {
					HP json.RawMessage `json:"hp"`
				} `json:"hitpoints"`
			} `json:"defense"`
		} `json:"stat_block"`
	}
	if json.Unmarshal(r.JSON, &b) != nil || strings.TrimSpace(b.Name) == "" || len(b.StatBlock.Defense.Hitpoints) == 0 {
		return true
	}
	var hp int64
	if json.Unmarshal(b.StatBlock.Defense.Hitpoints[0].HP, &hp) != nil {
		return true // missing, fractional or not a number: lets-roll wants an integer
	}
	return hp < 1 || hp > math.MaxInt32
}

// Source cites where a module element is printed (gql1.1), shaped like an entry of
// pfsrd2's sources[] so one display renders both: Name is the book's title, Page its
// page. On a chapter, encounter or content item Name is usually empty and inherits
// the module's, so most carry only a page.
type Source struct {
	Name string `json:"name,omitempty"`
	Page int    `json:"page,omitempty"`
}

func (s *Source) Validate(at string) error {
	if s == nil {
		return nil
	}
	if s.Page < 0 {
		return fmt.Errorf("%ssource.page must be >= 0", at)
	}
	if len(s.Name) > 200 {
		return fmt.Errorf("%ssource.name is at most 200 characters", at)
	}
	return nil
}

var validThreats = map[string]bool{"": true, "trivial": true, "low": true, "moderate": true, "severe": true, "extreme": true}

// Adjustment is the PF2e elite/weak template applied to a monster (±1 level).
type Adjustment string

const (
	AdjustmentNone  Adjustment = "none"
	AdjustmentElite Adjustment = "elite"
	AdjustmentWeak  Adjustment = "weak"
)

// MonsterEntry is one monster line in an encounter.
type MonsterEntry struct {
	Ref        ContentRef `json:"ref"`
	Count      int        `json:"count"`
	Adjustment Adjustment `json:"adjustment"`
	Nickname   string     `json:"nickname,omitempty"`
	// NoXP leaves the row out of XP and threat (f3vv): an ally or bystander statted
	// in the encounter, or a disease a creature delivers. The row still shows.
	NoXP bool `json:"no_xp,omitempty"`
	// Complexity is the GM's simple/complex call on a hazard whose catalog entry
	// doesn't say (3qik): a simple hazard is worth a fifth of a complex one's XP.
	// Hazard rows only; empty means not chosen.
	Complexity string `json:"complexity,omitempty"`
	// Loadout is the creature's carried equipment (0o77) — catalog or composed
	// (runed) item refs, same shape as treasure/composed items, that the builder
	// can send into the encounter loot. Opaque round-trip like treasure refs.
	Loadout []LoadoutItem `json:"loadout,omitempty"`
	// LoadoutSeeded says Loadout was filled from the printed gear (5aq5), so the
	// builder's stat block may unequip printed gear the loadout lacks. Before that
	// an empty loadout means "not set", and only equips run.
	LoadoutSeeded bool `json:"loadout_seeded,omitempty"`
	// LabRecord is what reopens Monster Lab's editor on this creature (94yz;
	// 521-architect labs.md section 4): {name, base, steps} with every step, including
	// the switched-off ones Ref leaves out. Opaque, and the GM's working copy: nothing
	// but the editor reads it, and it isn't sent to lets-roll or Party Treasure.
	// Creature rows in Content and a table's creatures only.
	LabRecord json.RawMessage `json:"lab_record,omitempty"`
	// Image is the picture every creature of the row shows in combat (evzz).
	// Creature rows in Content only.
	Image *MonsterImage `json:"image,omitempty"`
}

// keepRowImages drops a picture from everywhere but an image item or a creature row in
// Content, the only places the API checks its key, and drops a row's read-only url.
func (in *EncounterInput) keepRowImages() {
	for _, rows := range [][]MonsterEntry{in.Monsters, in.Hazards, in.Afflictions} {
		for i := range rows {
			rows[i].Image = nil
		}
	}
	for _, c := range in.Challenges {
		if c.Monster != nil {
			c.Monster.Image = nil
		}
	}
	for i, c := range in.Content {
		if c.Type != ContentImage {
			in.Content[i].Image = nil
		}
		if c.Table != nil {
			for _, r := range c.Table.Rows {
				if r.Monster != nil {
					r.Monster.Image = nil
				}
			}
		}
		if c.Monster == nil || c.Monster.Image == nil {
			continue
		}
		if c.Type != ContentMonster || c.Monster.Image.Key == "" {
			c.Monster.Image = nil
		} else {
			c.Monster.Image.URL = ""
		}
	}
}

// MonsterImage is an uploaded picture, stored as the room image is: Key sits under
// the encounter's upload prefix, and URL is read-only.
type MonsterImage struct {
	Key string `json:"key"`
	URL string `json:"url,omitempty"`
}

// LoadoutItem is one piece of a creature's equipment: a catalog or composed item
// ref with a quantity (and optional variant). Opaque to the API — the builder and
// display library interpret the ref; the API stores + validates qty.
type LoadoutItem struct {
	Ref     ContentRef `json:"ref"`
	Qty     int        `json:"qty"`
	Variant string     `json:"variant,omitempty"`
	// Temporary marks an item that is gone after the fight (one an ability conjures):
	// it shows with the creature but never becomes treasure.
	Temporary bool `json:"temporary,omitempty"`
}

// becomesTreasure reports whether the row makes a treasure line per carrying creature.
func (li LoadoutItem) becomesTreasure() bool {
	return !li.Temporary && li.Qty >= 1 && !li.Ref.isEmpty()
}

// SaleClass governs sale value: pure treasure sells at full price.
type SaleClass string

const (
	SaleNormal       SaleClass = "normal"
	SalePureTreasure SaleClass = "pure_treasure"
)

// TreasureState lets the GM prune loot post-encounter ("the ogre drank the
// potion", "the scrolls got fireballed").
type TreasureState string

const (
	TreasureIntact    TreasureState = "intact"
	TreasureConsumed  TreasureState = "consumed"
	TreasureDestroyed TreasureState = "destroyed"
	// TreasureLeftBehind: never found, or not carried off (we5k.2.5).
	TreasureLeftBehind TreasureState = "left_behind"
)

// Gate is an optional discovery check that hides a treasure pool until the party
// finds it (e.g. "DC 18 Perception to Search the altar"). Informational in the
// builder — prep budgets the full available treasure regardless of gates; Party
// Treasure applies the gate at play time.
type Gate struct {
	Skill string `json:"skill,omitempty"`
	DC    int    `json:"dc,omitempty"`
}

// ValueTiers is a treasure line whose realized gp value depends on a skill check's
// degree of success (AV B9's harvested gear: 40 gp on success, 20 on failure, 0 on
// critical failure). Values are in copper; a nil tier is unset (at least one must be
// set). The builder budgets the Success tier; Party Treasure records the actual
// rolled outcome.
type ValueTiers struct {
	CritSuccess *int `json:"crit_success,omitempty"`
	Success     *int `json:"success,omitempty"`
	Failure     *int `json:"failure,omitempty"`
	CritFailure *int `json:"crit_failure,omitempty"`
}

// Degree is a skill check's degree of success.
type Degree string

const (
	DegreeCritSuccess Degree = "crit_success"
	DegreeSuccess     Degree = "success"
	DegreeFailure     Degree = "failure"
	DegreeCritFailure Degree = "crit_failure"
)

var validDegrees = map[Degree]bool{
	"": true, DegreeCritSuccess: true, DegreeSuccess: true, DegreeFailure: true, DegreeCritFailure: true,
}

// TreasureLine is one treasure item in an encounter. Masking hides an
// unidentified item's identity until the party identifies it.
type TreasureLine struct {
	LineID     string     `json:"line_id"`
	Ref        ContentRef `json:"ref"`
	Qty        int        `json:"qty"`
	Masked     bool       `json:"masked"`
	MaskLabel  string     `json:"mask_label,omitempty"`
	IdentifyDC int        `json:"identify_dc,omitempty"`
	SaleClass  SaleClass  `json:"sale_class,omitempty"`
	// State is why the line's excluded portion doesn't move to the party, with
	// StateNote saying what happened. Intact = nothing excluded.
	State     TreasureState `json:"state,omitempty"`
	StateNote string        `json:"state_note,omitempty"`
	// QtyMoving is how many of Qty move to the party at release (we5k.2.5 partial
	// exclusion: 30 darts, 12 broken → 18). Nil = the State default; see Moving.
	QtyMoving *int `json:"qty_moving,omitempty"`
	// PoolID groups the line under a TreasurePool (where it's found). Empty or
	// dangling (pool deleted) renders under the default pool — like a dangling
	// chapter_id renders under "Unsorted" — so deleting a pool never orphans loot.
	PoolID string `json:"pool_id,omitempty"`
	// ValueTiers, when set, overrides the item's price with a degree-of-success
	// value (harvest/extraction checks).
	ValueTiers *ValueTiers `json:"value_tiers,omitempty"`
	// ValueDegree is play state (5nf0): the degree the party rolled, picked at
	// close-out. Empty = no pick; see RealizedCp.
	ValueDegree Degree `json:"value_degree,omitempty"`
	// Variant is the chosen entry of an item's stat_block.variants, by NAME
	// (e.g. "Striking (Greater)") — stable across data changes, unlike an index.
	// Empty means the base item. Opaque to the API; the display library resolves it.
	Variant string `json:"variant,omitempty"`
	// FromCreature is the creature carrying this gear (77l2), as its
	// eb_monster_key "<monster content item id>:<n>". Its gear moves only if
	// that creature was killed (see Encounter.Moving). A key that no longer
	// names a creature (count cut, monster deleted) is ignored: the line moves
	// as ordinary treasure and the editor flags it.
	FromCreature string `json:"from_creature,omitempty"`
}

// RealizedCp is one unit's value in copper at the picked degree. Nil (no pick, or a
// pick whose tier is unset, as when the module dropped it since) means the item's
// normal price; 0 is a real value.
func (t TreasureLine) RealizedCp() *int {
	if t.ValueTiers == nil {
		return nil
	}
	switch t.ValueDegree {
	case DegreeCritSuccess:
		return t.ValueTiers.CritSuccess
	case DegreeSuccess:
		return t.ValueTiers.Success
	case DegreeFailure:
		return t.ValueTiers.Failure
	case DegreeCritFailure:
		return t.ValueTiers.CritFailure
	}
	return nil
}

// Moving is how many of the line move to the party at release: QtyMoving
// (capped at Qty) when set, else all of an intact line and none of a pruned one.
func (t TreasureLine) Moving() int {
	if t.QtyMoving != nil {
		return max(0, min(*t.QtyMoving, t.Qty))
	}
	if t.State == "" || t.State == TreasureIntact {
		return t.Qty
	}
	return 0
}

// TreasurePool groups treasure by where it's found (a module splits loot into
// distinct finds). First-class so each pool carries its own GM markdown
// Description and an optional discovery Gate. An encounter's treasure lines
// reference a pool by PoolID; the client keeps a default pool that ungated,
// unassigned loot falls into.
type TreasurePool struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"` // GM-authored markdown
	Gate        *Gate  `json:"gate,omitempty"`
}

// XPAward is a flat, non-combat XP grant — a story/exploration/quest milestone
// or an ally recruited (AV's "30 XP for gaining Augrael as an ally") — that
// advances the party with no creature to fight. Amount is the XP; Reason is the
// GM's label. Awards add to the encounter's XP total (and chapter rollups) but
// NOT to its combat difficulty band or treasure budget, which stay creature-derived.
type XPAward struct {
	Amount int    `json:"amount"`
	Reason string `json:"reason,omitempty"`
}

// RoomType classifies an area beyond combat. Modules are full of rooms that are
// hazards, haunts, exploration/skill challenges, social scenes, pure-knowledge
// rooms, or empty — for which the combat difficulty band is meaningless. Default
// is combat (the builder's original unit).
type RoomType string

const (
	RoomCombat      RoomType = "combat"
	RoomHazard      RoomType = "hazard"
	RoomHaunt       RoomType = "haunt"
	RoomExploration RoomType = "exploration"
	RoomSocial      RoomType = "social"
	RoomKnowledge   RoomType = "knowledge"
	RoomEmpty       RoomType = "empty"
)

// RewardKind types a non-treasure reward slot: information/lore unlocked, a ritual
// granted, an ally recruited, or a unique narrative item. Distinct from valued
// treasure (which feeds the budget) — these are informational GM records with no
// gp/XP effect.
type RewardKind string

const (
	RewardInformation RewardKind = "information"
	RewardRitual      RewardKind = "ritual"
	RewardAlly        RewardKind = "ally"
	RewardItem        RewardKind = "item"
)

// Reward is one non-treasure reward a room grants. Label is a short name;
// Description is GM-authored markdown.
type Reward struct {
	Kind        RewardKind `json:"kind"`
	Label       string     `json:"label"`
	Description string     `json:"description,omitempty"`
}

// SkillCheck is a structured discovery/skill entry a room carries (e.g. "DC 12
// Perception to spot the loose planks"). Skill + DC make it surfaceable at the
// table instead of buried in prose; Description is what it reveals/does (markdown).
//
// Richer structure (xhwl), all optional/back-compat:
//   - Successes: required successes to fully resolve (e.g. "4 successful DC 25
//     Thievery checks"); 0/omitted = 1.
//   - Alternatives: other skill+DC that ALSO satisfy the check ("DC 22 Thievery
//     OR DC 20 Religion").
//   - Outcomes: per-degree-of-success effect text (crit reveals extra, etc.).
type SkillCheck struct {
	Skill        string          `json:"skill"`
	DC           int             `json:"dc"`
	Description  string          `json:"description,omitempty"`
	Successes    int             `json:"successes,omitempty"`
	Alternatives []SkillOption   `json:"alternatives,omitempty"`
	Outcomes     *DegreeOutcomes `json:"outcomes,omitempty"`
}

// SkillOption is one alternative skill+DC that satisfies a SkillCheck.
type SkillOption struct {
	Skill string `json:"skill"`
	DC    int    `json:"dc"`
}

// DegreeOutcomes holds per-degree-of-success effect text; any field may be empty.
type DegreeOutcomes struct {
	CritSuccess string `json:"crit_success,omitempty"`
	Success     string `json:"success,omitempty"`
	Failure     string `json:"failure,omitempty"`
	CritFailure string `json:"crit_failure,omitempty"`
}

// Exit is one edge of the dungeon connectivity graph — a passage from this room to
// another encounter (ToEncounterID, a SOFT reference like ChapterID: not validated
// against existing encounters, so deleting a room never breaks a link) or to an
// external/unlisted destination named only by Label ("Exterior", "stairs up").
// Directed as modules list them per-room; the map view renders the graph.
type Exit struct {
	ToEncounterID string `json:"to_encounter_id,omitempty"`
	Label         string `json:"label,omitempty"`
	// Secret is per-direction: a passage secret from the hallway but obvious from the
	// room has secret:true on the hall→room exit and secret:false on the room→hall one.
	Secret bool `json:"secret,omitempty"`
	// Skill/DC are an optional skill check to find or traverse this exit (e.g. Perception
	// DC 18 to spot a secret door, Athletics DC 15 to climb). Also per-direction.
	Skill string `json:"skill,omitempty"`
	DC    int    `json:"dc,omitempty"`
	// Kind is how the passage works (vwum): empty is an ordinary open way. Orthogonal
	// to Secret, so a hidden locked door is {kind: locked, secret: true}. One-way says
	// there's no way back, which a missing reverse exit alone can't say.
	Kind ExitKind `json:"kind,omitempty"`
}

// ExitKind is an Exit's passage type; empty is an ordinary open way.
type ExitKind string

const (
	ExitLocked   ExitKind = "locked"
	ExitStuck    ExitKind = "stuck"
	ExitOneWay   ExitKind = "one_way"
	ExitStairs   ExitKind = "stairs"
	ExitTeleport ExitKind = "teleport"
)

// Precondition gates running an encounter on another one (d886): A25's
// Vampiric Mist appears only once the A11 haunt is defeated. AfterEncounterID
// is a SOFT reference like Exit.ToEncounterID, and Note carries what the module
// says ("after A11 is destroyed; its DC drops to 20"). Authoring only: EB shows
// preconditions but doesn't stop the GM running the encounter. Like exits, a
// blank row is a placeholder and isn't validated. (Not Gate: that's a treasure
// pool's discovery check.)
type Precondition struct {
	AfterEncounterID string `json:"after_encounter_id,omitempty"`
	Note             string `json:"note,omitempty"`
}

// Currency is the coin reward.
type Currency struct {
	CP int `json:"cp"`
	SP int `json:"sp"`
	GP int `json:"gp"`
	PP int `json:"pp"`
}

// Status is the encounter lifecycle (we5k.2.1): prepared (built, not yet
// played) → executing (combat/play under way) → complete (closed out, optionally
// with notes) → released (loot handed to the party-treasure app; locks edits).
// Non-combat encounters go prepared → complete directly; skipped closes out an
// encounter the party never ran and counts as done, like complete. The GM may
// move freely among all but released (latest change wins); released is only via
// /release.
type Status string

const (
	StatusPrepared  Status = "prepared"
	StatusExecuting Status = "executing"
	StatusComplete  Status = "complete"
	StatusSkipped   Status = "skipped"
	StatusReleased  Status = "released"

	// Pre-we5k.2.1 values, still in stored rows and older clients' saves.
	statusLegacyDraft Status = "draft"
	statusLegacyRun   Status = "run"
)

// Done reports whether the encounter is closed out (complete or skipped).
func (s Status) Done() bool { return s == StatusComplete || s == StatusSkipped }

// Canonical maps the legacy values onto the current lifecycle (draft → prepared,
// run → executing); everything else is returned unchanged.
func (s Status) Canonical() Status {
	switch s {
	case statusLegacyDraft:
		return StatusPrepared
	case statusLegacyRun:
		return StatusExecuting
	}
	return s
}

// Encounter is the aggregate stored per (campaign, encounter). CampaignID is
// the lets-roll game_id; monsters/items are contentRefs, never copied content.
//
// ChapterID (v2) groups the encounter under a Chapter in the GM sidebar; empty
// or dangling (chapter deleted) means it renders under the synthetic "Unsorted"
// group — deliberately not validated against an existing chapter, so deleting a
// chapter never orphans an encounter. Description is GM-authored markdown,
// rendered by the frontend (the API stores it verbatim, no sanitization here).
// Monster templates need no new field: a templated monster is just a derived
// MonsterEntry.Ref ({base, modifications:[{template_game_id, selections}…], json}).
// TextBlock is one titled markdown section of an encounter's body. Title is
// optional (an untitled block — e.g. the pre-blocks Description migrated on save).
// Body is GM-authored markdown, stored verbatim (no sanitization here; the frontend
// renders it). TextBlocks replaces the single Description: on the first save of an
// encounter that still carries a Description, the client moves it into an untitled
// block and clears Description (migrate-on-save). Opaque to the API otherwise.
type TextBlock struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body"`
}

// ChallengeType discriminates a unified Challenges-list entry.
type ChallengeType string

const (
	ChallengeMonster    ChallengeType = "monster"
	ChallengeHazard     ChallengeType = "hazard"
	ChallengeAffliction ChallengeType = "affliction"
	ChallengeSkillCheck ChallengeType = "skill_check"
	ChallengeMarkdown   ChallengeType = "markdown"
)

// ChallengeItem is one entry in an encounter's ordered Challenges list, unifying the
// formerly-separate monsters/hazards/afflictions/skill_checks/challenge_blocks arrays so
// their interleaved order (and the GM's drag-reordering) is preserved. Exactly one
// payload is set, keyed by Type: Monster carries monster/hazard/affliction (all
// MonsterEntry-shaped — Type distinguishes them for XP); SkillCheck and Markdown carry
// their own. ID is a stable client-assigned key the reorder UI drags by. Encounters
// created before this field migrate their legacy arrays into Challenges on the client.
type ChallengeItem struct {
	ID         string        `json:"id"`
	Type       ChallengeType `json:"type"`
	Monster    *MonsterEntry `json:"monster,omitempty"`
	SkillCheck *SkillCheck   `json:"skill_check,omitempty"`
	Markdown   *TextBlock    `json:"markdown,omitempty"`
}

// ContentType discriminates an entry in the encounter's single ordered `content` list —
// the "Encounter" authoring surface that merges the former Description, Challenges, and
// Rewards tabs. It supersedes text_blocks + challenges + treasure/treasure_pools/
// xp_awards/rewards/currency (all migrated into `content` on the client).
type ContentType string

const (
	ContentMarkdown   ContentType = "markdown"    // a titled markdown section
	ContentBoxText    ContentType = "box_text"    // module-style read-aloud/box text
	ContentMonster    ContentType = "monster"     // \
	ContentHazard     ContentType = "hazard"      //  > MonsterEntry-shaped, Type distinguishes XP
	ContentAffliction ContentType = "affliction"  // /
	ContentSkillCheck ContentType = "skill_check" // a structured skill check
	ContentPool       ContentType = "pool"        // a treasure-pool HEADER; loot after it (until the next pool) belongs to it
	ContentTreasure   ContentType = "treasure"    // one treasure line
	ContentCoin       ContentType = "coin"        // a coin drop (Currency amount)
	ContentXPAward    ContentType = "xp_award"    // a non-combat XP award
	ContentReward     ContentType = "reward"      // a non-treasure reward
	ContentImage      ContentType = "image"       // an inline uploaded image (ugom.2)
	ContentResolution ContentType = "resolution"  // an alternative outcome (n4ol, resolutions.go)
	ContentClue       ContentType = "clue"        // an investigation clue (gql1.10, clues.go)
	ContentTable      ContentType = "table"       // a rollable table (gql1.5, tables.go)
	ContentSubsystem  ContentType = "subsystem"   // a point-based subsystem (gql1.6, subsystems.go)
	ContentObject     ContentType = "object"      // a stated interactive object (28se, objects.go)
)

// ImageBlock is the payload of an `image` content item: an image the GM uploaded
// through the encounter's map-image upload URL, with an optional caption and alt
// text. Key may be blank while the GM hasn't picked a file yet; a set key is checked
// against storage on save. URL is read-only, added on the way out.
type ImageBlock struct {
	Key     string `json:"key,omitempty"`
	URL     string `json:"url,omitempty"`
	Caption string `json:"caption,omitempty"`
	Alt     string `json:"alt,omitempty"`
}

// PoolHeader is the payload of a `pool` content item: a named treasure group with an
// optional discovery Gate. Grouping is POSITIONAL — treasure/coin items following the
// header (until the next header) belong to this pool — so there is no per-line pool id.
type PoolHeader struct {
	Name string `json:"name,omitempty"`
	Gate *Gate  `json:"gate,omitempty"`
	// NotFound is the close-out "found?" toggle for a gated pool (we5k.2.5): the
	// party never found it, so none of its loot or coins are released.
	NotFound bool `json:"not_found,omitempty"`
}

// CoinDrop is the payload of a `coin` content item. The embedded Currency keeps
// the JSON flat ({"gp":5}); a State other than intact excludes the whole drop
// from release, with StateNote saying why (we5k.2.5).
type CoinDrop struct {
	Currency
	State     TreasureState `json:"state,omitempty"`
	StateNote string        `json:"state_note,omitempty"`
}

// Excluded reports whether the GM kept this drop from the party.
func (c CoinDrop) Excluded() bool { return c.State != "" && c.State != TreasureIntact }

// ContentItem is one entry in the ordered `content` list. Exactly one payload is set,
// keyed by Type. Markdown carries markdown + box_text; Monster carries monster/hazard/
// affliction. ID is the stable client key the reorder UI drags by.
type ContentItem struct {
	ID         string        `json:"id"`
	Type       ContentType   `json:"type"`
	Markdown   *TextBlock    `json:"markdown,omitempty"`
	Monster    *MonsterEntry `json:"monster,omitempty"`
	SkillCheck *SkillCheck   `json:"skill_check,omitempty"`
	Pool       *PoolHeader   `json:"pool,omitempty"`
	Treasure   *TreasureLine `json:"treasure,omitempty"`
	Coin       *CoinDrop     `json:"coin,omitempty"`
	XPAward    *XPAward      `json:"xp_award,omitempty"`
	Reward     *Reward       `json:"reward,omitempty"`
	Image      *ImageBlock   `json:"image,omitempty"`
	Source     *Source       `json:"source,omitempty"` // gql1.1: the page it's printed on
	Resolution *Resolution   `json:"resolution,omitempty"`
	Clue       *Clue         `json:"clue,omitempty"`
	Table      *Table        `json:"table,omitempty"`
	Subsystem  *Subsystem    `json:"subsystem,omitempty"`
	Object     *Object       `json:"object,omitempty"`
	// OnlyIn names the encounter variants the item appears in; empty = all (gql1.4).
	OnlyIn []string `json:"only_in,omitempty"`
	// IfResolved names the resolution rows a reward row is earned under; empty =
	// always (n4ol).
	IfResolved []string `json:"if_resolved,omitempty"`
}

type Encounter struct {
	ID string `json:"id"`
	// Rev is the version of the module's room (never the run's play state): a hash of what
	// is stored, in answers only. A save that sends it back is refused if someone else has
	// saved meanwhile (65f2k); one without it writes over whatever is there.
	Rev string `json:"rev,omitempty"`
	// campaign_id names the lets-roll game on the /campaigns routes only; the
	// /modules and /runs routes answer with module_id (and run_id) instead.
	CampaignID      string          `json:"campaign_id,omitempty"`
	ModuleID        string          `json:"module_id,omitempty"`
	RunID           string          `json:"run_id,omitempty"`
	Name            string          `json:"name"`
	Status          Status          `json:"status"`
	ChapterID       string          `json:"chapter_id,omitempty"`
	Description     string          `json:"description,omitempty"` // legacy single body; migrated into TextBlocks on save
	TextBlocks      []TextBlock     `json:"text_blocks,omitempty"`
	ChallengeBlocks []TextBlock     `json:"challenge_blocks,omitempty"` // markdown sections under the Challenges tab
	Notes           string          `json:"notes,omitempty"`
	Monsters        []MonsterEntry  `json:"monsters"`
	Hazards         []MonsterEntry  `json:"hazards,omitempty"`
	Afflictions     []MonsterEntry  `json:"afflictions,omitempty"`
	Treasure        []TreasureLine  `json:"treasure"`
	TreasurePools   []TreasurePool  `json:"treasure_pools,omitempty"`
	XPAwards        []XPAward       `json:"xp_awards,omitempty"`
	RoomType        RoomType        `json:"room_type,omitempty"`
	Rewards         []Reward        `json:"rewards,omitempty"`
	SkillChecks     []SkillCheck    `json:"skill_checks,omitempty"`
	Challenges      []ChallengeItem `json:"challenges,omitempty"` // unified ordered list; supersedes the monsters/hazards/afflictions/skill_checks/challenge_blocks arrays above (migrated on the client)
	Content         []ContentItem   `json:"content,omitempty"`    // the single ordered "Encounter" list; supersedes text_blocks + challenges + treasure/treasure_pools/xp_awards/rewards/currency (all migrated on the client)
	Exits           []Exit          `json:"exits,omitempty"`
	Preconditions   []Precondition  `json:"preconditions,omitempty"`
	Repeats         string          `json:"repeats,omitempty"` // free text, e.g. "once per night" (d886)
	Currency        Currency        `json:"currency"`
	// PartyLevel/PartySize are the encounter's expected party level and PC count
	// used for treasure/difficulty budgeting. nil means "inherit" — the client
	// resolves encounter -> chapter -> campaign settings -> app default. The API
	// stores the raw override; it does not resolve inheritance.
	PartyLevel *int `json:"party_level,omitempty"`
	PartySize  *int `json:"party_size,omitempty"`
	// MapRegion is the encounter's box on the chapter map; MapImage optionally
	// overrides that crop with its own uploaded image (muz0.7).
	MapRegion *MapRegion `json:"map_region,omitempty"`
	Source    *Source    `json:"source,omitempty"` // gql1.1
	// PrintedThreat is the threat the book prints for this encounter (gql1.3):
	// shown beside EB's computed band, never fed into XP. Social and chase
	// encounters have no computed band, so it's their only one.
	PrintedThreat string    `json:"printed_threat,omitempty"`
	MapImage      *MapImage `json:"map_image,omitempty"`
	// Variants are the encounter's printed scalings (gql1.4, variants.go);
	// TreasureBundles is the PFS bundle count it awards.
	Variants        []EncounterVariant `json:"variants,omitempty"`
	TreasureBundles int                `json:"treasure_bundles,omitempty"`
	// Variant is the run's pick among Variants (play state); "" = the default.
	Variant string `json:"variant,omitempty"`
	// Resolutions are the resolution rows the GM ticked at close-out (play state,
	// n4ol); none = it was fought.
	Resolutions []string `json:"resolutions,omitempty"`
	// Found are the clue rows the party found (play state, gql1.10).
	Found []string `json:"found,omitempty"`
	// Rolled are the run's rolls per table row (play state, gql1.5).
	Rolled map[string][]Roll `json:"rolled,omitempty"`
	// Points are the run's display-only tally per subsystem row (play state, gql1.6).
	Points map[string]int `json:"points,omitempty"`
	// CloseoutNotes are the GM's optional notes from closing the encounter out
	// (we5k.2.1); CompletedAt is when it was last closed out (complete or skipped), nil
	// while it isn't.
	CloseoutNotes string     `json:"closeout_notes,omitempty"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
	ReleasedAt    *time.Time `json:"released_at,omitempty"`
	// CombatPush is the latest push of this encounter's combat into lets-roll
	// (we5k.2.3). nil = never pushed.
	CombatPush *CombatPush `json:"combat_push,omitempty"`
	// Kills is the kill state of individual creatures, keyed by eb_monster_key
	// (we5k.2.4). It lives outside Content so the GM's full-replace PUT never
	// clobbers a kill lets-roll reported: only the kill endpoints change it.
	Kills map[string]Kill `json:"kills,omitempty"`
	// ReleasePush is the latest push of the released loot to party-treasure:
	// a receipt, or the error a GM can Retry past. nil = never pushed (6m14).
	ReleasePush *ReleasePush `json:"release_push,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
}

// ReleasePush records one attempt to push a released encounter's loot into the
// party pool. On success LedgerID/ItemCount are party-treasure's receipt; on
// failure Error says why and the receipt fields are empty.
type ReleasePush struct {
	At        time.Time `json:"at"`
	LedgerID  string    `json:"ledger_id,omitempty"`
	ItemCount int       `json:"item_count"`
	Error     string    `json:"error,omitempty"`
	// Empty: the package had nothing to move, so nothing was sent (tdqh).
	Empty bool `json:"empty,omitempty"`
}

// CombatPush records the latest push of an encounter's monsters into a lets-roll
// game. LetsRollEncounterID is lets-roll's encounter. Kept lists monsters a
// re-push would have removed but lets-roll kept, because they were damaged or
// killed (the SPA tells the GM).
type CombatPush struct {
	At                  time.Time     `json:"at"`
	LetsRollEncounterID int           `json:"lets_roll_encounter_id"`
	Kept                []KeptMonster `json:"kept,omitempty"`
}

// Kill is one creature's kill state. The latest change wins, by At, and EB's
// stored state is the record (Devon, 2026-11-10).
type Kill struct {
	Killed bool       `json:"killed"`
	At     time.Time  `json:"at"`
	Source KillSource `json:"source"`
}

type KillSource string

const (
	KillSourceEB       KillSource = "eb"
	KillSourceLetsRoll KillSource = "lets_roll"
)

// MonsterKey names creature n (1-based) of monster content item id, the key
// lets-roll syncs and reports kills by.
func MonsterKey(id string, n int) string { return fmt.Sprintf("%s:%d", id, n) }

// HasCreature reports whether key names a creature of one of the encounter's
// monster content items (count expanded, as the combat push does), rolled ones
// included.
func (e Encounter) HasCreature(key string) bool {
	for _, c := range e.WithRolls().Content { // gql1.5: rolled creatures too
		if c.Type != ContentMonster || c.Monster == nil {
			continue
		}
		for n := 1; n <= max(1, c.Monster.Count); n++ {
			if MonsterKey(c.ID, n) == key {
				return true
			}
		}
	}
	return false
}

// Moving is how many of line t move at release (77l2 live default): the GM's
// QtyMoving or exclusion state wins; otherwise gear from a creature that
// wasn't killed stays behind. A dangling FromCreature counts as no source.
func (e Encounter) Moving(t TreasureLine) int {
	if t.QtyMoving == nil && t.FromCreature != "" && e.HasCreature(t.FromCreature) && !e.Kills[t.FromCreature].Killed {
		return 0
	}
	return t.Moving()
}

// MarkKill stores k for key unless a change at least as new is already stored.
func (e *Encounter) MarkKill(key string, k Kill) bool {
	if cur, ok := e.Kills[key]; ok && !k.At.After(cur.At) {
		return false
	}
	if e.Kills == nil {
		e.Kills = map[string]Kill{}
	}
	e.Kills[key] = k
	return true
}

type KeptMonster struct {
	Key    string `json:"eb_monster_key"`
	Reason string `json:"reason"`
}

// Chapter is a subdivision of a campaign that groups encounters (like an
// adventure's chapters/parts). Stored per (campaign, chapter). Order drives the
// sidebar sort. Encounters reference a chapter via Encounter.ChapterID; an empty
// or dangling reference falls under a synthetic "Unsorted" group in the UI (the
// link is intentionally soft — see Encounter.ChapterID).
type Chapter struct {
	ID         string `json:"id"`
	Rev        string `json:"rev,omitempty"`         // see Encounter.Rev
	CampaignID string `json:"campaign_id,omitempty"` // the game, on /campaigns routes
	ModuleID   string `json:"module_id,omitempty"`   // on /modules routes
	Name       string `json:"name"`
	Order      int    `json:"order"`
	// PartyLevel/PartySize are the chapter's default expected party level and PC
	// count; encounters inherit them unless overridden. nil means the chapter
	// itself inherits from campaign settings. Raw override only — no resolution.
	// Full-replaced on update (like Encounter/CampaignSettings): a nil field
	// clears the override back to inherit. Partial-update callers (the sidebar
	// rename) must round-trip these or a rename would wipe them.
	PartyLevel *int `json:"party_level,omitempty"`
	PartySize  *int `json:"party_size,omitempty"`
	// MapPositions is the GM's hand-arranged chapter-map layout: a {encounter_id:{x,y}}
	// blob the connectivity map seeds node positions from. Opaque to the API (stored +
	// round-tripped, not interpreted); the frontend reconciles it against the current
	// rooms (auto-place added, prune removed).
	MapPositions json.RawMessage `json:"map_positions,omitempty"`
	MapImage     *MapImage       `json:"map_image,omitempty"`
	Source       *Source         `json:"source,omitempty"` // gql1.1
	Content      Story           `json:"content,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// MapImage is a chapter's uploaded battle-map background (muz0.1). Width/Height are
// the image's natural pixels. Rotation/Scale are display transforms only, so node
// positions don't shift when they change. URL is built by the server on read and
// is never stored or accepted.
type MapImage struct {
	Key      string  `json:"key"`
	URL      string  `json:"url,omitempty"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	Rotation int     `json:"rotation"`
	Scale    float64 `json:"scale"`
}

// MapImageInput is the client-writable map image (no url). Rotation and Scale are
// optional and default to 0 and 1.
type MapImageInput struct {
	Key      string   `json:"key"`
	Width    int      `json:"width"`
	Height   int      `json:"height"`
	Rotation *int     `json:"rotation,omitempty"`
	Scale    *float64 `json:"scale,omitempty"`
}

// Patch tells omit (keep), null (remove) and an object (set) apart, which a plain
// pointer can't: encoding/json decodes both omit and null to nil.
type Patch[T any] struct {
	Set   bool
	Value *T
}

func (p *Patch[T]) UnmarshalJSON(b []byte) error {
	p.Set = true
	if string(b) == "null" {
		p.Value = nil
		return nil
	}
	// A custom unmarshaler doesn't inherit the outer decoder's strictness.
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var v T
	if err := dec.Decode(&v); err != nil {
		return err
	}
	p.Value = &v
	return nil
}

type MapImagePatch = Patch[MapImageInput]

// MapRegion is an encounter's box on its chapter map (muz0.7), in the chapter map's
// flow coordinates (the same space as map_positions). The room view crops to it.
type MapRegion struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// maxMapCoord bounds a region: a maximum-size image at the maximum 4x scale.
const maxMapCoord = 4 * maxMapPixels

func (m MapRegion) Validate() error {
	if m.W <= 0 || m.H <= 0 || m.W > maxMapCoord || m.H > maxMapCoord {
		return fmt.Errorf("map_region.w and h must be between 1 and %d", maxMapCoord)
	}
	if m.X < -maxMapCoord || m.X > maxMapCoord || m.Y < -maxMapCoord || m.Y > maxMapCoord {
		return fmt.Errorf("map_region.x and y must be within ±%d", maxMapCoord)
	}
	return nil
}

// maxMapPixels bounds each side, well above any map a 15MB upload can hold.
const maxMapPixels = 32768

// Resolve validates the input against the chapter's key prefix and applies the
// defaults.
func (in MapImageInput) Resolve(keyPrefix string) (MapImage, error) {
	name, ok := strings.CutPrefix(in.Key, keyPrefix)
	if !ok || name == "" || strings.Contains(name, "/") {
		return MapImage{}, fmt.Errorf("map_image.key must be an object directly under %s", keyPrefix)
	}
	if in.Width <= 0 || in.Height <= 0 || in.Width > maxMapPixels || in.Height > maxMapPixels {
		return MapImage{}, fmt.Errorf("map_image.width and height must be between 1 and %d", maxMapPixels)
	}
	out := MapImage{Key: in.Key, Width: in.Width, Height: in.Height, Scale: 1}
	if in.Rotation != nil {
		switch *in.Rotation {
		case 0, 90, 180, 270:
			out.Rotation = *in.Rotation
		default:
			return MapImage{}, fmt.Errorf("map_image.rotation must be 0, 90, 180 or 270")
		}
	}
	if in.Scale != nil {
		if *in.Scale < 0.1 || *in.Scale > 4 {
			return MapImage{}, fmt.Errorf("map_image.scale must be between 0.1 and 4")
		}
		out.Scale = *in.Scale
	}
	return out, nil
}

// ChapterInput is the client-writable shape for create/update (server owns
// id/campaign/timestamps). Order + MapPositions are touch-only-when-supplied (omit =
// leave unchanged) so a rename/party edit that doesn't send them can't wipe them.
type ChapterInput struct {
	Rev          string           `json:"rev,omitempty"`
	Name         string           `json:"name"`
	Order        *int             `json:"order,omitempty"`
	PartyLevel   *int             `json:"party_level,omitempty"`
	PartySize    *int             `json:"party_size,omitempty"`
	MapPositions *json.RawMessage `json:"map_positions,omitempty"`
	MapImage     MapImagePatch    `json:"map_image"`
	Source       Patch[Source]    `json:"source"` // omit keeps, null clears (gql1.1)
	Content      StoryPatch       `json:"content"`
}

func (in ChapterInput) Validate() error {
	if in.Name == "" {
		return fmt.Errorf("name is required")
	}
	if err := in.Source.Value.Validate(""); err != nil {
		return err
	}
	if err := validateStoryPatch(in.Content); err != nil {
		return err
	}
	return validateParty(in.PartyLevel, in.PartySize)
}

// CampaignSettings holds per-campaign defaults that encounters/chapters inherit.
// It's a singleton per campaign (one item under CAMPAIGN#<id>). PartyLevel/
// PartySize are the base of the inheritance chain (campaign -> chapter ->
// encounter); nil means "unset", and the client falls back to an app default.
type CampaignSettings struct {
	CampaignID string     `json:"campaign_id,omitempty"` // the game, on /campaigns routes
	ModuleID   string     `json:"module_id,omitempty"`   // on /modules routes
	PartyLevel *int       `json:"party_level,omitempty"`
	PartySize  *int       `json:"party_size,omitempty"`
	Edition    *string    `json:"edition,omitempty"` // fe1z: "legacy" or "remastered"; nil = remastered first
	Content    Story      `json:"content,omitempty"` // the module's own text and pictures
	UpdatedAt  *time.Time `json:"updated_at,omitempty"`
	Rev        string     `json:"rev,omitempty"` // see Encounter.Rev
}

// CampaignSettingsInput is the client-writable shape (PUT replaces the settings, but keeps
// content that isn't sent; server owns campaign id + timestamp).
type CampaignSettingsInput struct {
	Rev        string     `json:"rev,omitempty"`
	PartyLevel *int       `json:"party_level,omitempty"`
	PartySize  *int       `json:"party_size,omitempty"`
	Edition    *string    `json:"edition,omitempty"`
	Content    StoryPatch `json:"content"`
}

func (in CampaignSettingsInput) Validate() error {
	if in.Edition != nil && *in.Edition != "legacy" && *in.Edition != "remastered" {
		return fmt.Errorf("edition must be legacy or remastered")
	}
	if err := validateStoryPatch(in.Content); err != nil {
		return err
	}
	return validateParty(in.PartyLevel, in.PartySize)
}

var validAdjustments = map[Adjustment]bool{AdjustmentNone: true, AdjustmentElite: true, AdjustmentWeak: true}
var validSaleClasses = map[SaleClass]bool{SaleNormal: true, SalePureTreasure: true}
var validTreasureStates = map[TreasureState]bool{TreasureIntact: true, TreasureConsumed: true, TreasureDestroyed: true, TreasureLeftBehind: true}
var validRoomTypes = map[RoomType]bool{
	RoomCombat: true, RoomHazard: true, RoomHaunt: true, RoomExploration: true,
	RoomSocial: true, RoomKnowledge: true, RoomEmpty: true,
}
var validExitKinds = map[ExitKind]bool{
	"": true, ExitLocked: true, ExitStuck: true, ExitOneWay: true, ExitStairs: true, ExitTeleport: true,
}
var validRewardKinds = map[RewardKind]bool{
	RewardInformation: true, RewardRitual: true, RewardAlly: true, RewardItem: true,
}
var validChallengeTypes = map[ChallengeType]bool{
	ChallengeMonster: true, ChallengeHazard: true, ChallengeAffliction: true,
	ChallengeSkillCheck: true, ChallengeMarkdown: true,
}
var validContentTypes = map[ContentType]bool{
	ContentMarkdown: true, ContentBoxText: true, ContentMonster: true, ContentHazard: true,
	ContentAffliction: true, ContentSkillCheck: true, ContentPool: true, ContentTreasure: true,
	ContentCoin: true, ContentXPAward: true, ContentReward: true, ContentImage: true,
	ContentResolution: true, ContentClue: true, ContentTable: true, ContentSubsystem: true, ContentObject: true,
}

// checkComplexity validates a hazard row's complexity, and clears it on any other
// row so a stray value can't persist (as adjustment does on a hazard).
func (m *MonsterEntry) checkComplexity(hazard bool, at string) error {
	if !hazard {
		m.Complexity = ""
	}
	switch m.Complexity {
	case "", "simple", "complex":
		return nil
	}
	return fmt.Errorf("%s: complexity must be simple or complex, not %q", at, m.Complexity)
}

// Per-payload validators, shared by the `content` list. Messages use a content[i]
// prefix supplied by the caller. Adjustment normalization mutates through the pointer.
func validateMonsterPayload(m *MonsterEntry, allowAdjustment bool, at string) error {
	// Content items save in-progress work — completeness is NOT required (ref/skill/label
	// may be blank while the GM is still filling a row in). Validation is structural only:
	// valid enums + non-negative numbers. See the content loop in Validate().
	if m.Count < 0 {
		return fmt.Errorf("%s: count must be >= 0", at)
	}
	if allowAdjustment {
		if m.Adjustment == "" {
			m.Adjustment = AdjustmentNone
		} else if !validAdjustments[m.Adjustment] {
			return fmt.Errorf("%s: invalid adjustment %q", at, m.Adjustment)
		}
	} else {
		m.Adjustment = AdjustmentNone
	}
	for j := range m.Loadout {
		if m.Loadout[j].Qty < 0 {
			return fmt.Errorf("%s.loadout[%d]: qty must be >= 0", at, j)
		}
	}
	return nil
}

func validateSkillCheckPayload(s *SkillCheck, at string) error {
	// skill + dc are both optional — a check can be authored before they're decided.
	if s.DC < 0 {
		return fmt.Errorf("%s: dc must be >= 0", at)
	}
	if s.Successes < 0 {
		return fmt.Errorf("%s: successes must be >= 0", at)
	}
	for j := range s.Alternatives {
		if s.Alternatives[j].DC < 0 {
			return fmt.Errorf("%s.alternative[%d]: dc must be >= 0", at, j)
		}
	}
	return nil
}

func validateTreasurePayload(t *TreasureLine, at string) error {
	if t.Qty < 0 {
		return fmt.Errorf("%s: qty must be >= 0", at)
	}
	if t.SaleClass == "" {
		t.SaleClass = SaleNormal
	} else if !validSaleClasses[t.SaleClass] {
		return fmt.Errorf("%s: invalid sale_class %q", at, t.SaleClass)
	}
	if t.State == "" {
		t.State = TreasureIntact
	} else if !validTreasureStates[t.State] {
		return fmt.Errorf("%s: invalid state %q", at, t.State)
	}
	if t.QtyMoving != nil && *t.QtyMoving < 0 {
		return fmt.Errorf("%s: qty_moving must be >= 0", at)
	}
	if !validDegrees[t.ValueDegree] {
		return fmt.Errorf("%s: invalid value_degree %q", at, t.ValueDegree)
	}
	if t.IdentifyDC < 0 {
		return fmt.Errorf("%s: identify_dc must be >= 0", at)
	}
	if v := t.ValueTiers; v != nil {
		for _, tier := range []*int{v.CritSuccess, v.Success, v.Failure, v.CritFailure} {
			if tier != nil && *tier < 0 {
				return fmt.Errorf("%s: value_tiers amounts must be >= 0", at)
			}
		}
	}
	return nil
}

// ContentGap names one content item that was STARTED but not finished — a monster
// row with no creature picked, a skill check with no DC, a labelless reward. ItemID
// + Type let the client jump to it; Missing lists the empty required fields in
// human terms ("creature", "DC", "pool name").
type ContentGap struct {
	ItemID  string      `json:"item_id"`
	Type    ContentType `json:"type"`
	Missing []string    `json:"missing"`
}

// IncompleteContent reports the half-filled content items in an encounter — the
// draft→done completeness gate (rvd4). This is DELIBERATELY separate from
// Validate(): a save accepts an in-progress item so no work is lost, but releasing
// (draft→done) is where the GM is driven to finish. It flags STARTED-but-unfinished
// rows, NOT missing categories — a room that's just a complete text block, or has no
// treasure by design, has no gaps. An empty content list has no gaps.
func IncompleteContent(items []ContentItem) []ContentGap {
	var gaps []ContentGap
	add := func(id string, t ContentType, missing ...string) {
		if len(missing) > 0 {
			gaps = append(gaps, ContentGap{ItemID: id, Type: t, Missing: missing})
		}
	}
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }
	for _, c := range items {
		var m []string
		switch c.Type {
		case ContentMarkdown, ContentBoxText:
			if c.Markdown == nil || blank(c.Markdown.Body) {
				m = append(m, "text")
			}
		case ContentMonster, ContentHazard, ContentAffliction:
			if c.Monster == nil || c.Monster.Ref.isEmpty() {
				m = append(m, creatureFieldLabel(c.Type))
			}
			if c.Monster != nil && c.Monster.Count < 1 {
				m = append(m, "count")
			}
			if c.Monster != nil {
				for _, lo := range c.Monster.Loadout {
					if lo.Ref.isEmpty() {
						m = append(m, "equipment item")
						break
					}
				}
			}
		case ContentImage:
			if c.Image == nil || blank(c.Image.Key) {
				m = append(m, "image")
			}
		case ContentSkillCheck:
			s := c.SkillCheck
			if s == nil || blank(s.Skill) {
				m = append(m, "skill")
			}
			if s == nil || s.DC < 1 {
				m = append(m, "DC")
			}
			if s != nil {
				for _, alt := range s.Alternatives {
					if blank(alt.Skill) || alt.DC < 1 {
						m = append(m, "alternative skill/DC")
						break
					}
				}
			}
		case ContentPool:
			if c.Pool == nil || blank(c.Pool.Name) {
				m = append(m, "pool name")
			}
			if c.Pool != nil && c.Pool.Gate != nil {
				if blank(c.Pool.Gate.Skill) {
					m = append(m, "gate skill")
				}
				if c.Pool.Gate.DC < 1 {
					m = append(m, "gate DC")
				}
			}
		case ContentTreasure:
			if c.Treasure == nil || c.Treasure.Ref.isEmpty() {
				m = append(m, "item")
			}
			if c.Treasure != nil && c.Treasure.Qty < 1 {
				m = append(m, "quantity")
			}
		case ContentCoin:
			if c.Coin == nil || (c.Coin.CP == 0 && c.Coin.SP == 0 && c.Coin.GP == 0 && c.Coin.PP == 0) {
				m = append(m, "amount")
			}
		case ContentXPAward:
			if c.XPAward == nil || c.XPAward.Amount < 1 {
				m = append(m, "XP amount")
			}
		case ContentResolution:
			if c.Resolution == nil || blank(c.Resolution.Name) {
				m = append(m, "name")
			}
		case ContentClue:
			if c.Clue == nil || blank(c.Clue.Name) {
				m = append(m, "name")
			}
		case ContentSubsystem:
			if c.Subsystem == nil || blank(c.Subsystem.Name) {
				m = append(m, "name")
			}
		case ContentObject:
			if c.Object == nil || blank(c.Object.Name) {
				m = append(m, "name")
			}
		case ContentReward:
			if c.Reward == nil || !validRewardKinds[c.Reward.Kind] {
				m = append(m, "kind")
			}
			if c.Reward == nil || blank(c.Reward.Label) {
				m = append(m, "label")
			}
		}
		add(c.ID, c.Type, m...)
	}
	return gaps
}

// creatureFieldLabel names the "pick a thing" field per creature-ish content type.
func creatureFieldLabel(t ContentType) string {
	switch t {
	case ContentHazard:
		return "hazard"
	case ContentAffliction:
		return "affliction"
	default:
		return "creature"
	}
}

// EncounterInput is the client-writable shape for create/update. Keeping it
// separate from Encounter is the invariant: server-owned fields (id, campaign,
// status lifecycle, timestamps) simply aren't in this struct, so a client can't
// set them — the handler maps the validated input onto a server-owned Encounter.
type EncounterInput struct {
	Rev             string          `json:"rev,omitempty"`
	Name            string          `json:"name"`
	ChapterID       string          `json:"chapter_id,omitempty"`
	Description     string          `json:"description,omitempty"`
	TextBlocks      []TextBlock     `json:"text_blocks,omitempty"`
	ChallengeBlocks []TextBlock     `json:"challenge_blocks,omitempty"`
	Notes           string          `json:"notes,omitempty"`
	Monsters        []MonsterEntry  `json:"monsters,omitempty"`
	Hazards         []MonsterEntry  `json:"hazards,omitempty"`
	Afflictions     []MonsterEntry  `json:"afflictions,omitempty"`
	Treasure        []TreasureLine  `json:"treasure,omitempty"`
	TreasurePools   []TreasurePool  `json:"treasure_pools,omitempty"`
	XPAwards        []XPAward       `json:"xp_awards,omitempty"`
	RoomType        RoomType        `json:"room_type,omitempty"`
	Rewards         []Reward        `json:"rewards,omitempty"`
	SkillChecks     []SkillCheck    `json:"skill_checks,omitempty"`
	Challenges      []ChallengeItem `json:"challenges,omitempty"`
	Content         []ContentItem   `json:"content,omitempty"`
	Exits           []Exit          `json:"exits,omitempty"`
	Currency        Currency        `json:"currency"`
	// PartyLevel/PartySize override the inherited expected-party values; nil
	// leaves the encounter inheriting from its chapter/campaign.
	PartyLevel *int `json:"party_level,omitempty"`
	PartySize  *int `json:"party_size,omitempty"`
	// CloseoutNotes is omit-keeps (nil leaves it): a client that predates it
	// (an old cached SPA tab) must not wipe the GM's close-out notes on autosave.
	CloseoutNotes *string `json:"closeout_notes,omitempty"`
	// Preconditions/Repeats are omit-keeps (nil leaves them) for the same reason.
	Preconditions *[]Precondition `json:"preconditions,omitempty"`
	Repeats       *string         `json:"repeats,omitempty"`
	// PrintedThreat is omit-keeps; "" clears (gql1.3).
	PrintedThreat *string `json:"printed_threat,omitempty"`
	// Variants, TreasureBundles and Variant (play state) are omit-keeps (gql1.4).
	Variants        *[]EncounterVariant `json:"variants,omitempty"`
	TreasureBundles *int                `json:"treasure_bundles,omitempty"`
	Variant         *string             `json:"variant,omitempty"`
	Resolutions     *[]string           `json:"resolutions,omitempty"` // omit-keeps (n4ol)
	Found           *[]string           `json:"found,omitempty"`       // omit-keeps (gql1.10)
	Rolled          *map[string][]Roll  `json:"rolled,omitempty"`      // omit-keeps (gql1.5)
	Points          *map[string]int     `json:"points,omitempty"`      // omit-keeps (gql1.6)
	// Status is honored only by update, and only among prepared/executing/complete/skipped
	// (legacy draft/run accepted; release has its own endpoint). Empty means
	// "leave unchanged".
	Status Status `json:"status,omitempty"`
	// Unlike the fields above, these are omit-keeps (null clears), so a save that
	// doesn't know about the map can't wipe it.
	MapRegion Patch[MapRegion] `json:"map_region"`
	// Source is omit-keeps, null clears (gql1.1), so a client that predates it keeps it.
	Source   Patch[Source] `json:"source"`
	MapImage MapImagePatch `json:"map_image"`
}

// Validate checks and normalizes the input in place: it fills default enum
// values (so unset never persists as "") and rejects illegal states —
// including a monster/treasure line whose ref points at no content.
func (in *EncounterInput) Validate() error {
	if in.Name == "" {
		return fmt.Errorf("name is required")
	}
	if err := in.checkLabRecords(); err != nil {
		return err
	}
	in.keepRowImages()
	for i := range in.Monsters {
		m := &in.Monsters[i]
		m.Complexity = ""
		if m.Count < 1 {
			return fmt.Errorf("monster[%d]: count must be >= 1", i)
		}
		if m.Ref.isEmpty() {
			return fmt.Errorf("monster[%d]: ref must reference content (entry_id, game_id, base, or json)", i)
		}
		if m.Adjustment == "" {
			m.Adjustment = AdjustmentNone
		} else if !validAdjustments[m.Adjustment] {
			return fmt.Errorf("monster[%d]: invalid adjustment %q", i, m.Adjustment)
		}
		for j := range m.Loadout {
			l := &m.Loadout[j]
			if l.Qty < 1 {
				return fmt.Errorf("monster[%d].loadout[%d]: qty must be >= 1", i, j)
			}
			if l.Ref.isEmpty() {
				return fmt.Errorf("monster[%d].loadout[%d]: ref must reference content", i, j)
			}
		}
	}
	// Hazards reuse MonsterEntry (ref + count; a haunt/hazard has no elite/weak, so
	// adjustment normalizes to none). Same ref/count invariants as monsters.
	for i := range in.Hazards {
		h := &in.Hazards[i]
		if h.Count < 1 {
			return fmt.Errorf("hazard[%d]: count must be >= 1", i)
		}
		if h.Ref.isEmpty() {
			return fmt.Errorf("hazard[%d]: ref must reference content (entry_id, game_id, base, or json)", i)
		}
		// A hazard has no elite/weak — force none so a stray adjustment can't persist.
		h.Adjustment = AdjustmentNone
		if err := h.checkComplexity(true, fmt.Sprintf("hazard[%d]", i)); err != nil {
			return err
		}
	}
	// Afflictions (curses/diseases) reuse MonsterEntry the same way — ref + count, no
	// elite/weak.
	for i := range in.Afflictions {
		a := &in.Afflictions[i]
		if a.Count < 1 {
			return fmt.Errorf("affliction[%d]: count must be >= 1", i)
		}
		if a.Ref.isEmpty() {
			return fmt.Errorf("affliction[%d]: ref must reference content (entry_id, game_id, base, or json)", i)
		}
		a.Adjustment = AdjustmentNone
		a.Complexity = ""
	}
	for i := range in.Treasure {
		t := &in.Treasure[i]
		if t.Qty < 1 {
			return fmt.Errorf("treasure[%d]: qty must be >= 1", i)
		}
		if t.Ref.isEmpty() {
			return fmt.Errorf("treasure[%d]: ref must reference content (entry_id, game_id, base, or json)", i)
		}
		if t.SaleClass == "" {
			t.SaleClass = SaleNormal
		} else if !validSaleClasses[t.SaleClass] {
			return fmt.Errorf("treasure[%d]: invalid sale_class %q", i, t.SaleClass)
		}
		if t.State == "" {
			t.State = TreasureIntact
		} else if !validTreasureStates[t.State] {
			return fmt.Errorf("treasure[%d]: invalid state %q", i, t.State)
		}
		if t.QtyMoving != nil && *t.QtyMoving < 0 {
			return fmt.Errorf("treasure[%d]: qty_moving must be >= 0", i)
		}
		if !validDegrees[t.ValueDegree] {
			return fmt.Errorf("treasure[%d]: invalid value_degree %q", i, t.ValueDegree)
		}
		if t.IdentifyDC < 0 {
			return fmt.Errorf("treasure[%d]: identify_dc must be >= 0", i)
		}
		if v := t.ValueTiers; v != nil {
			anySet := false
			for _, tier := range []*int{v.CritSuccess, v.Success, v.Failure, v.CritFailure} {
				if tier != nil {
					anySet = true
					if *tier < 0 {
						return fmt.Errorf("treasure[%d]: value_tiers amounts must be >= 0", i)
					}
				}
			}
			if !anySet {
				return fmt.Errorf("treasure[%d]: value_tiers must set at least one tier", i)
			}
		}
		// PoolID is intentionally not validated against TreasurePools — a dangling
		// pool_id renders under the default pool, so deleting a pool never orphans loot.
	}
	for i := range in.TreasurePools {
		p := &in.TreasurePools[i]
		if p.ID == "" {
			return fmt.Errorf("treasure_pool[%d]: id is required", i)
		}
		// A present gate is a real discovery check — reject an empty {} that would
		// round-trip as a gate on no skill at DC 0 (indistinguishable from ungated).
		if g := p.Gate; g != nil {
			if g.Skill == "" {
				return fmt.Errorf("treasure_pool[%d]: gate requires a skill", i)
			}
			if g.DC < 1 {
				return fmt.Errorf("treasure_pool[%d]: gate dc must be >= 1", i)
			}
		}
	}
	for i := range in.XPAwards {
		if in.XPAwards[i].Amount < 1 {
			return fmt.Errorf("xp_award[%d]: amount must be >= 1", i)
		}
	}
	for i, e := range in.Exits {
		if !validExitKinds[e.Kind] {
			return fmt.Errorf("exit[%d]: invalid kind %q", i, e.Kind)
		}
	}
	if in.RoomType == "" {
		in.RoomType = RoomCombat
	} else if !validRoomTypes[in.RoomType] {
		return fmt.Errorf("invalid room_type %q", in.RoomType)
	}
	for i := range in.Rewards {
		r := &in.Rewards[i]
		if r.Kind == "" {
			return fmt.Errorf("reward[%d]: kind is required", i)
		}
		if !validRewardKinds[r.Kind] {
			return fmt.Errorf("reward[%d]: invalid kind %q", i, r.Kind)
		}
		if r.Label == "" {
			return fmt.Errorf("reward[%d]: label is required", i)
		}
	}
	for i := range in.SkillChecks {
		s := &in.SkillChecks[i]
		if s.Skill == "" {
			return fmt.Errorf("skill_check[%d]: skill is required", i)
		}
		if s.DC < 1 {
			return fmt.Errorf("skill_check[%d]: dc must be >= 1", i)
		}
		if s.Successes < 0 {
			return fmt.Errorf("skill_check[%d]: successes must be >= 0", i)
		}
		for j := range s.Alternatives {
			a := &s.Alternatives[j]
			if a.Skill == "" {
				return fmt.Errorf("skill_check[%d].alternative[%d]: skill is required", i, j)
			}
			if a.DC < 1 {
				return fmt.Errorf("skill_check[%d].alternative[%d]: dc must be >= 1", i, j)
			}
		}
	}
	// Challenges is the unified successor to the arrays above; validate each entry by
	// type using the same per-kind rules. The client sends only complete items (empty
	// placeholders are dropped on save, like today's monster rows), so strict here.
	for i := range in.Challenges {
		c := &in.Challenges[i]
		if !validChallengeTypes[c.Type] {
			return fmt.Errorf("challenge[%d]: invalid type %q", i, c.Type)
		}
		switch c.Type {
		case ChallengeMonster, ChallengeHazard, ChallengeAffliction:
			m := c.Monster
			if m == nil {
				return fmt.Errorf("challenge[%d]: %s requires a monster payload", i, c.Type)
			}
			if m.Count < 1 {
				return fmt.Errorf("challenge[%d]: count must be >= 1", i)
			}
			if m.Ref.isEmpty() {
				return fmt.Errorf("challenge[%d]: ref must reference content (entry_id, game_id, base, or json)", i)
			}
			if err := m.checkComplexity(c.Type == ChallengeHazard, fmt.Sprintf("challenge[%d]", i)); err != nil {
				return err
			}
			// Only a monster can be elite/weak; a hazard/affliction normalizes to none.
			if c.Type == ChallengeMonster {
				if m.Adjustment == "" {
					m.Adjustment = AdjustmentNone
				} else if !validAdjustments[m.Adjustment] {
					return fmt.Errorf("challenge[%d]: invalid adjustment %q", i, m.Adjustment)
				}
			} else {
				m.Adjustment = AdjustmentNone
			}
			for j := range m.Loadout {
				l := &m.Loadout[j]
				if l.Qty < 1 {
					return fmt.Errorf("challenge[%d].loadout[%d]: qty must be >= 1", i, j)
				}
				if l.Ref.isEmpty() {
					return fmt.Errorf("challenge[%d].loadout[%d]: ref must reference content", i, j)
				}
			}
		case ChallengeSkillCheck:
			s := c.SkillCheck
			if s == nil {
				return fmt.Errorf("challenge[%d]: skill_check requires a skill_check payload", i)
			}
			if s.Skill == "" {
				return fmt.Errorf("challenge[%d]: skill is required", i)
			}
			if s.DC < 1 {
				return fmt.Errorf("challenge[%d]: dc must be >= 1", i)
			}
			if s.Successes < 0 {
				return fmt.Errorf("challenge[%d]: successes must be >= 0", i)
			}
			for j := range s.Alternatives {
				a := &s.Alternatives[j]
				if a.Skill == "" {
					return fmt.Errorf("challenge[%d].alternative[%d]: skill is required", i, j)
				}
				if a.DC < 1 {
					return fmt.Errorf("challenge[%d].alternative[%d]: dc must be >= 1", i, j)
				}
			}
		case ChallengeMarkdown:
			if c.Markdown == nil {
				return fmt.Errorf("challenge[%d]: markdown requires a markdown payload", i)
			}
		}
	}
	// Content is the single ordered "Encounter" list; validate each entry by type. Like
	// the arrays above, the client drops empty placeholders before saving, so strict here.
	for i := range in.Content {
		c := &in.Content[i]
		at := fmt.Sprintf("content[%d]", i)
		if !validContentTypes[c.Type] {
			return fmt.Errorf("%s: invalid type %q", at, c.Type)
		}
		if err := c.Source.Validate(at + ": "); err != nil {
			return err
		}
		switch c.Type {
		case ContentMarkdown, ContentBoxText:
			if c.Markdown == nil {
				return fmt.Errorf("%s: %s requires a markdown payload", at, c.Type)
			}
		case ContentMonster, ContentHazard, ContentAffliction:
			if c.Monster == nil {
				return fmt.Errorf("%s: %s requires a monster payload", at, c.Type)
			}
			if err := validateMonsterPayload(c.Monster, c.Type == ContentMonster, at); err != nil {
				return err
			}
			if err := c.Monster.checkComplexity(c.Type == ContentHazard, at); err != nil {
				return err
			}
		case ContentImage:
			if c.Image == nil {
				return fmt.Errorf("%s: image requires an image payload", at)
			}
			c.Image.URL = "" // read-only
		case ContentSkillCheck:
			if c.SkillCheck == nil {
				return fmt.Errorf("%s: skill_check requires a skill_check payload", at)
			}
			if err := validateSkillCheckPayload(c.SkillCheck, at); err != nil {
				return err
			}
		case ContentPool:
			if c.Pool == nil {
				return fmt.Errorf("%s: pool requires a pool payload", at)
			}
			if g := c.Pool.Gate; g != nil && g.DC < 0 {
				return fmt.Errorf("%s: pool gate dc must be >= 0", at)
			}
		case ContentTreasure:
			if c.Treasure == nil {
				return fmt.Errorf("%s: treasure requires a treasure payload", at)
			}
			if err := validateTreasurePayload(c.Treasure, at); err != nil {
				return err
			}
		case ContentCoin:
			if c.Coin == nil {
				return fmt.Errorf("%s: coin requires a coin payload", at)
			}
			for _, amt := range []int{c.Coin.CP, c.Coin.SP, c.Coin.GP, c.Coin.PP} {
				if amt < 0 {
					return fmt.Errorf("%s: coin amounts must be >= 0", at)
				}
			}
			if c.Coin.State != "" && !validTreasureStates[c.Coin.State] {
				return fmt.Errorf("%s: invalid coin state %q", at, c.Coin.State)
			}
		case ContentXPAward:
			if c.XPAward == nil {
				return fmt.Errorf("%s: xp_award requires a payload", at)
			}
			if c.XPAward.Amount < 0 {
				return fmt.Errorf("%s: xp_award amount must be >= 0", at)
			}
		case ContentResolution:
			if c.Resolution == nil {
				return fmt.Errorf("%s: resolution requires a resolution payload", at)
			}
		case ContentClue:
			if c.Clue == nil {
				return fmt.Errorf("%s: clue requires a clue payload", at)
			}
			if c.Clue.Check != nil {
				if err := validateSkillCheckPayload(c.Clue.Check, at+".clue.check"); err != nil {
					return err
				}
			}
		case ContentObject:
			if c.Object == nil {
				return fmt.Errorf("%s: object requires an object payload", at)
			}
			if err := validateObjectPayload(c.Object, at); err != nil {
				return err
			}
		case ContentSubsystem:
			if c.Subsystem == nil {
				return fmt.Errorf("%s: subsystem requires a subsystem payload", at)
			}
			if err := validateSubsystemPayload(c.Subsystem, at); err != nil {
				return err
			}
		case ContentTable:
			if c.Table == nil {
				return fmt.Errorf("%s: table requires a table payload", at)
			}
			if err := validateTablePayload(c.Table, at); err != nil {
				return err
			}
		case ContentReward:
			if c.Reward == nil {
				return fmt.Errorf("%s: reward requires a reward payload", at)
			}
			if c.Reward.Kind != "" && !validRewardKinds[c.Reward.Kind] {
				return fmt.Errorf("%s: invalid reward kind %q", at, c.Reward.Kind)
			}
		}
	}
	// Exits are NOT validated for content: a blank exit row (no target, no label) is a
	// legitimate placeholder the GM adds via "+ exit" and fills in later, so it must
	// persist rather than be dropped/rejected. Stored as-is; the frontend's connectivity
	// map simply renders nothing for a blank exit.
	for _, c := range []int{in.Currency.CP, in.Currency.SP, in.Currency.GP, in.Currency.PP} {
		if c < 0 {
			return fmt.Errorf("currency amounts must be >= 0")
		}
	}
	if err := in.Source.Value.Validate(""); err != nil {
		return err
	}
	if b := in.TreasureBundles; b != nil && *b < 0 {
		return fmt.Errorf("treasure_bundles can't be negative")
	}
	if t := in.PrintedThreat; t != nil && !validThreats[*t] {
		return fmt.Errorf("printed_threat must be trivial, low, moderate, severe or extreme")
	}
	if in.MapRegion.Value != nil {
		if err := in.MapRegion.Value.Validate(); err != nil {
			return err
		}
	}
	return validateParty(in.PartyLevel, in.PartySize)
}

// validateParty checks the optional expected-party fields shared by encounters,
// chapters, and campaign settings. nil means "inherit from the level above" and
// is always allowed; when set, the values must be sane — PF2e levels run 1–20
// (the span of the treasure/XP tables) and a party has at least one PC.
func validateParty(level, size *int) error {
	if level != nil && (*level < 1 || *level > 20) {
		return fmt.Errorf("party_level must be between 1 and 20")
	}
	if size != nil && *size < 1 {
		return fmt.Errorf("party_size must be >= 1")
	}
	return nil
}
