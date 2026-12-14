package web

import (
	"calendar-mcp/internal/application"
	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/nativeapi"
	"calendar-mcp/internal/storage"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeviceLifecycle(t *testing.T) {
	admins := []string{"owner", "other"}
	h, db := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, DeviceAdmins: admins}, uiProvider())
	const url = "/api/ui/devices"
	request := func(method, path, user, body string, csrf bool, want int) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-authentik-username", user)
		r.Header.Set("Origin", "https://calendar.example")
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: "calendar_csrf", Value: "test"})
		if csrf {
			r.Header.Set("X-CSRF-Token", "test")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("%s wanted %d, got %d", method, want, w.Code)
		}
		return w
	}
	const body = `{"name":"Test tablet"}`
	request("POST", url, "", body, true, 401)
	request("POST", url, "guest", body, true, 403)
	request("POST", url, "owner", body, false, 403)
	request("POST", url, "owner", `{"name":" "}`, true, 400)
	request("POST", url, "owner", `{"name":"a","owner":"other"}`, true, 400)
	type issued struct {
		Device storage.NativeDevice
		Token  string
	}
	create := func() issued {
		var d issued
		if json.Unmarshal(request("POST", url, "owner", body, true, 201).Body.Bytes(), &d) != nil || d.Token == "" || d.Device.ID == "" {
			t.Fatal("missing device")
		}
		return d
	}
	a, b := create(), create()
	list := request("GET", url, "owner", "", false, 200).Body.String()
	if !strings.Contains(list, a.Device.ID) || strings.Contains(list, "token") || strings.Contains(list, a.Token) || strings.Contains(request("GET", url, "other", "", false, 200).Body.String(), a.Device.ID) {
		t.Fatal("invalid device visibility")
	}
	native := nativeapi.New(nativeapi.Config{App: application.New(calendar.NewRegistry([]calendar.Provider{uiProvider()})), Store: db, Token: "existing", ReadOnlyToken: "readonly", DeviceAdmins: admins}).Handler()
	check := func(path, token string, want int) {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		native.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s wanted %d, got %d", path, want, w.Code)
		}
	}
	check("/bootstrap", a.Token, 200)
	check("/calendars", a.Token, 401)
	check("/bootstrap", "mcp", 401)
	path := url + "/" + a.Device.ID
	request("DELETE", path, "owner", "", false, 403)
	request("DELETE", path, "other", "", true, 404)
	check("/bootstrap", a.Token, 200)
	request("DELETE", path, "owner", "", true, 204)
	check("/bootstrap", a.Token, 401)
	check("/bootstrap", b.Token, 200)
	check("/bootstrap", "existing", 200)
	if strings.Contains(request("GET", url, "owner", "", false, 200).Body.String(), a.Device.ID) {
		t.Fatal("revoked device listed")
	}
}
func TestDeviceAdminRequiresTrustedIdentity(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-authentik-username", "owner")
	for _, cfg := range []Config{{TrustForwardAuth: true}, {AllowUnauthenticated: true, DeviceAdmins: []string{"owner"}}} {
		if (&Server{config: cfg}).deviceAdmin(r) {
			t.Fatal("untrusted identity")
		}
	}
}
