package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/store"
)

type fakeItems struct {
	d       store.PersonData
	deleted bool
	err     error
}

func (f *fakeItems) PersonData(context.Context, string) (store.PersonData, error) { return f.d, nil }
func (f *fakeItems) DeletePersonItems(context.Context, store.PersonData) error {
	f.deleted = true
	return f.err
}

type fakeImages struct {
	keys    []string
	err     error
	listErr error
}

func (f *fakeImages) List(_ context.Context, prefix string) ([]string, error) {
	var out []string
	for _, k := range f.keys {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, f.listErr
}

func (f *fakeImages) Delete(_ context.Context, key string) error {
	if f.err != nil {
		return f.err
	}
	f.keys = slices.DeleteFunc(f.keys, func(k string) bool { return k == key })
	return nil
}

func TestRun(t *testing.T) {
	setup := func() (*fakeItems, *fakeImages) {
		return &fakeItems{d: store.PersonData{
				Items:    []store.PersonItem{{PK: "MODULE#1", SK: "META", Payload: json.RawMessage(`{"name":"Secret Keep"}`)}, {PK: "OWNER#4", SK: "MODULE#1"}},
				ImageIDs: []string{"1"},
			}},
			&fakeImages{keys: []string{"maps/1/c/a.png", "maps/12/c/b.png"}}
	}
	ctx := context.Background()

	st, img := setup()
	var out, errOut bytes.Buffer
	if err := run(ctx, &out, &errOut, st, img, "4", false); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Items  []store.PersonItem
		Images []string
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got.Items) != 2 || !slices.Equal(got.Images, []string{"maps/1/c/a.png"}) {
		t.Fatalf("listed %+v, %v", got, err)
	}
	if st.deleted || len(img.keys) != 2 {
		t.Fatal("listing deleted something")
	}

	out.Reset()
	errOut.Reset()
	if err := run(ctx, &out, &errOut, st, img, "4", true); err != nil {
		t.Fatal(err)
	}
	if !st.deleted || !slices.Equal(img.keys, []string{"maps/12/c/b.png"}) {
		t.Fatalf("items deleted: %v; images left: %v", st.deleted, img.keys)
	}
	if s := out.String() + errOut.String(); strings.Contains(s, "Secret") || !strings.Contains(s, "deleted for sub 4: 2 items, 1 images") {
		t.Errorf("deleting printed %q", s)
	}

	st, img = setup()
	img.err = errors.New("denied")
	if err := run(ctx, &out, &errOut, st, img, "4", true); err == nil || st.deleted {
		t.Errorf("an image that stays must keep the items that lead to it: err = %v, items deleted = %v", err, st.deleted)
	}

	st, img = setup()
	img.listErr = errors.New("denied")
	if err := run(ctx, &out, &errOut, st, img, "4", true); err == nil || st.deleted {
		t.Errorf("images not listed: err = %v, items deleted = %v", err, st.deleted)
	}

	st, img = setup()
	st.err = errors.New("throttled")
	errOut.Reset()
	if err := run(ctx, &out, &errOut, st, img, "4", true); err == nil || errOut.Len() > 0 {
		t.Errorf("a failed delete: err = %v, said %q", err, errOut.String())
	}
}

func TestParseArgs(t *testing.T) {
	ok := []string{"-table", "encounter-builder-api-staging", "-sub", "4"}
	if _, sub, del, err := parseArgs(ok); err != nil || sub != "4" || del {
		t.Fatalf("sub %q, delete %v, %v", sub, del, err)
	}
	for _, bad := range [][]string{ok[:2], ok[2:], {"-table", "other", "-sub", "4"}, append(slices.Clone(ok), "delete")} {
		if _, _, _, err := parseArgs(bad); err == nil {
			t.Errorf("%v: accepted", bad)
		}
	}
}
