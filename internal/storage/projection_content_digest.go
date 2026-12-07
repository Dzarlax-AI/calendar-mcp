package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/calendarprojection"
)

// projectionContentDigestVersion changes whenever the digest input changes, so
// a preview digest can never match one computed by a different definition.
const projectionContentDigestVersion = "calendar-sync-source-content-v1"

type projectionDigestEvent struct {
	Event              calendar.EventV2 `json:"event"`
	AttendeesComplete  bool             `json:"attendees_complete"`
	ConferenceComplete bool             `json:"conference_complete"`
	MirrorMeeting      bool             `json:"mirror_meeting"`
}

// projectionContentDigest is a canonical digest of everything in a verified
// source snapshot that cached copy planning reads: the calendar time zone,
// every event (public JSON plus private copy provenance), and the cumulative
// removal journal. It deliberately excludes the revision number, stage ID,
// cursor, completion time, window bounds and guard epoch, which change on
// every poll without changing what a copy would write. Events and
// observations are sorted so payload order does not matter.
//
// Two snapshots with equal digests yield identical copy candidates and
// removals for any window both cover, so a dry run of one is an accurate
// preview of the other. Freshness, window coverage, quarantine and guard
// state are not part of the digest and must still be checked separately.
func projectionContentDigest(timezone string, events []calendar.EventV2, observations []calendarprojection.RemovalObservation) (string, error) {
	items := make([]projectionDigestEvent, len(events))
	for i, event := range events {
		items[i] = projectionDigestEvent{Event: event, AttendeesComplete: event.SourceAttendeesComplete, ConferenceComplete: event.SourceConferenceComplete, MirrorMeeting: event.MirrorMeetingToGoogle}
	}
	encodedEvents := make([]json.RawMessage, len(items))
	for i := range items {
		raw, err := json.Marshal(items[i])
		if err != nil {
			return "", err
		}
		encodedEvents[i] = raw
	}
	// Event IDs are unique within a snapshot; sorting by the full encoding is
	// equivalent and also orders any (invalid) duplicates deterministically.
	sort.Slice(encodedEvents, func(i, j int) bool { return bytes.Compare(encodedEvents[i], encodedEvents[j]) < 0 })
	encodedObservations := make([]json.RawMessage, len(observations))
	for i, o := range observations {
		raw, err := json.Marshal(o)
		if err != nil {
			return "", err
		}
		encodedObservations[i] = raw
	}
	sort.Slice(encodedObservations, func(i, j int) bool {
		return bytes.Compare(encodedObservations[i], encodedObservations[j]) < 0
	})
	canonical, err := json.Marshal(struct {
		Version      string            `json:"version"`
		Timezone     string            `json:"timezone"`
		Events       []json.RawMessage `json:"events"`
		Observations []json.RawMessage `json:"observations"`
	}{projectionContentDigestVersion, timezone, encodedEvents, encodedObservations})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}
