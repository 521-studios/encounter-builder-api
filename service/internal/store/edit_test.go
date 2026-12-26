package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// failing is a fakeDynamo whose reads or saves fail.
type failing struct {
	*fakeDynamo
	get, put   error
	consistent bool
	gets       int
}

func (f *failing) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.gets++
	f.consistent = in.ConsistentRead != nil && *in.ConsistentRead
	if f.get != nil {
		return nil, f.get
	}
	return f.fakeDynamo.GetItem(ctx, in, o...)
}

func (f *failing) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, f.put
}

func TestEditModuleEncounter(t *testing.T) {
	ctx := context.Background()
	stored := func(t *testing.T, f *fakeDynamo) string {
		t.Helper()
		b, err := PayloadJSON(f.items["MODULE#m\x00ENCOUNTER#e"])
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	setup := func(t *testing.T, payload string) (*fakeDynamo, *Store) {
		t.Helper()
		f := newFake()
		it, err := item(modulePK("m"), encounterSK("e"), json.RawMessage(payload))
		if err != nil {
			t.Fatal(err)
		}
		it["other"] = &types.AttributeValueMemberBOOL{Value: true}
		f.items["MODULE#m\x00ENCOUNTER#e"] = it
		return f, New(f, "t")
	}
	addX := func(b json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(strings.Replace(string(b), "{", `{"x":1,`, 1)), nil
	}

	t.Run("keeps unknown fields and the item's other attributes", func(t *testing.T) {
		f, st := setup(t, `{"unknown":[1.50]}`)
		if err := st.EditModuleEncounter(ctx, "m", "e", addX); err != nil {
			t.Fatal(err)
		}
		if got := stored(t, f); got != `{"x":1,"unknown":[1.50]}` {
			t.Errorf("stored %s", got)
		}
		if f.items["MODULE#m\x00ENCOUNTER#e"]["other"] == nil {
			t.Error("dropped another attribute")
		}
	})
	t.Run("reads and writes a gzipped payload", func(t *testing.T) {
		big := `{"n":"` + strings.Repeat("a", maxPayload) + `"}`
		f, st := setup(t, big)
		if err := st.EditModuleEncounter(ctx, "m", "e", addX); err != nil {
			t.Fatal(err)
		}
		if got := stored(t, f); got != `{"x":1,`+big[1:] {
			t.Errorf("stored %.40s…", got)
		}
	})
	t.Run("edits again over a save that landed in between", func(t *testing.T) {
		f, st := setup(t, `{"v":1}`)
		saves := 0
		f.beforeEdit = func() {
			if saves++; saves == 1 {
				f.items["MODULE#m\x00ENCOUNTER#e"]["payload"] = &types.AttributeValueMemberS{Value: `{"v":2}`}
			}
		}
		if err := st.EditModuleEncounter(ctx, "m", "e", addX); err != nil {
			t.Fatal(err)
		}
		if got := stored(t, f); got != `{"x":1,"v":2}` {
			t.Errorf("stored %s", got)
		}
	})
	t.Run("gives up, writing nothing, when it keeps changing", func(t *testing.T) {
		f, st := setup(t, `{"v":0}`)
		n := 0
		f.beforeEdit = func() {
			n++
			f.items["MODULE#m\x00ENCOUNTER#e"]["payload"] = &types.AttributeValueMemberS{Value: `{"v":` + strings.Repeat("1", n) + `}`}
		}
		if err := st.EditModuleEncounter(ctx, "m", "e", addX); !errors.Is(err, ErrConflict) {
			t.Errorf("err = %v", err)
		}
		if got := stored(t, f); n != editTries || got != `{"v":111}` {
			t.Errorf("%d tries, stored %s", n, got)
		}
	})
	t.Run("deleted, before or during", func(t *testing.T) {
		f, st := setup(t, `{"v":1}`)
		if err := st.EditModuleEncounter(ctx, "m", "nope", addX); !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v", err)
		}
		f.beforeEdit = func() { delete(f.items, "MODULE#m\x00ENCOUNTER#e") }
		if err := st.EditModuleEncounter(ctx, "m", "e", addX); !errors.Is(err, ErrNotFound) || len(f.items) != 0 {
			t.Errorf("err = %v, %d items", err, len(f.items))
		}
	})
	t.Run("an edit's error writes nothing", func(t *testing.T) {
		f, st := setup(t, `{"v":1}`)
		bad := errors.New("bad")
		if err := st.EditModuleEncounter(ctx, "m", "e", func(json.RawMessage) (json.RawMessage, error) { return nil, bad }); !errors.Is(err, bad) {
			t.Errorf("err = %v", err)
		}
		if got := stored(t, f); got != `{"v":1}` {
			t.Errorf("stored %s", got)
		}
	})
	t.Run("a failed read or save is returned, not tried again", func(t *testing.T) {
		down := errors.New("throttled")
		for _, db := range []*failing{{get: down}, {put: down}} {
			db.fakeDynamo, _ = setup(t, `{"v":1}`)
			if err := New(db, "t").EditModuleEncounter(ctx, "m", "e", addX); !errors.Is(err, down) || db.gets != 1 {
				t.Errorf("err = %v after %d reads", err, db.gets)
			}
			if !db.consistent {
				t.Error("the read can miss a save made just before it")
			}
		}
	})
	t.Run("an unreadable payload, or one grown too large, is left alone", func(t *testing.T) {
		f, st := setup(t, `{"v":1}`)
		f.items["MODULE#m\x00ENCOUNTER#e"]["payload"] = &types.AttributeValueMemberS{Value: `{"v":`}
		if err := st.EditModuleEncounter(ctx, "m", "e", addX); err == nil {
			t.Error("unreadable: no error")
		}
		f, st = setup(t, `{"v":1}`)
		noise := make([]byte, maxPayload)
		_, _ = rand.Read(noise)
		err := st.EditModuleEncounter(ctx, "m", "e", func(json.RawMessage) (json.RawMessage, error) { return json.Marshal(noise) })
		if !errors.Is(err, ErrTooLarge) || stored(t, f) != `{"v":1}` {
			t.Errorf("too large: err = %v, stored %.40s", err, stored(t, f))
		}
	})
}
