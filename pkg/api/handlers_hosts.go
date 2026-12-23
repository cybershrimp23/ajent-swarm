package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jentfoo/ajent-swarm/pkg/remote"
	"github.com/jentfoo/ajent-swarm/pkg/store"
)

type hostBody struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"createdAt"`
	LastUsed  string `json:"lastUsed,omitempty"`
	Connected bool   `json:"connected"`
}

type hostCreateBody struct {
	Name    string `json:"name"`
	Token   string `json:"token"`
	Command string `json:"command"`
}

func publicHost(host store.Host, connected bool) hostBody {
	return hostBody{ID: host.ID, Name: host.Name, CreatedAt: rfcTime(host.CreatedAt),
		LastUsed: rfcTime(host.LastUsed), Connected: connected}
}

// handleHostList serves enrolled hosts without credential material.
func (s *apiServer) handleHostList(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.auth.Hosts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, codeInternalError, "listing hosts failed")
		return
	}
	out := make([]hostBody, len(hosts))
	for i, host := range hosts {
		connected := s.remote != nil && s.remote.HostConnected(host.ID)
		out[i] = publicHost(host, connected)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleHostCreate mints one host-scoped credential, shown only here.
func (s *apiServer) handleHostCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Server string `json:"server,omitempty"`
	}
	if !readRequest(w, r, &req) {
		return
	}
	host, token, err := s.auth.CreateHost(r.Context(), req.Name)
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, codeConflict, "host name is already enrolled")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, err.Error())
		return
	}
	server := strings.TrimSpace(req.Server)
	if server == "" {
		server = "wss://" + r.Host + remote.Path
	}
	command := fmt.Sprintf("ajent-swarm agent --server %s --token-stdin", shellQuote(server))
	writeJSON(w, http.StatusCreated, hostCreateBody{Name: host.Name, Token: token, Command: command})
}

// handleHostDelete revokes a host and disconnects its active sockets.
func (s *apiServer) handleHostDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.remote != nil {
		s.remote.RevokeHost(id) //nolint:contextcheck // fail closed before the database delete
	}
	removed, err := s.auth.DeleteHost(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, codeInternalError, "revoking host failed")
		return
	}
	if !removed {
		writeError(w, http.StatusNotFound, codeNotFound, "")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
