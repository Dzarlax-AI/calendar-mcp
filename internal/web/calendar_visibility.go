package web

import (
	"calendar-mcp/internal/storage"
	"errors"
	"net/http"
)

func (s *Server) setCalendarVisibility(w http.ResponseWriter, r *http.Request) {
	if !s.deviceAdmin(r) {
		writeUIJSON(w, 403, map[string]string{"error": "Calendar defaults are restricted"})
		return
	}
	var input struct {
		ID     string `json:"calendar_id"`
		Hidden *bool  `json:"hidden_by_default"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if decodeUIJSON(r, &input) != nil || input.ID == "" || input.Hidden == nil {
		writeUIJSON(w, 400, map[string]string{"error": "Invalid calendar visibility"})
		return
	}
	err := s.store.SetCalendarVisibility(r.Context(), input.ID, *input.Hidden)
	if errors.Is(err, storage.ErrNotFound) {
		writeUIJSON(w, 404, map[string]string{"error": "Calendar unavailable"})
		return
	}
	if err != nil {
		writeUIJSON(w, 500, map[string]string{"error": "Could not save calendar visibility"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
