package web

import (
	"calendar-mcp/internal/application"
	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/nativeapi"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCalendarVisibility(t *testing.T) {
	h, db := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, DeviceAdmins: []string{"owner"}}, uiProvider())
	native := nativeapi.New(nativeapi.Config{Store: db, Token: "test", App: application.New(calendar.NewRegistry([]calendar.Provider{uiProvider()}))}).Handler()
	set := func(user, body string, csrf bool, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/ui/calendars/visibility", strings.NewReader(body))
		r.Header.Set("X-authentik-username", user)
		r.Header.Set("Origin", "https://calendar.example")
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: "calendar_csrf", Value: "test"})
		if csrf {
			r.Header.Set("X-CSRF-Token", "test")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d want %d", w.Code, want)
		}
	}
	const hide = `{"calendar_id":"google:primary","hidden_by_default":true}`
	set("guest", hide, true, 403)
	set("owner", hide, false, 403)
	set("owner", `{"calendar_id":"google:primary"}`, true, 400)
	set("owner", `{"calendar_id":"missing","hidden_by_default":true}`, true, 404)
	check := func(value string) {
		t.Helper()
		for path, handler := range map[string]http.Handler{"/bootstrap": native, "/api/ui/control-plane": h} {
			r := httptest.NewRequest("GET", path, nil)
			if path == "/bootstrap" {
				r.Header.Set("Authorization", "Bearer test")
			} else {
				r.Header.Set("X-authentik-username", "owner")
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"hidden_by_default":`+value) {
				t.Fatalf("missing visibility %s at %s (%d)", value, path, w.Code)
			}
		}
	}
	check("false")
	set("owner", hide, true, 204)
	rows, err := db.ListCalendars(t.Context(), "account")
	if err != nil || len(rows) != 1 || !rows[0].HiddenByDefault || !rows[0].Enabled || !rows[0].CanWrite || !rows[0].ConnectedGoogle {
		t.Fatal("visibility changed access or not persisted", err)
	}
	rows[0].HiddenByDefault = false
	if err = db.UpsertCalendar(t.Context(), rows[0]); err != nil {
		t.Fatal(err)
	}
	check("true")
	set("owner", strings.Replace(hide, "true", "false", 1), true, 204)
	check("false")
}
