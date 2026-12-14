package web

import (
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"calendar-mcp/internal/storage"
)

func (s *Server) deviceAdmin(r *http.Request) bool {
	users := r.Header.Values("X-authentik-username")
	return s.config.TrustForwardAuth && len(users) == 1 && users[0] != "" && containsString(s.config.DeviceAdmins, users[0])
}

func (s *Server) devices(w http.ResponseWriter, r *http.Request) {
	if !s.deviceAdmin(r) {
		writeUIJSON(w, 403, map[string]string{"error": "Device management is restricted"})
		return
	}
	owner := r.Header.Get("X-authentik-username")
	ctx := r.Context()
	fail := func() { writeUIJSON(w, 500, map[string]string{"error": "Device operation failed"}) }
	switch r.Method {
	case http.MethodGet:
		rows, err := s.store.ListDevices(ctx, owner)
		if err != nil {
			fail()
			return
		}
		writeUIJSON(w, 200, map[string]any{"devices": rows, "server": s.origin})
	case http.MethodPost:
		var input struct {
			Name string `json:"name"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2048)
		if decodeUIJSON(r, &input) != nil {
			writeUIJSON(w, 400, map[string]string{"error": "Invalid request"})
			return
		}
		name := strings.TrimSpace(input.Name)
		if name == "" || utf8.RuneCountInString(name) > 60 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			writeUIJSON(w, 400, map[string]string{"error": "Enter a device name of up to 60 characters"})
			return
		}
		d, token, err := s.store.IssueDevice(ctx, owner, name)
		if err != nil {
			fail()
			return
		}
		writeUIJSON(w, 201, map[string]any{"device": d, "token": token})
	case http.MethodDelete:
		err := s.store.RevokeDevice(ctx, owner, r.PathValue("id"))
		if errors.Is(err, storage.ErrNotFound) {
			writeUIJSON(w, 404, map[string]string{"error": "Device not found"})
			return
		}
		if err != nil {
			fail()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
