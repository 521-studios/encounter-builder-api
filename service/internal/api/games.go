package api

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/letsroll"
)

func caller(ctx context.Context) letsroll.User {
	return letsroll.User{Bearer: auth.RawToken(ctx), Subject: auth.Subject(ctx)}
}

type gameSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	AmGM bool   `json:"am_gm"`
}

// listGames answers the lets-roll games the caller is in, for the run link picker.
func (h *handler) listGames(w http.ResponseWriter, r *http.Request) {
	games, err := h.cfg.Games.ListGames(r.Context(), caller(r.Context()))
	if err != nil {
		slog.ErrorContext(r.Context(), "list games", "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not load your Let's Roll games"))
		return
	}
	out := make([]gameSummary, len(games))
	for i, g := range games {
		out[i] = gameSummary{ID: g.Key(), Name: g.Name, AmGM: g.AmGM}
	}
	writeJSON(w, http.StatusOK, out)
}
