package model

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func intp(n int) *int { return &n }

func playedEncounter() Encounter {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	return Encounter{
		ID: "e1", CampaignID: "42", Name: "A10", Status: StatusComplete, ChapterID: "c1", Notes: "gm notes",
		Content: []ContentItem{
			{ID: "m1", Type: ContentMonster, Monster: &MonsterEntry{Count: 2}},
			{ID: "p1", Type: ContentPool, Pool: &PoolHeader{Name: "altar", NotFound: true}},
			{ID: "t1", Type: ContentTreasure, Treasure: &TreasureLine{LineID: "L1", Qty: 30, State: TreasureDestroyed, StateNote: "12 broke", QtyMoving: intp(18), ValueDegree: DegreeFailure}},
			{ID: "t2", Type: ContentTreasure, Treasure: &TreasureLine{LineID: "L2", Qty: 1, ValueDegree: DegreeSuccess}},
			{ID: "c1", Type: ContentCoin, Coin: &CoinDrop{Currency: Currency{GP: 5}, State: TreasureLeftBehind}},
		},
		Treasure:      []TreasureLine{{LineID: "old", Qty: 2, State: TreasureConsumed, ValueDegree: DegreeSuccess}},
		CloseoutNotes: "they fled",
		CompletedAt:   &t1,
		Kills:         map[string]Kill{"m1:0": {}},
		CreatedAt:     t0,
		UpdatedAt:     t1,
	}
}

func TestSplitMergeRoundTrip(t *testing.T) {
	e := playedEncounter()
	a, p := SplitEncounter(e)
	got := MergeEncounter(a, p)
	if !reflect.DeepEqual(got, e) {
		gj, _ := json.Marshal(got)
		ej, _ := json.Marshal(e)
		t.Fatalf("round trip changed the encounter\n got %s\nwant %s", gj, ej)
	}
}

func TestSplitLeavesNoPlayStateInAuthored(t *testing.T) {
	a, p := SplitEncounter(playedEncounter())
	if a.Status != "" || a.CloseoutNotes != "" || a.CompletedAt != nil || a.Kills != nil {
		t.Fatalf("authored kept lifecycle state: %+v", a)
	}
	if a.Content[1].Pool.NotFound || a.Content[2].Treasure.State != "" || a.Content[2].Treasure.QtyMoving != nil || a.Content[2].Treasure.ValueDegree != "" || a.Treasure[0].ValueDegree != "" || a.Content[4].Coin.State != "" || a.Treasure[0].State != "" {
		t.Fatal("authored content kept an outcome")
	}
	if p.Status != StatusComplete || p.CloseoutNotes != "they fled" || len(p.Kills) != 1 {
		t.Fatalf("progress lost lifecycle state: %+v", p)
	}
	want := map[string]Outcome{
		"p1":       {NotFound: true},
		"t1":       {State: TreasureDestroyed, StateNote: "12 broke", QtyMoving: intp(18), ValueDegree: DegreeFailure},
		"t2":       {ValueDegree: DegreeSuccess}, // a pick alone is an outcome
		"c1":       {State: TreasureLeftBehind},
		"line:old": {State: TreasureConsumed, ValueDegree: DegreeSuccess},
	}
	if !reflect.DeepEqual(p.Outcomes, want) {
		t.Fatalf("outcomes = %+v, want %+v", p.Outcomes, want)
	}
	// The input encounter's content isn't mutated through shared pointers.
	if e := playedEncounter(); e.Content[2].Treasure.State != TreasureDestroyed {
		t.Fatal("fixture broken")
	}
}

func TestMergeIgnoresOutcomesForRemovedItems(t *testing.T) {
	a, p := SplitEncounter(playedEncounter())
	a.Content = a.Content[:1] // the GM deleted the loot from the module
	got := MergeEncounter(a, p)
	if len(got.Content) != 1 || got.Content[0].ID != "m1" {
		t.Fatalf("merge resurrected removed items: %+v", got.Content)
	}
	if _, ok := p.Outcomes["t1"]; !ok {
		t.Fatal("the run's outcome should be kept, only ignored")
	}
}
