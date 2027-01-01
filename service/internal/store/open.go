package store

// Modules open to everyone (r8kxw): the module's META says so, and OPEN / MODULE#<id> lists
// it. The two are written and removed together.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
)

const openPK = "OPEN"

// OpenModule publishes a module, or changes what an open one says. One already open keeps
// when it was opened and the terms it was opened under.
func (s *Store) OpenModule(ctx context.Context, id string, in model.OpenInput, now time.Time) (model.Module, error) {
	return s.EditModule(ctx, id, "", func(m *model.Module) {
		o := model.Open{At: now, Holder: in.Holder, Publisher: in.Publisher, Licence: model.StoryLicence, Reserved: in.Reserved, Terms: in.Terms}
		if m.Open != nil {
			o.At, o.Terms, o.Licence = m.Open.At, m.Open.Terms, m.Open.Licence
		}
		m.Open, m.OthersWork = &o, in.OthersWork
	}, put(s.table, key(openPK, moduleSK+id)))
}

// CloseModule ends everyone's access that came from the module being open. Copies stay.
func (s *Store) CloseModule(ctx context.Context, id string) (model.Module, error) {
	return s.EditModule(ctx, id, "", func(m *model.Module) { m.Open = nil }, s.delTx(openPK, moduleSK+id))
}

// OpenModules returns the modules open to everyone, by name.
func (s *Store) OpenModules(ctx context.Context) ([]model.Module, error) {
	ids, err := s.listSKs(ctx, openPK, moduleSK)
	if err != nil {
		return nil, err
	}
	mods := make([]model.Module, 0, len(ids))
	for _, id := range ids {
		m, err := s.GetModule(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if m.Open != nil {
			mods = append(mods, m)
		}
	}
	slices.SortStableFunc(mods, func(a, b model.Module) int { return strings.Compare(a.Name, b.Name) })
	return mods, nil
}
