import type { EventInput } from "@fullcalendar/core";
import type { CalendarRecord, EventCreateRequest, EventDraft, EventListResponse, EventRecord, EventTime, EventUpdateRequest } from "./types";

export const EVENT_STATUS_POLL_INTERVAL_MS = 2_000;
export const EVENT_STATUS_POLL_MAX_ATTEMPTS = 30;
export const EVENT_AUTH_STATUS_POLL_INTERVAL_MS = 60_000;

// FullCalendar accepts a duration for scrollTime. Keep the initial viewport
// centered on the user's current local time instead of midnight.
export function currentTimeScrollTime(now = new Date()): string {
  return `${String(now.getHours()).padStart(2, "0")}:${String(now.getMinutes()).padStart(2, "0")}:00`;
}

export type EventStatusSummary = {
  kind: "failed" | "degraded" | "stale" | "syncing" | "updated";
  label: string;
  failedCount: number;
  degradedCalendarIds?: string[];
  resumeCalendarIds?: string[];
  recoveryDetail?: string;
};

export function toCalendarEvent(event: EventRecord, calendar?: CalendarRecord): EventInput {
  return {
    id: calendarEventKey(event),
    title: event.title || "Untitled event",
    start: event.start,
    end: event.end,
    allDay: event.allDay,
    editable: !event.readOnly && Boolean(calendar?.capability.write),
    classNames: [event.allDay ? "calendar-event--all-day" : "calendar-event--timed"],
    backgroundColor: calendar?.color ?? "#4762ee",
    borderColor: calendar?.color ?? "#4762ee",
    extendedProps: { event, calendar },
  };
}

export function calendarEventKey(event: Pick<EventRecord, "calendarId" | "id">): string {
  return `${event.calendarId}\u0000${event.id}`;
}

export function sortCalendarIds(calendarIds: string[]): string[] {
  return [...calendarIds].sort();
}

export function formatRelativeTime(value: string | null | undefined, now = new Date()): string {
  if (!value) return "recently";
  const timestamp = new Date(value).getTime();
  if (Number.isNaN(timestamp)) return "recently";
  const seconds = Math.max(0, Math.floor((now.getTime() - timestamp) / 1000));
  if (seconds < 60) return "just now";
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes} min ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours} hr ago`;
  const days = Math.floor(hours / 24);
  return `${days} day${days === 1 ? "" : "s"} ago`;
}

export function summarizeEventSources(response: Pick<EventListResponse, "sources" | "complete">, now = new Date()): EventStatusSummary {
  const sources = response.sources ?? [];
  const retrying = sources.filter((source) => isActiveRetryableSource(source, now));
  const failed = sources.filter((source) => !isActiveRetryableSource(source, now) && (source.status === "failed" || source.status === "unavailable" || source.status === "parked" || (source.status !== "pending" && source.status !== "syncing" && source.status !== "degraded" && source.complete === false)));
  const failedCount = failed.length || (!response.complete && !sources.some((source) => source.status === "pending" || source.status === "syncing" || source.status === "degraded" || isActiveRetryableSource(source, now)) ? 1 : 0);
  if (failedCount) {
    const parked = failed.filter((source) => source.status === "parked");
    const resumeCalendarIds = [...new Set(parked.map((source) => source.calendar_id).filter((id): id is string => Boolean(id)))];
    const automatic = parked.filter(isAppleAuthRecheck);
    const deadlines = automatic.map((source) => new Date(source.next_sync_at!).getTime());
    const next = deadlines.length ? Math.min(...deadlines) : undefined;
    const auth = parked.some((source) => source.error_code === "auth");
    const lastSuccess = parked.map((source) => source.last_success_at).filter((value): value is string => Boolean(value) && Number.isFinite(Date.parse(value!))).sort((a, b) => Date.parse(a) - Date.parse(b))[0];
    const recoveryDetail = [
      auth ? "Calendar access was rejected." : "Calendar sync is paused.",
      next !== undefined ? (next > now.getTime() ? `Next automatic access check: ${new Date(next).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}.` : "Automatic access check is due.") : "",
      lastSuccess ? `Last successful sync: ${formatRelativeTime(lastSuccess, now)}.` : "",
      resumeCalendarIds.length ? "Resume uses saved credentials; no password entry is needed." : "",
    ].filter(Boolean).join(" ");
    return { kind: "failed", label: `${failedCount} calendar${failedCount === 1 ? "" : "s"} failed`, failedCount, resumeCalendarIds, recoveryDetail: parked.length ? recoveryDetail : undefined };
  }
  const degradedCalendarIds = sources.filter((source) => source.status === "degraded").map((source) => source.calendar_id).filter((id): id is string => Boolean(id));
  if (degradedCalendarIds.length) return { kind: "degraded", label: `${degradedCalendarIds.length} calendar${degradedCalendarIds.length === 1 ? " needs" : "s need"} repair`, failedCount: 0, degradedCalendarIds };
  if (retrying.length) return { kind: "syncing", label: "Syncing", failedCount: 0 };
  if (sources.some((source) => source.stale && source.status !== "pending" && source.status !== "syncing")) return { kind: "stale", label: "Some calendars are stale", failedCount: 0 };
  if (sources.some((source) => source.status === "pending" || source.status === "syncing")) return { kind: "syncing", label: "Syncing", failedCount: 0 };
  const latest = sources.map((source) => source.last_success_at).filter((value): value is string => Boolean(value)).reduce<string | undefined>((current, value) => {
    if (!current) return value;
    const currentTime = new Date(current).getTime();
    const valueTime = new Date(value).getTime();
    return Number.isNaN(currentTime) || (!Number.isNaN(valueTime) && valueTime > currentTime) ? value : current;
  }, undefined);
  return { kind: "updated", label: `Updated ${formatRelativeTime(latest, now)}`, failedCount: 0 };
}

export function eventStatusPollInterval(sources: EventListResponse["sources"], attempts: number, maxAttempts = EVENT_STATUS_POLL_MAX_ATTEMPTS, now = new Date()): number | false {
  const syncing = hasActiveEventSync(sources, now);
  if (syncing && attempts < maxAttempts) return EVENT_STATUS_POLL_INTERVAL_MS;
  // Waiting for an access check must not consume the short active-sync poll budget.
  return sources?.some(isAppleAuthRecheck) ? EVENT_AUTH_STATUS_POLL_INTERVAL_MS : false;
}

function isAppleAuthRecheck(source: NonNullable<EventListResponse["sources"]>[number]): boolean {
  return source.provider === "apple" && source.status === "parked" && source.error_code === "auth"
    && Boolean(source.next_sync_at) && Number.isFinite(Date.parse(source.next_sync_at!));
}

export function hasActiveEventSync(sources: EventListResponse["sources"], now = new Date()): boolean {
  return sources?.some((source) => source.status === "pending" || source.status === "syncing" || isActiveRetryableSource(source, now)) ?? false;
}

export function isActiveRetryableSource(source: NonNullable<EventListResponse["sources"]>[number], now = new Date()): boolean {
  if (source.status !== "failed" || (source.error_code !== "transient" && source.error_code !== "rate_limited") || !source.next_sync_at) return false;
  const nextSyncAt = new Date(source.next_sync_at).getTime();
  return !Number.isNaN(nextSyncAt) && nextSyncAt > now.getTime();
}

export function selectedReadableCalendarIds(calendars: CalendarRecord[], saved: unknown): string[] {
  const readable = new Set(calendars.filter((calendar) => calendar.capability.read).map((calendar) => calendar.id));
  const allReadable = [...readable];
  if (Array.isArray(saved)) {
    const valid = saved.filter((id): id is string => typeof id === "string" && readable.has(id));
    return valid;
  }
  return allReadable;
}

export function canWriteEvent(event: Pick<EventRecord, "readOnly">, calendar?: Pick<CalendarRecord, "capability">): boolean {
  return !event.readOnly && Boolean(calendar?.capability.write);
}

export function toLocalInputValue(value: string, allDay = false): string {
  if (allDay) return value.slice(0, 10);
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value.slice(0, 16);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

export function toEventDraft(event?: EventRecord): EventDraft {
  if (!event) {
    const start = new Date();
    start.setMinutes(Math.ceil(start.getMinutes() / 30) * 30, 0, 0);
    const end = new Date(start.getTime() + 60 * 60 * 1000);
    return {
      title: "",
      description: "",
      location: "",
      start: toLocalInputValue(start.toISOString()),
      end: toLocalInputValue(end.toISOString()),
      allDay: false,
    };
  }
  return {
    title: event.title,
    description: event.description ?? "",
    location: event.location ?? "",
    start: toLocalInputValue(event.start, event.allDay),
    end: toLocalInputValue(event.end, event.allDay),
    allDay: event.allDay,
  };
}

function toEventTime(value: string, allDay: boolean, timezone?: string): EventTime {
  if (allDay) return { date: value.slice(0, 10) };
  return { date_time: new Date(value).toISOString(), time_zone: timezone ?? Intl.DateTimeFormat().resolvedOptions().timeZone };
}

function toLocalDateValue(value: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${value.getFullYear()}-${pad(value.getMonth() + 1)}-${pad(value.getDate())}`;
}

export function toCreatePayload(calendarId: string, draft: EventDraft): EventCreateRequest {
  const event: EventCreateRequest = {
    calendar_id: calendarId,
    title: draft.title.trim(),
    start: toEventTime(draft.start, draft.allDay),
    end: toEventTime(draft.end, draft.allDay),
  };
  if (draft.description.trim()) event.description = draft.description.trim();
  if (draft.location.trim()) event.location = draft.location.trim();
  return event;
}

export function toUpdatePayload(event: EventRecord, draft: EventDraft): EventUpdateRequest {
  return {
    title: draft.title.trim(),
    description: draft.description.trim(),
    location: draft.location.trim(),
    start: toEventTime(draft.start, draft.allDay, event.timezone),
    end: toEventTime(draft.end, draft.allDay, event.timezone),
    scope: "single",
    ...(event.etag ? { expected_etag: event.etag } : {}),
  };
}

export function toReschedulePayload(event: EventRecord, start: Date, end: Date): EventUpdateRequest {
  const startValue = event.allDay ? toLocalDateValue(start) : toLocalInputValue(start.toISOString());
  const endValue = event.allDay ? toLocalDateValue(end) : toLocalInputValue(end.toISOString());
  return {
    start: toEventTime(startValue, event.allDay, event.timezone),
    end: toEventTime(endValue, event.allDay, event.timezone),
    scope: "single",
    ...(event.etag ? { expected_etag: event.etag } : {}),
  };
}

export function withMutationScope(event: EventRecord, payload: EventUpdateRequest, scope: "single" | "following" | "series"): EventUpdateRequest {
  return {
    ...payload,
    scope,
    ...(scope === "following" && event.originalStart ? { effective_from: event.originalStart } : {}),
  };
}

export function toggleAllDayDraft(draft: EventDraft, allDay: boolean): EventDraft {
  if (draft.allDay === allDay) return draft;
  if (!allDay) {
    return { ...draft, allDay, start: draft.start ? `${draft.start.slice(0, 10)}T00:00` : "", end: draft.end ? `${draft.end.slice(0, 10)}T00:00` : "" };
  }
  const start = draft.start.slice(0, 10);
  let end = draft.end.slice(0, 10);
  if (start && (!end || end <= start)) {
    const next = new Date(`${start}T00:00:00Z`);
    next.setUTCDate(next.getUTCDate() + 1);
    end = next.toISOString().slice(0, 10);
  }
  return { ...draft, allDay, start, end };
}

export function formatEventTime(event: EventRecord, locale?: Intl.LocalesArgument): string {
  if (event.allDay) return "All day";
  const formatter = new Intl.DateTimeFormat(locale, { hour: "numeric", minute: "2-digit" });
  return `${formatter.format(new Date(event.start))} – ${formatter.format(new Date(event.end))}`;
}

export function formatEventDate(event: EventRecord, locale?: Intl.LocalesArgument): string {
  let value: Date;
  if (event.allDay && /^\d{4}-\d{2}-\d{2}$/.test(event.start)) {
    const [year, month, day] = event.start.split("-").map(Number);
    value = new Date(year, month - 1, day);
  } else {
    value = new Date(event.start);
  }
  return new Intl.DateTimeFormat(locale, { weekday: "long", month: "long", day: "numeric", year: "numeric" }).format(value);
}

export function filterDeclinedEvents(events: EventRecord[], hideDeclined: boolean): EventRecord[] {
  return events.filter(event => !["cancelled", "canceled", "deleted"].includes(event.status?.toLowerCase() ?? "") &&
    (!hideDeclined || event.selfResponseStatus?.toLowerCase() !== "declined"));
}
