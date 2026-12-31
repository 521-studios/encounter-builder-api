package api

import (
	"errors"
	"net/http"

	"github.com/521studios/encounter-builder-api/internal/store"
)

// staleRev: someone saved, or deleted, what a save with a rev started from.
func staleRev(err error) bool {
	return errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound)
}

// writeStale refuses a save whose rev is old, with the version there now to merge into.
func writeStale(w http.ResponseWriter, current any) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "someone else has changed this since you opened it", "current": current})
}
