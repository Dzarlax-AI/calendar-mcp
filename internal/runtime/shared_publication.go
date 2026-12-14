package runtime

import (
	"context"
	"errors"
	"strings"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

func refreshSharedPublication(ctx context.Context, store *storage.Store, factory providerBuilder, id string) error {
	in, err := store.PreparePublication(ctx, id)
	if err != nil {
		return err
	}
	if err = store.ClaimPublication(ctx, in, time.Now(), gatewayAuthorityTimeout); err != nil {
		return err
	}
	if in.Provider == "apple" {
		return store.PublishCalendar(ctx, in, time.Now().UTC())
	}
	if !store.SharedReads() {
		in.SeriesComplete = false
		in.SeriesCursor = ""
		in.VerifiedSeries = nil
		return store.PublishCalendar(ctx, in, time.Now().UTC())
	}
	var classified bool
	var extra []calendar.EventV2
	if in.Provider == "microsoft" && in.Unchanged {
		extra = in.Previous
	} else {
		providers, err := factory.Build(ctx)
		if err != nil {
			return err
		}
		provider, raw, err := workerCalendarRegistry(providers, factory, nil).ResolveContext(ctx, id)
		if err != nil {
			return err
		}
		if bound, ok := provider.(interface{ CredentialBinding() (string, [32]byte) }); ok {
			if revision, _ := bound.CredentialBinding(); revision != in.ConnectionRevision {
				return storage.ErrAuthorityChanged
			}
		}
		switch p := provider.(type) {
		case interface {
			PublicationSeries(context.Context, string, string, []calendar.EventV2) ([]calendar.EventV2, string, error)
		}:
			extra, in.SeriesCursor, err = p.PublicationSeries(ctx, raw, in.SeriesCursor, in.Previous)
			if err == nil {
				if classifier, ok := provider.(interface {
					ClassifyPublication(context.Context, string, []calendar.EventV2, []calendar.EventV2) (bool, error)
				}); ok {
					classified, err = classifier.ClassifyPublication(ctx, raw, in.Events, extra)
				}
			}
		case interface {
			PublicationMasters(context.Context, string, time.Time, time.Time, []calendar.EventV2) ([]calendar.EventV2, error)
		}:
			extra, err = p.PublicationMasters(ctx, raw, in.Window.Start, in.Window.End, in.Events)
		default:
			return errors.New("missing provider series reader")
		}
		if err != nil {
			return err
		}
	}
	if err = mergePublicationSeries(&in, extra); err != nil {
		return err
	}
	if in.Provider == "google" {
		in.SeriesComplete = classified
	}
	return store.PublishCalendar(ctx, in, time.Now().UTC())
}

func mergePublicationSeries(in *storage.PublicationInput, extra []calendar.EventV2) error {
	key := func(s string) string { return strings.TrimPrefix(s, in.Provider+":") }
	active := map[string]bool{}
	parents := map[string]bool{}
	for _, e := range in.Events {
		active[key(e.ID)] = true
		if e.RecurringEventID != "" {
			parents[key(e.RecurringEventID)] = true
		}
	}
	in.DeletionsComplete = in.Provider == "google"
	for _, e := range extra {
		if active[key(e.ID)] {
			return storage.ErrAuthorityChanged
		}
		if e.Status == "cancelled" {
			if e.OriginalStart == nil && e.Start.Date == "" && e.Start.DateTime == "" {
				in.DeletionsComplete = false
			}
		} else {
			delete(parents, key(e.ID))
		}
		in.Events = append(in.Events, e)
	}
	in.SeriesComplete = len(parents) == 0
	return nil
}
