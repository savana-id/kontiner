package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// restartWorkload serves POST /api/v1/boxes/{name}/workloads/{workload}/restart:
// every instance of the workload is replaced by a rolling update.
func (s *Server) restartWorkload(w http.ResponseWriter, r *http.Request, id Identity) {
	box, workload := r.PathValue("name"), r.PathValue("workload")
	if !id.MayUseBox(box) {
		forbiddenBox(w, id, box)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "Idempotency-Key is longer than 128 characters")
		return
	}
	res, err := s.M.RestartWorkload(box, workload, time.Now(), key, id.Caller())
	switch {
	case errors.Is(err, manifest.ErrInvalid):
		invalidManifest(w, err) // e.g. a Config it uses is gone
	case errors.Is(err, master.ErrInvalidPatch):
		writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
	case errors.Is(err, operation.ErrTargetBusy):
		writeErr(w, http.StatusConflict, CodeConflict, "another operation is in progress for box "+box+"; wait for it or abort it")
	case errors.Is(err, operation.ErrIdempotencyMismatch):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case err != nil:
		fromError(w, err)
	default:
		writeJSON(w, http.StatusAccepted, ApplyResponse{Result: result(res.Operation, res.Box), Changed: res.Changed})
	}
}

// replaceInstance serves DELETE /api/v1/instances/{id}: the instance is
// replaced like in a rolling update (a CronJob run is just stopped, a
// finished one removed from the history). With an
// operation already in progress for the Box, the response names none: that
// operation does the replacement.
func (s *Server) replaceInstance(w http.ResponseWriter, r *http.Request, id Identity) {
	inst := r.PathValue("id")
	a, err := s.M.InstanceAssignment(inst)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, CodeNotFound, "no instance "+inst)
		return
	}
	if err != nil {
		fromError(w, err)
		return
	}
	if !id.MayUseBox(a.Box) {
		forbiddenBox(w, id, a.Box)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "Idempotency-Key is longer than 128 characters")
		return
	}
	res, err := s.M.ReplaceInstance(inst, key, id.Caller())
	switch {
	case errors.Is(err, master.ErrNotReplaceable):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case errors.Is(err, operation.ErrIdempotencyMismatch):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case err != nil:
		fromError(w, err)
	default:
		writeJSON(w, http.StatusAccepted, ApplyResponse{Result: result(res.Operation, res.Box), Changed: res.Changed})
	}
}
