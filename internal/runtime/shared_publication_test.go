package runtime

import (
	"errors"
	"testing"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

func TestMergePublicationSeries(t *testing.T) {
	newInput := func() storage.PublicationInput {
		return storage.PublicationInput{Provider: "google", Events: []calendar.EventV2{{ID: "occurrence", RecurringEventID: "series"}}}
	}
	master := calendar.EventV2{ID: "google:series", InstanceKind: "seriesMaster"}
	in := newInput()
	if err := mergePublicationSeries(&in, []calendar.EventV2{master}); err != nil || !in.SeriesComplete || len(in.Events) != 2 {
		t.Fatal("missing series", err)
	}
	in = newInput()
	if err := mergePublicationSeries(&in, nil); err != nil || in.SeriesComplete {
		t.Fatal("unverified series", err)
	}
	in = newInput()
	if err := mergePublicationSeries(&in, []calendar.EventV2{{ID: "google:occurrence", Status: "cancelled"}}); !errors.Is(err, storage.ErrAuthorityChanged) {
		t.Fatal("mixed provider generations", err)
	}
	in = newInput()
	if err := mergePublicationSeries(&in, []calendar.EventV2{master, {ID: "lost", Status: "cancelled"}}); err != nil || in.DeletionsComplete {
		t.Fatal("sparse deletion reported complete", err)
	}
	in = newInput()
	in.Provider = "microsoft"
	if err := mergePublicationSeries(&in, nil); err != nil || in.DeletionsComplete {
		t.Fatal("unverified Graph cancellation", err)
	}
}
