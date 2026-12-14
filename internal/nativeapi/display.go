package nativeapi

import "net/http"

func (s *Server) writeWithDisplay(w http.ResponseWriter, r *http.Request, payload map[string]any) {
	hidden, err := s.store.HideDeclinedEvents(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "display settings unavailable")
		return
	}
	payload["hide_declined_events"] = hidden
	payload["can_edit_display"] = s.writesEnabled
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) updateDisplay(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Hide *bool `json:"hide_declined_events"`
	}
	if decodeJSONPayload(w, r, &body) != nil || body.Hide == nil {
		writeError(w, http.StatusBadRequest, "expected hide_declined_events boolean")
		return
	}
	if s.store == nil || s.store.SetHideDeclinedEvents(r.Context(), *body.Hide) != nil {
		writeError(w, http.StatusInternalServerError, "display settings unavailable")
		return
	}
	s.writeWithDisplay(w, r, map[string]any{})
}
