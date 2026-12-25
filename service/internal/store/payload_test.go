package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// hm8b: a payload over DynamoDB's item limit is stored gzipped, by every writer, and
// reads back whole; one that fits stays plain JSON.
func TestOversizedPayloadIsGzipped(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	st := New(f, "t")
	big := strings.Repeat("goblin ", maxPayload/7+1)

	if err := st.Put(ctx, model.Encounter{CampaignID: "c", ID: "e", Name: big}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutModuleEncounter(ctx, "m", model.Encounter{ID: "e", Name: big}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutProgress(ctx, "r", model.Progress{EncounterID: "e", Status: model.StatusPrepared, CloseoutNotes: big}); err != nil {
		t.Fatal(err)
	}
	if len(f.items) != 3 {
		t.Fatalf("items = %d", len(f.items))
	}
	for k, it := range f.items {
		if p, ok := it["payload"].(*types.AttributeValueMemberB); !ok || len(p.Value) > maxPayload {
			t.Errorf("%q: payload is %T", k, it["payload"])
		}
	}
	a, errA := st.Get(ctx, "c", "e")
	b, errB := st.ListModuleEncounters(ctx, "m")
	p, errP := st.GetProgress(ctx, "r", "e")
	if err := errors.Join(errA, errB, errP); err != nil {
		t.Fatal(err)
	}
	if a.Name != big || len(b) != 1 || b[0].Name != big || p.CloseoutNotes != big {
		t.Fatal("a gzipped payload read back changed")
	}

	if err := st.PutModuleEncounter(ctx, "m", model.Encounter{ID: "e", Name: "small"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.items[modulePK("m")+"\x00"+skPrefix+"e"]["payload"].(*types.AttributeValueMemberS); !ok {
		t.Fatal("a payload that fits should be plain JSON")
	}
}

func TestPayloadTooLargeEvenGzipped(t *testing.T) {
	random := make([]byte, maxPayload)
	_, _ = rand.Read(random)
	big := base64.StdEncoding.EncodeToString(random)
	ctx, f := context.Background(), newFake()
	st := New(f, "t")
	for name, err := range map[string]error{
		"encounter":        st.Put(ctx, model.Encounter{CampaignID: "c", ID: "e", Name: big}),
		"module encounter": st.PutModuleEncounter(ctx, "m", model.Encounter{ID: "e", Name: big}),
		"progress":         st.PutProgress(ctx, "r", model.Progress{EncounterID: "e", CloseoutNotes: big}),
	} {
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge", name, err)
		}
	}
	if len(f.items) != 0 {
		t.Errorf("a refused save wrote %d items", len(f.items))
	}
}

func TestDecodePayloadRefusesABadOne(t *testing.T) {
	var bomb bytes.Buffer
	zw := gzip.NewWriter(&bomb)
	_, _ = zw.Write([]byte(`{"name":"` + strings.Repeat("a", maxDecoded) + `"}`))
	_ = zw.Close()
	for name, b := range map[string][]byte{"over maxDecoded": bomb.Bytes(), "not gzip": []byte("{}"), "cut short": bomb.Bytes()[:bomb.Len()/2]} {
		if _, err := decodePayload[model.Encounter](map[string]types.AttributeValue{"payload": &types.AttributeValueMemberB{Value: b}}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
