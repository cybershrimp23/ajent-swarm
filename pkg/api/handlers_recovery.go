package api

import (
	"errors"
	"net/http"

	"github.com/jentfoo/ajent-swarm/pkg/fleet"
)

// recoveryResumeRequest is the POST /api/recovery/resume body. An absent
// sessionIds resumes every lost session, an explicit list names the ones to
// bring back, the rest stay skipped.
type recoveryResumeRequest struct {
	SessionIDs []string `json:"sessionIds"`
}

// writeRecoveryFailure maps one recovery refusal onto its coded response.
func writeRecoveryFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, fleet.ErrRecoveryNotPending):
		writeError(w, http.StatusConflict, codeRecoveryNotPending, err.Error())
	case errors.Is(err, fleet.ErrRecoverySelection):
		writeError(w, http.StatusBadRequest, codeInvalidRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, codeInternalError, err.Error())
	}
}

// handleRecovery reports the startup recovery record: the lifecycle state,
// every lost session with its chain, group and park facts, the live chains
// touching them and the peers those chains name.
func (s *apiServer) handleRecovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.fleet.Recovery())
}

// handleRecoveryResume starts rebuilding the selected lost sessions and
// answers the current status at once, 202 while the launches run.
func (s *apiServer) handleRecoveryResume(w http.ResponseWriter, r *http.Request) {
	var req recoveryResumeRequest
	if !readOptionalRequest(w, r, &req) {
		return
	}
	reply, err := s.fleet.ResumeRecovery(r.Context(), req.SessionIDs)
	if err != nil {
		writeRecoveryFailure(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, reply)
}

// handleRecoverySkip resolves the prompt without launching anything, the lost
// sessions stay ended and their chains keep waiting on them.
func (s *apiServer) handleRecoverySkip(w http.ResponseWriter, r *http.Request) {
	if !readOptionalRequest(w, r, &struct{}{}) {
		return
	}
	reply, err := s.fleet.SkipRecovery()
	if err != nil {
		writeRecoveryFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, reply)
}
