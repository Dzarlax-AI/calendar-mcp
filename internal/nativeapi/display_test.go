package nativeapi

import (
	"context"
	"encoding/json"
	"testing"
)

func TestNativeDisplayPreference(t *testing.T) {
	h, _, store := testHandler(t, true)
	const payload = `{"hide_declined_events":true}`
	for _, token := range []string{"", "read-only-token", "other"} {
		if got := request(h, "PUT", "/display", token, payload); got.Code != 401 {
			t.Fatal(got.Code)
		}
	}
	for _, body := range []string{"{}", `{"hide_declined_events":null}`, `{"hide_declined_events":"false"}`, payload + payload} {
		if got := request(h, "PUT", "/display", "native-token", body); got.Code != 400 {
			t.Fatal(got.Code)
		}
	}
	if got := request(h, "PUT", "/display", "native-token", payload); got.Code != 200 {
		t.Fatal(got.Code)
	}
	if hidden, err := store.HideDeclinedEvents(context.Background()); !hidden || err != nil {
		t.Fatal(hidden, err)
	}
	for _, hidden := range []bool{true, false} {
		if err := store.SetHideDeclinedEvents(context.Background(), hidden); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/bootstrap", "/agenda?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z&view=summary"} {
			got := request(h, "GET", path, "native-token")
			var value struct {
				Hide *bool `json:"hide_declined_events"`
				Edit bool  `json:"can_edit_display"`
			}
			if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &value) != nil || value.Hide == nil || *value.Hide != hidden || !value.Edit {
				t.Fatalf("%s: %d %s", path, got.Code, got.Body)
			}
		}
	}
	locked, _, _ := testHandler(t, false)
	if got := request(locked, "PUT", "/display", "native-token", payload); got.Code != 404 {
		t.Fatal(got.Code)
	}
}
