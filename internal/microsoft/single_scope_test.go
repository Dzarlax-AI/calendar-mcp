package microsoft

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"calendar-mcp/internal/calendar"
)

func TestMicrosoftSingleScopeTargetGuard(t *testing.T) {
	const times = `"start":{"dateTime":"2026-11-05T09:00:00","timeZone":"UTC"},"end":{"dateTime":"2026-11-05T10:00:00","timeZone":"UTC"}`
	const master = `{"id":"event","@odata.etag":"\"v1\"","type":"seriesMaster","recurrence":{"pattern":{"type":"daily","interval":1},"range":{"type":"noEnd","startDate":"2026-11-05"}},` + times + `}`
	const occurrence = `{"id":"event","@odata.etag":"\"v1\"","type":"occurrence","seriesMasterId":"master",` + times + `}`
	const exception = `{"id":"event","@odata.etag":"\"v1\"","type":"exception","seriesMasterId":"master",` + times + `}`
	const standalone = `{"id":"event","type":"singleInstance","@odata.etag":"\"v1\"",` + times + `}`
	for _, tc := range []struct {
		name, body, expectedETag, wantIfMatch string
		scope                                 calendar.MutationScope
		readStatus, writeStatus               int
		refusal                               error
		wantErr                               bool
	}{
		{name: "master single", body: master, scope: calendar.ScopeSingle, refusal: calendar.ErrSingleScopeOnSeries, wantErr: true},
		{name: "master single with etag", body: master, scope: calendar.ScopeSingle, expectedETag: `"v1"`, refusal: calendar.ErrSingleScopeOnSeries, wantErr: true},
		{name: "missing type single", body: `{"id":"event",` + times + `}`, scope: calendar.ScopeSingle, refusal: calendar.ErrSingleScopeUnknownTarget, wantErr: true},
		{name: "empty response single", body: `{}`, scope: calendar.ScopeSingle, refusal: calendar.ErrSingleScopeUnknownTarget, wantErr: true},
		{name: "read failed single", body: `{}`, readStatus: http.StatusForbidden, scope: calendar.ScopeSingle, wantErr: true},
		{name: "occurrence single", body: occurrence, scope: calendar.ScopeSingle, wantIfMatch: `"v1"`},
		{name: "exception single", body: exception, scope: calendar.ScopeSingle, wantIfMatch: `"v1"`},
		{name: "standalone single", body: standalone, scope: calendar.ScopeSingle, wantIfMatch: `"v1"`},
		{name: "caller etag wins", body: standalone, scope: calendar.ScopeSingle, expectedETag: `"v0"`, wantIfMatch: `"v0"`},
		{name: "changed after check", body: standalone, scope: calendar.ScopeSingle, wantIfMatch: `"v1"`, writeStatus: http.StatusPreconditionFailed, wantErr: true},
		{name: "master series", body: master, scope: calendar.ScopeSeries, expectedETag: `"v1"`, wantIfMatch: `"v1"`},
	} {
		for _, op := range []string{"update", "delete"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				writes, ifMatch := 0, ""
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					status := tc.readStatus
					if r.Method != http.MethodGet {
						writes++
						ifMatch, status = r.Header.Get("If-Match"), tc.writeStatus
					}
					if status != 0 {
						w.WriteHeader(status)
					}
					_, _ = io.WriteString(w, tc.body)
				}))
				defer server.Close()
				p := &Provider{client: server.Client(), baseURL: server.URL}
				ref := calendar.EventRef{CalendarID: "calendar", EventID: "event"}
				var err error
				if op == "update" {
					_, err = p.UpdateEventV2(t.Context(), calendar.UpdateEventRequestV2{Ref: ref, Scope: tc.scope, ExpectedETag: tc.expectedETag,
						Patch: calendar.EventPatchV2{Title: calendar.PatchField[string]{Present: true, Value: "Changed"}}})
				} else {
					_, err = p.DeleteEventV2(t.Context(), calendar.DeleteEventRequestV2{Ref: ref, Scope: tc.scope, ExpectedETag: tc.expectedETag, Notifications: calendar.NotificationsAll})
				}
				if (err != nil) != tc.wantErr || tc.wantErr && !calendar.IsDefinitiveNoDispatch(err) {
					t.Fatalf("err = %v", err)
				}
				if tc.refusal != nil && !errors.Is(err, tc.refusal) {
					t.Fatalf("err = %v, want %v", err, tc.refusal)
				}
				wantWrites := 1
				if tc.wantIfMatch == "" {
					wantWrites = 0
				}
				if writes != wantWrites || ifMatch != tc.wantIfMatch {
					t.Fatalf("writes=%d If-Match=%q, want %d %q", writes, ifMatch, wantWrites, tc.wantIfMatch)
				}
			})
		}
	}
}
