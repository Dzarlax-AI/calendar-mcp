import { loadVisibility, persistVisibility, visibleIds } from "../../lib/calendarVisibility";
import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import type { ReactNode, TouchEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import FullCalendar from "@fullcalendar/react";
import dayGridPlugin from "@fullcalendar/daygrid";
import timeGridPlugin from "@fullcalendar/timegrid";
import listPlugin from "@fullcalendar/list";
import interactionPlugin from "@fullcalendar/interaction";
import type { DatesSetArg, EventClickArg, EventContentArg, EventDropArg, DateSelectArg } from "@fullcalendar/core";
import type { EventResizeDoneArg } from "@fullcalendar/interaction";
import { WeekPlan, MeetingRow, sameDay, time, weekCards } from "./WeekPlan";
import { PanelLeft, Search, AlignLeft, CalendarDays, ChevronLeft, ChevronRight, Clock3, ListFilter, MapPin, MoreHorizontal, Plus, RefreshCw, Video, X } from "lucide-react";
import { NavLink } from "react-router-dom";
import { useBootstrapData } from "../../app/App";
import { useSourceAuthority } from "../../app/sourceAuthority";
import { respondToInvitation, type Answer, type InvitationChoice, APIError, createEvent, deleteEvent, getEvents, isSessionExpiredError, navigateToApp, refreshCalendars, updateEvent } from "../../lib/api";
import { type EventStatusSummary, EVENT_STATUS_POLL_MAX_ATTEMPTS, calendarEventKey, canWriteEvent, currentTimeScrollTime, eventStatusPollInterval, filterDeclinedEvents, formatEventDate, formatEventTime, hasActiveEventSync, sortCalendarIds, summarizeEventSources, toCalendarEvent, toCreatePayload, toEventDraft, toLocalInputValue, toReschedulePayload, toUpdatePayload, toggleAllDayDraft, withMutationScope } from "../../lib/calendar";
import type { CalendarRecord, EventCreateRequest, EventDraft, EventRecord } from "../../lib/types";
import { ErrorState, EmptyState, LoadingState } from "../../components/AsyncState";
import { HtmlDescription } from "../../components/HtmlDescription";

type ViewName = "timeGridDay" | "timeGridWeek" | "dayGridMonth" | "listWeek";
type Range = { start: string; end: string } | null;
type ScopeAction = "reschedule" | "edit" | "delete";
type EventAction = { event: EventRecord; epoch: number };
type Surface =
  | { kind: "none" }
  | { kind: "filters" }
  | ({ kind: "event" } & EventAction)
  | { kind: "create"; preset?: Partial<EventDraft> }
  | ({ kind: "scope"; action: ScopeAction } & EventAction);
type ScopePayload = { revert?: () => void; payload?: ReturnType<typeof toReschedulePayload> | ReturnType<typeof toUpdatePayload> };
type Notice = { message: string; intent: "success" | "warning" | "error" } | null;
type MonthDay = { date: Date; key: string; events: EventRecord[] };
type MonthSwipe = { identifier: number; startX: number; startY: number; width: number };

const CALENDAR_VIEW_STORAGE_KEY = "calendar:view";
const SUCCESS_STATUS_DURATION_MS = 4_000;
export const COMPACT_LAYOUT_MAX_WIDTH = 1439;
const COMPACT_LAYOUT_QUERY = `(max-width: ${COMPACT_LAYOUT_MAX_WIDTH}px)`;
const NARROW_CALENDAR_QUERY = "(max-width: 760px)";
const PHONE_CALENDAR_QUERY = "(max-width: 560px)";
const usingCalendarMocks = import.meta.env.DEV && import.meta.env.VITE_CALENDAR_MOCKS === "true";
const MOBILE_MONTH_EVENT_LIMIT = 2;

export function usesCompactCalendarLayout(viewportWidth: number) {
  return viewportWidth <= COMPACT_LAYOUT_MAX_WIDTH;
}

export function calendarDayKey(date: Date, timeZone = Intl.DateTimeFormat().resolvedOptions().timeZone) {
  const parts = new Intl.DateTimeFormat("en-CA", { timeZone, year: "numeric", month: "2-digit", day: "2-digit" }).formatToParts(date);
  const value = (type: Intl.DateTimeFormatPartTypes) => parts.find((part) => part.type === type)?.value;
  return `${value("year")}-${value("month")}-${value("day")}`;
}

export function eventDayKey(event: EventRecord) {
  return event.allDay ? event.start.slice(0, 10) : calendarDayKey(new Date(event.start));
}

function eventDayKeys(event: EventRecord) {
  if (!event.allDay) {
    const start = new Date(event.start);
    const end = new Date(event.end);
    if (Number.isNaN(start.getTime()) || Number.isNaN(end.getTime()) || end <= start) return [eventDayKey(event)];
    const cursor = new Date(start);
    cursor.setHours(0, 0, 0, 0);
    const lastIncluded = new Date(end.getTime() - 1);
    lastIncluded.setHours(0, 0, 0, 0);
    const days: string[] = [];
    while (cursor <= lastIncluded) {
      days.push(calendarDayKey(cursor));
      cursor.setDate(cursor.getDate() + 1);
    }
    return days;
  }
  const start = event.start.slice(0, 10);
  const end = event.end.slice(0, 10);
  if (!/^\d{4}-\d{2}-\d{2}$/.test(start) || !/^\d{4}-\d{2}-\d{2}$/.test(end) || end <= start) return [start];
  const days: string[] = [];
  const cursor = new Date(`${start}T00:00:00`);
  const lastExclusive = new Date(`${end}T00:00:00`);
  while (cursor < lastExclusive) {
    days.push(`${cursor.getFullYear()}-${String(cursor.getMonth() + 1).padStart(2, "0")}-${String(cursor.getDate()).padStart(2, "0")}`);
    cursor.setDate(cursor.getDate() + 1);
  }
  return days;
}

export function monthDays(visibleDate: Date, events: EventRecord[]): MonthDay[] {
  const year = visibleDate.getFullYear();
  const month = visibleDate.getMonth();
  const firstWeekday = (new Date(year, month, 1).getDay() + 6) % 7;
  const byDay = new Map<string, EventRecord[]>();
  events.forEach((event) => eventDayKeys(event).forEach((key) => byDay.set(key, [...(byDay.get(key) ?? []), event])));
  return Array.from({ length: 42 }, (_, index) => {
    const day = index - firstWeekday + 1;
    const date = new Date(year, month, day);
    const key = calendarDayKey(date);
    return { date, key, events: day > 0 && day <= new Date(year, month + 1, 0).getDate() ? byDay.get(key) ?? [] : [] };
  });
}

const VIEW_OPTIONS: Array<{ value: ViewName; label: string }> = [
  { value: "timeGridDay", label: "Day" },
  { value: "timeGridWeek", label: "Week" },
  { value: "dayGridMonth", label: "Month" },
  { value: "listWeek", label: "List" },
];

export default function CalendarPage() {
  const { username, csrf_token: csrfToken, calendars: allCalendars, settings } = useBootstrapData();
  const calendars = useMemo(() => allCalendars.filter((calendar) => calendar.enabled !== false), [allCalendars]);
  const calendarRef = useRef<FullCalendar>(null);
  const initialScrollTime = useMemo(() => currentTimeScrollTime(), []);
  const queryClient = useQueryClient();
  const [range, setRange] = useState<Range>(null);
  const [miniCalendarDate, setMiniCalendarDate] = useState(() => new Date());
  const [view, setView] = useState<ViewName>(() => {
    try {
      const saved = localStorage.getItem(CALENDAR_VIEW_STORAGE_KEY);
      if (VIEW_OPTIONS.some((option) => option.value === saved)) return saved as ViewName;
    } catch { /* use responsive default */ }
    return window.matchMedia?.("(max-width: 760px)").matches ? "timeGridDay" : "timeGridWeek";
  });
  const visibilityKey = "calendar:visibility:v2:" + username;
  const [overrides, setOverrides] = useState(() => loadVisibility(visibilityKey, calendars));
  useEffect(() => { persistVisibility(visibilityKey, overrides); }, [visibilityKey, overrides]);
  // Keep selection-dependent effects stable across equivalent catalog refreshes.
  const selectionKey = JSON.stringify(visibleIds(calendars, overrides));
  const selectedCalendarIds = useMemo<string[]>(() => JSON.parse(selectionKey), [selectionKey]);
  const resetVisibility = Object.keys(overrides).length ? () => setOverrides({}) : undefined;
  // Surface state is intentionally serializable: future deep-link support can
  // map date/view/filter/event without introducing a second ownership model.
  const wideWeek = useMediaQuery("(min-width: 1081px)") && view === "timeGridWeek";
  const compactViewport = useMediaQuery(COMPACT_LAYOUT_QUERY);
  const compactLayout = compactViewport && !wideWeek;
  const [sidebar, setSidebar] = useState(true);
  const [filters, setFilters] = useState(false);
  const [query, setQuery] = useState("");
  const [searchOpen, setSearchOpen] = useState(false);
  const [members, setMembers] = useState<string[]>([]);
  const [expanded, setExpanded] = useState(false);
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    if (!wideWeek) return;
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), 15000);
    return () => window.clearInterval(timer);
  }, [wideWeek]);
  const narrowCalendarLayout = useMediaQuery(NARROW_CALENDAR_QUERY);
  const phoneCalendarLayout = useMediaQuery(PHONE_CALENDAR_QUERY);
  const [surface, setSurface] = useState<Surface>({ kind: "none" });
  const scopePayloadRef = useRef<ScopePayload | null>(null);
  const [editEvent, setEditEvent] = useState<EventAction | null>(null);
  const [notice, setNotice] = useState<Notice>(null);
  const [showUpdatedStatus, setShowUpdatedStatus] = useState(false);
  const [deleteConfirm, setDeleteConfirm] = useState<EventAction | null>(null);
  const lastPolledDataUpdatedAtRef = useRef(0);
  const [pollingAttempts, setPollingAttempts] = useState(0);
  const refreshStartedAtRef = useRef(0);
  const [pollingCapped, setPollingCapped] = useState(false);
  const sortedSelectedCalendarIds = useMemo(() => sortCalendarIds(selectedCalendarIds), [selectedCalendarIds]);

  const sourceAuthority = useSourceAuthority();
  const authorityVersion = useSyncExternalStore(sourceAuthority.subscribe, sourceAuthority.getSnapshot, sourceAuthority.getSnapshot);
  const eventsQuery = useQuery({
    queryKey: ["events", range?.start, range?.end, sortedSelectedCalendarIds],
    queryFn: async () => {
      const authorityOrder = sourceAuthority.nextOrder();
      const response = await getEvents(range!.start, range!.end, sortedSelectedCalendarIds);
      // A range request may finish after its page has unmounted.
      sourceAuthority.observe(authorityOrder, response.sources ?? []);
      return { ...response, authorityOrder };
    },
    enabled: Boolean(range && sortedSelectedCalendarIds.length),
    retry: (failureCount, error) => !isSessionExpiredError(error) && failureCount < 1,
    placeholderData: (previous) => previous,
    refetchInterval: (query) => {
      if (query.state.error) return false;
      const sources = query.state.data?.sources;
      const pending = eventStatusPollInterval(sources, pollingAttempts);
      if (pending || !sources?.some((source) => source.revision)) return pending;
      const now = Date.now();
      return sources.reduce((delay, source) => {
        const remaining = source.valid_until ? Date.parse(source.valid_until) - now : NaN;
        return remaining > 0 ? Math.min(delay, Math.max(1000, remaining)) : delay;
      }, 30_000);
    },
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: (query) => query.state.data?.sources?.some((source) => source.revision) ? "always" : true,
  });
  const responseOrder = eventsQuery.data?.authorityOrder ?? 0;
  const { unavailableIds, disabledIds, staleIds } = useMemo(() => sourceAuthority.selection(responseOrder), [sourceAuthority, authorityVersion, responseOrder]);
  const [answers, setAnswers] = useState(new Map<string, { versions: string[]; response: Answer; etag?: string; epoch: number }>());
  const events = useMemo(() => {
    const available = (eventsQuery.data?.items ?? []).filter(event =>
      selectedCalendarIds.includes(event.calendarId) && !unavailableIds.has(event.calendarId) && !staleIds.has(event.calendarId));
    return filterDeclinedEvents(available.map(event => {
      const saved = answers.get(calendarEventKey(event));
      if (!saved || !event.etag || !saved.versions.includes(event.etag) ||
          !sourceAuthority.isCurrent(event.calendarId, saved.epoch)) return event;
      return { ...event, selfResponseStatus: saved.response, etag: saved.etag };
    }), settings.hideDeclinedEvents === true);
  }, [eventsQuery.data, selectedCalendarIds, unavailableIds, staleIds, settings.hideDeclinedEvents, answers, sourceAuthority]);
  useEffect(() => {
    setSurface((current) => {
      if ((current.kind === "event" || current.kind === "scope") && (!selectedCalendarIds.includes(current.event.calendarId) || !sourceAuthority.isCurrent(current.event.calendarId, current.epoch))) {
        if (current.kind === "scope") scopePayloadRef.current = null;
        return { kind: "none" };
      }
      return current;
    });
    setEditEvent((current) => current && (!selectedCalendarIds.includes(current.event.calendarId) || !sourceAuthority.isCurrent(current.event.calendarId, current.epoch)) ? null : current);
    setDeleteConfirm((current) => current && (!selectedCalendarIds.includes(current.event.calendarId) || !sourceAuthority.isCurrent(current.event.calendarId, current.epoch)) ? null : current);
  }, [sourceAuthority, authorityVersion, selectedCalendarIds]);
  const displayedSourceStatus = useMemo(() => {
    const response = eventsQuery.data;
    if (!response) return null;
    const selected = new Set(sortedSelectedCalendarIds);
    const sources = response.sources?.filter((source) => selected.has(source.calendar_id));
    const complete = sources && sources.length !== response.sources?.length
      ? sources.every((source) => source.complete)
      : response.complete;
    const hidden = sortedSelectedCalendarIds.filter((id) => unavailableIds.has(id) || staleIds.has(id));
    if (!hidden.length) return { sources, complete };
    const visibleSources = new Map(sources?.map((source) => [source.calendar_id, source]));
    for (const calendar_id of hidden) {
      const disabled = disabledIds.has(calendar_id);
      visibleSources.set(calendar_id, { calendar_id, provider: "", status: disabled ? "disabled" : "unavailable", complete: disabled, stale: !disabled });
    }
    const projected = [...visibleSources.values()];
    return { sources: projected, complete: (complete || visibleSources.size === selected.size) && projected.every((source) => source.complete) };
  }, [eventsQuery.data, sortedSelectedCalendarIds, unavailableIds, disabledIds, staleIds]);
  const baseEventStatus = displayedSourceStatus ? summarizeEventSources(displayedSourceStatus) : null;
  const eventStatus = baseEventStatus?.kind === "syncing" && pollingCapped ? { ...baseEventStatus, kind: "stale" as const, label: "Sync paused; refresh to try again" } : baseEventStatus;
  const quietSync = wideWeek && !showUpdatedStatus && eventStatus?.kind === "syncing";
  const visibleEventStatus = quietSync || (eventStatus?.kind === "updated" && !showUpdatedStatus) ? null : eventStatus;
  const hasPendingSources = hasActiveEventSync(eventsQuery.data?.sources);
  const eventsById = useMemo(() => new Map(events.map((event) => [calendarEventKey(event), event])), [events]);
  const calendarById = useMemo(() => new Map(calendars.map((calendar) => [calendar.id, calendar])), [calendars]);
  const matches = useMemo(() => {
    const term = query.trim().toLocaleLowerCase();
    if (!wideWeek || !term) return events;
    return events.filter(e => [e.title, e.location, calendarById.get(e.calendarId)?.name]
      .some(value => value?.toLocaleLowerCase().includes(term)));
  }, [events, wideWeek, query, calendarById]);
  const calendarEvents = useMemo(() => wideWeek ? weekCards(matches, calendarById, expanded)
    : events.map(event => toCalendarEvent(event, calendarById.get(event.calendarId))),
    [wideWeek, matches, expanded, events, calendarById]);
  const group = wideWeek && surface.kind === "none" ? members.flatMap(id => {
    const event = eventsById.get(id);
    return event ? [event] : [];
  }) : [];
  const trusted = eventsQuery.data?.complete && !eventsQuery.isError && !eventsQuery.isPlaceholderData &&
    !hasPendingSources && selectedCalendarIds.length > 0 && selectedCalendarIds.every(id =>
      !unavailableIds.has(id) && !staleIds.has(id) && eventsQuery.data?.sources?.some(source =>
        source.calendar_id === id && source.complete && !source.stale &&
        (source.valid_until ? Date.parse(source.valid_until) > now : !source.revision)));
  useEffect(() => { setMembers([]); }, [range?.start, view, query, selectedCalendarIds, wideWeek]);
  useEffect(() => { if (surface.kind !== "none") setMembers([]); }, [surface.kind]);
  useEffect(() => {
    if (!members.length) return;
    function close(event: KeyboardEvent) { if (event.key === "Escape") setMembers([]); }
    window.addEventListener("keydown", close);
    return () => window.removeEventListener("keydown", close);
  }, [members.length]);
  useEffect(() => {
    if (!wideWeek) return;
    const frame = requestAnimationFrame(() => calendarRef.current?.getApi().updateSize());
    return () => cancelAnimationFrame(frame);
  }, [sidebar, wideWeek, group.length, surface.kind]);
  function jump(date: Date) {
    setMembers([]);
    setSurface({kind:"none"});
    setMiniCalendarDate(date);
    calendarRef.current?.getApi().gotoDate(date);
  }
  const showMobileMonth = phoneCalendarLayout && view === "dayGridMonth";

  const invalidateEvents = () => void queryClient.invalidateQueries({ queryKey: ["events"] });
  useEffect(() => {
    setPollingAttempts(0);
    setPollingCapped(false);
    lastPolledDataUpdatedAtRef.current = 0;
  }, [range?.start, range?.end, sortedSelectedCalendarIds]);
  const refreshMutation = useMutation({
    mutationFn: (calendarIds: string[]) => refreshCalendars(csrfToken, calendarIds),
    onSuccess: (result) => {
      if (result.sessionExpired.length) {
        const queued = result.queued.length ? `${result.queued.length} refresh${result.queued.length === 1 ? "" : "es"} queued. ` : "";
        setNotice({ message: `${queued}Your session expired; returning to sign in.`, intent: "error" });
        navigateToApp();
        return;
      }
      if (result.queued.length && (result.rejected.length || result.unknown.length)) {
        const rejected = result.rejected.length ? ` ${result.rejected.length} rejected.` : "";
        const unknown = result.unknown.length ? ` ${result.unknown.length} outcome${result.unknown.length === 1 ? "" : "s"} unconfirmed.` : "";
        setNotice({ message: `${result.queued.length} refresh${result.queued.length === 1 ? "" : "es"} queued.${rejected}${unknown} No automatic retry was attempted.`, intent: "warning" });
      } else if (result.queued.length) {
        refreshStartedAtRef.current = eventsQuery.dataUpdatedAt;
        setShowUpdatedStatus(true);
        setNotice({ message: `${result.queued.length} calendar refresh${result.queued.length === 1 ? "" : "es"} queued.`, intent: "success" });
      } else if (result.rejected.length || result.unknown.length) {
        const rejected = result.rejected.length ? `${result.rejected.length} refresh${result.rejected.length === 1 ? "" : "es"} rejected.` : "";
        const unknown = result.unknown.length ? `${result.unknown.length} outcome${result.unknown.length === 1 ? "" : "s"} unconfirmed.` : "";
        setNotice({ message: `${rejected} ${unknown} No automatic retry was attempted.`.trim(), intent: "error" });
      }
    },
    onError: (error) => { if (isSessionExpiredError(error)) navigateToApp(); else setNotice({ message: safeError(error), intent: "error" }); },
    onSettled: invalidateEvents,
  });
  useEffect(() => {
    if (!hasPendingSources) {
      setPollingAttempts(0);
      setPollingCapped(false);
      lastPolledDataUpdatedAtRef.current = eventsQuery.dataUpdatedAt;
      return;
    }
    if (eventsQuery.dataUpdatedAt && eventsQuery.dataUpdatedAt !== lastPolledDataUpdatedAtRef.current) {
      lastPolledDataUpdatedAtRef.current = eventsQuery.dataUpdatedAt;
      setPollingAttempts((current) => {
        const next = Math.min(EVENT_STATUS_POLL_MAX_ATTEMPTS, current + 1);
        if (next >= EVENT_STATUS_POLL_MAX_ATTEMPTS) setPollingCapped(true);
        return next;
      });
    }
  }, [hasPendingSources, eventsQuery.dataUpdatedAt]);
  useEffect(() => {
    if (!showUpdatedStatus || eventStatus?.kind !== "updated" || eventsQuery.dataUpdatedAt <= refreshStartedAtRef.current) return;
    const timeout = window.setTimeout(() => setShowUpdatedStatus(false), SUCCESS_STATUS_DURATION_MS);
    return () => window.clearTimeout(timeout);
  }, [eventStatus?.kind, eventsQuery.dataUpdatedAt, showUpdatedStatus]);
  const createMutation = useMutation({
    mutationFn: ({ payload, epoch }: { payload: EventCreateRequest; epoch: number }) => {
      if (!sourceAuthority.isCurrent(payload.calendar_id, epoch)) throw new Error("Calendar access changed");
      return createEvent(csrfToken, payload);
    },
    onSuccess: (event, { payload, epoch }) => {
      if (!sourceAuthority.isCurrent(payload.calendar_id, epoch)) return;
      setSurface({ kind: "none" });
      setNotice(mutationNotice("Event created", event.warnings));
      invalidateEvents();
    },
    onError: (error, { payload, epoch }) => {
      if (!sourceAuthority.isCurrent(payload.calendar_id, epoch)) return;
      if (isSessionExpiredError(error)) navigateToApp(); else setNotice({ message: safeError(error), intent: "error" });
    },
  });
  function isCurrentAction(event: EventRecord, epoch: number) {
    return selectedCalendarIds.includes(event.calendarId) && sourceAuthority.isCurrent(event.calendarId, epoch);
  }
  function actionForDisplayedEvent(event: EventRecord): EventAction | null {
    const epoch = sourceAuthority.epoch(event.calendarId);
    if (sourceAuthority.isUnavailable(event.calendarId) || (epoch && responseOrder <= epoch)) return null;
    return { event, epoch };
  }
  const invitation = useMutation({
    retry: false,
    mutationFn: ({ event, epoch, choice }: EventAction & { choice: InvitationChoice }) => {
      if (!isCurrentAction(event, epoch)) throw new Error("Calendar access changed");
      return respondToInvitation(csrfToken, event, choice);
    },
    onSuccess(result, { event, epoch, choice }) {
      if (result.status === "prepared" || !isCurrentAction(event, epoch)) return;
      const key = calendarEventKey(event);
      if (!choice.series && event.etag) {
        const tag = event.etag;
        setAnswers(previous => {
          const next = new Map(previous);
          const old = previous.get(key);
          const versions = old?.etag === tag ? [...old.versions, tag] : [tag];
          next.set(key, { versions, epoch, response: choice.response, etag: result.etag });
          return next;
        });
      }
      setSurface(current => current.kind === "event" && calendarEventKey(current.event) === key ? { kind: "none" } : current);
      setNotice(mutationNotice(result.sync_warning ? "Response saved. Calendar refresh delayed." :
        choice.series ? "Series response saved. Refreshing calendar…" : "Response saved"));
      invalidateEvents();
    },
    onError(error, { event, epoch }) {
      if (!isCurrentAction(event, epoch)) return;
      if (isSessionExpiredError(error)) navigateToApp();
      else setNotice({ message: error instanceof APIError && error.status === 403
        ? "You no longer have permission to respond to this invitation. Check calendar access."
        : safeError(error), intent: "error" });
      invalidateEvents();
    },
  });
  const updateMutation = useMutation({
    mutationFn: (args: { event: EventRecord; epoch: number; payload: Parameters<typeof updateEvent>[3]; revert?: () => void }) => {
      if (!isCurrentAction(args.event, args.epoch)) throw new Error("Calendar access changed");
      return updateEvent(csrfToken, args.event.calendarId, args.event.id, args.payload);
    },
    onSuccess: (event, variables) => { if (!isCurrentAction(variables.event, variables.epoch)) return; setSurface((current) => current.kind === "event" && calendarEventKey(current.event) === calendarEventKey(variables.event) ? { kind: "event", event, epoch: variables.epoch } : current); setEditEvent((current) => current && calendarEventKey(current.event) === calendarEventKey(variables.event) ? null : current); setNotice(mutationNotice("Event updated", event.warnings)); invalidateEvents(); },
    onError: (error, variables) => { if (!isCurrentAction(variables.event, variables.epoch)) return; variables.revert?.(); if (isSessionExpiredError(error)) navigateToApp(); else if (error instanceof APIError && error.status === 409) { setNotice({ message: "This event changed elsewhere. We refreshed it; please try again.", intent: "error" }); void queryClient.invalidateQueries({ queryKey: ["events"] }); } else setNotice({ message: safeError(error), intent: "error" }); },
  });
  const deleteMutation = useMutation({
    mutationFn: (args: { event: EventRecord; epoch: number; scope?: "single" | "following" | "series" }) => {
      if (!isCurrentAction(args.event, args.epoch)) throw new Error("Calendar access changed");
      return deleteEvent(csrfToken, args.event.calendarId, args.event.id, { scope: args.scope ?? "single", expected_etag: args.event.etag, effective_from: args.scope === "following" ? args.event.originalStart : undefined });
    },
    onSuccess: (result, variables) => { if (!isCurrentAction(variables.event, variables.epoch)) return; setSurface((current) => (current.kind === "event" || current.kind === "scope") && calendarEventKey(current.event) === calendarEventKey(variables.event) ? { kind: "none" } : current); setNotice(mutationNotice("Event deleted", result.warnings)); invalidateEvents(); },
    onError: (error, variables) => { if (!isCurrentAction(variables.event, variables.epoch)) return; if (isSessionExpiredError(error)) navigateToApp(); else setNotice({ message: safeError(error), intent: "error" }); },
  });
  useEffect(() => {
    if (isSessionExpiredError(eventsQuery.error)) navigateToApp();
  }, [eventsQuery.error]);

  function changeView(nextView: ViewName) {
    setView(nextView);
    try { localStorage.setItem(CALENDAR_VIEW_STORAGE_KEY, nextView); } catch { /* persistence is optional */ }
    calendarRef.current?.getApi().changeView(phoneCalendarLayout && nextView === "timeGridWeek" ? "mobileThreeDay" : nextView);
  }

  useEffect(() => {
    if (view !== "timeGridWeek") return;
    calendarRef.current?.getApi().changeView(phoneCalendarLayout ? "mobileThreeDay" : "timeGridWeek");
  }, [phoneCalendarLayout, view]);

  function navigate(direction: "prev" | "next" | "today") {
    const api = calendarRef.current?.getApi();
    if (!api) return;
    if (direction === "today") api.today(); else direction === "prev" ? api.prev() : api.next();
  }
  function toggleCalendar(calendar: CalendarRecord) {
    if (!calendar.capability.read) return;
    setOverrides(current => ({ ...current, [calendar.id]: !selectedCalendarIds.includes(calendar.id) }));
  }
  function openCreate(preset?: Partial<EventDraft>) { setSurface({ kind: "create", preset }); }
  function openEdit(action: EventAction) {
    const { event, epoch } = action;
    if (!isCurrentAction(event, epoch) || !canWriteEvent(event, calendarById.get(event.calendarId))) return;
    setSurface({ kind: "none" });
    setEditEvent({ event, epoch });
  }
  function handleSelect(selection: DateSelectArg) {
    const start = selection.allDay ? selection.startStr : toLocalInputValue(selection.start.toISOString());
    const end = selection.allDay ? selection.endStr : toLocalInputValue(selection.end.toISOString());
    openCreate({ start, end, allDay: selection.allDay });
  }
  function handleEventClick(info: EventClickArg) {
    const ids = info.event.extendedProps.members as string[] | undefined;
    if (ids) {
      setSurface({kind:"none"});
      if (info.event.start) setMiniCalendarDate(info.event.start);
      setMembers(ids);
      return;
    }
    const event = eventsById.get(info.event.id) ?? info.event.extendedProps.event as EventRecord | undefined;
    if (event) selectEvent(event);
  }
  function selectEvent(event: EventRecord) {
    const action = actionForDisplayedEvent(event);
    if (action) setSurface({ kind: "event", ...action });
  }
  function handleMove(info: EventDropArg | EventResizeDoneArg) {
    const event = eventsById.get(info.event.id) ?? info.event.extendedProps.event as EventRecord | undefined;
    if (!event) { info.revert(); return; }
    const action = actionForDisplayedEvent(event);
    if (!action) return;
    if (!canWriteEvent(event, calendarById.get(event.calendarId)) || !info.event.start || !info.event.end) { info.revert(); return; }
    const payload = toReschedulePayload(event, info.event.start, info.event.end);
    if (event.recurrence?.isRecurring) {
      scopePayloadRef.current = { revert: info.revert, payload };
      setSurface({ kind: "scope", ...action, action: "reschedule" });
    } else {
      updateMutation.mutate({ ...action, payload, revert: info.revert });
    }
  }
  function confirmScope(scope: "single" | "following" | "series") {
    if (surface.kind !== "scope") return;
    const { event, action, epoch } = surface;
    if (!isCurrentAction(event, epoch)) return;
    const { revert, payload } = scopePayloadRef.current ?? {};
    scopePayloadRef.current = null;
    setSurface({ kind: "none" });
    if (action === "delete") deleteMutation.mutate({ event, epoch, scope });
    else if ((action === "reschedule" || action === "edit") && payload) updateMutation.mutate({ event, epoch, payload: withMutationScope(event, payload, scope), revert });
  }
  function askDelete(action: EventAction) {
    const { event, epoch } = action;
    if (!isCurrentAction(event, epoch)) return;
    if (event.recurrence?.isRecurring) setSurface({ kind: "scope", event, epoch, action: "delete" });
    else { setSurface({ kind: "none" }); setDeleteConfirm({ event, epoch }); }
  }
  function saveDraft(draft: EventDraft, calendarId: string) {
    if (surface.kind === "create") {
      if (sourceAuthority.isUnavailable(calendarId)) return;
      createMutation.mutate({ payload: toCreatePayload(calendarId, draft), epoch: sourceAuthority.epoch(calendarId) });
    }
    else if (editEvent && isCurrentAction(editEvent.event, editEvent.epoch)) {
      const payload = toUpdatePayload(editEvent.event, draft);
      if (editEvent.event.recurrence?.isRecurring) { scopePayloadRef.current = { payload }; setSurface({ kind: "scope", ...editEvent, action: "edit" }); setEditEvent(null); }
      else updateMutation.mutate({ ...editEvent, payload });
    }
  }
  function refreshCalendarIds(candidateIds: string[]) {
    const readable = calendars.filter((calendar) => calendar.capability.read && candidateIds.includes(calendar.id)).map((calendar) => calendar.id);
    if (readable.length) {
      setPollingAttempts(0);
      setPollingCapped(false);
      lastPolledDataUpdatedAtRef.current = 0;
      refreshMutation.mutate(readable);
    }
  }

  function refreshSelectedCalendars() {
    const refreshable = sortedSelectedCalendarIds.filter((id) => !sourceAuthority.isUnavailable(id));
    if (refreshable.length) refreshCalendarIds(refreshable);
    else void eventsQuery.refetch();
  }

  function refreshAffectedCalendars(ids: string[]) {
    refreshCalendarIds(ids.filter((id) => sortedSelectedCalendarIds.includes(id) &&
      !sourceAuthority.isUnavailable(id) && responseOrder > sourceAuthority.epoch(id)));
  }

  function resumeParkedCalendars() {
    refreshAffectedCalendars(eventStatus?.resumeCalendarIds ?? []);
  }

  function refreshDegradedCalendars() {
    const degraded = eventStatus?.kind === "degraded" ? eventStatus.degradedCalendarIds ?? [] : [];
    refreshAffectedCalendars(degraded);
  }

  function showAllCalendars() {
    setOverrides(current => ({ ...current, ...Object.fromEntries(
      calendars.filter(c => c.capability.read).map(c => [c.id, true])
    ) }));
  }

  const sheetOpen = compactLayout && (surface.kind === "filters" || surface.kind === "event");
  const drawer = surface.kind === "event" || group.length > 0;
  const persistentSidebar = wideWeek ? sidebar && (!drawer || !compactViewport) : !compactLayout;
  const weekAgenda = <WeekPlan date={miniCalendarDate} now={now} events={matches} schedule={trusted ? events : undefined}
    calendars={calendarById} jump={jump} select={selectEvent}/>;
  return <div className={`calendar-screen ${wideWeek ? "dayline-week" : ""} ${persistentSidebar || surface.kind === "filters" ? "with-sidebar" : "wide"} ${drawer ? "with-drawer" : ""}`}>
    {wideWeek && <div className="week-toolbar">
      <button className="icon-button" aria-label="Toggle sidebar" aria-pressed={persistentSidebar}
        onClick={() => { if (drawer && compactViewport) { setMembers([]); setSurface({kind:"none"}); setSidebar(true); } else setSidebar(!sidebar); }}><PanelLeft size={19}/></button>
      <strong>{miniCalendarDate.toLocaleDateString(undefined,{month:"long",year:"numeric"})}
        {(eventsQuery.isFetching || quietSync || refreshMutation.isPending) &&
          <RefreshCw className="week-refresh spin" size={13} role="status" aria-label="Syncing"/>}
      </strong>
      <button className="icon-button" aria-label="Previous period" onClick={() => navigate("prev")}><ChevronLeft size={18}/></button>
      <button className="button button-outline" onClick={() => navigate("today")}>Today</button>
      <button className="icon-button" aria-label="Next period" onClick={() => navigate("next")}><ChevronRight size={18}/></button>
      <div className="view-switcher" role="group" aria-label="Calendar view">{VIEW_OPTIONS.map(opt =>
        <button key={opt.value} aria-pressed={view===opt.value} className={view===opt.value?"is-selected":""} onClick={() => changeView(opt.value)}>{opt.label}</button>)}</div>
      {usingCalendarMocks && <small>Mock data</small>}
      <button className="icon-button" aria-label="Search week" aria-pressed={searchOpen}
        onClick={() => { setSearchOpen(!searchOpen); setQuery(""); }}><Search size={18}/></button>
      <button className="icon-button" aria-label="Choose calendars" onClick={() => {
        setMembers([]);setSurface({kind:"none"});setFilters(!persistentSidebar || !filters);setSidebar(true);
      }}><ListFilter size={19}/></button>
      {expanded && <button className="icon-button" title="Group overlapping events" onClick={() => setExpanded(false)}>⇶</button>}
      <ManageMenu/>
      <button className="button button-primary" onClick={() => openCreate()}><Plus size={17}/> New event</button>
    </div>}
    {persistentSidebar && <aside className="calendar-sidebar is-open" aria-label="Calendar filters">
      {wideWeek && !filters ? weekAgenda : <CalendarSidebar showClose={false} week={wideWeek} visibleDate={miniCalendarDate} calendars={calendars} selected={selectedCalendarIds} onToggle={toggleCalendar} onReset={resetVisibility} onCreate={() => openCreate()} onRefresh={refreshSelectedCalendars} refreshDisabled={refreshMutation.isPending || !sortedSelectedCalendarIds.length} refreshing={refreshMutation.isPending} onClose={() => undefined} onJumpToDate={(date) => { calendarRef.current?.getApi().gotoDate(date); }} />}
      {wideWeek && <div className="week-footer">
        <button className="button" onClick={() => setFilters(!filters)}><ListFilter size={16}/>{filters ? "Agenda" : "Calendars · " + selectedCalendarIds.length}</button>
        <button className="icon-button" disabled={refreshMutation.isPending || !sortedSelectedCalendarIds.length} aria-label="Refresh selected calendars" onClick={refreshSelectedCalendars}><RefreshCw size={16}/></button>
      </div>}
    </aside>}
    {surface.kind === "filters" && compactLayout && <SurfaceSheet className="calendar-sidebar" labelledBy="calendar-filters-title" onClose={() => setSurface({ kind: "none" })}><CalendarSidebar visibleDate={miniCalendarDate} calendars={calendars} selected={selectedCalendarIds} onToggle={toggleCalendar} onReset={resetVisibility} onCreate={() => openCreate()} onRefresh={refreshSelectedCalendars} refreshDisabled={refreshMutation.isPending || !sortedSelectedCalendarIds.length} refreshing={refreshMutation.isPending} onClose={() => setSurface({ kind: "none" })} onJumpToDate={(date) => { calendarRef.current?.getApi().gotoDate(date); setSurface({ kind: "none" }); }} /></SurfaceSheet>}
    <main className="calendar-main" inert={sheetOpen} aria-hidden={sheetOpen || undefined}>
      {wideWeek && searchOpen && <div className="week-search"><input type="search" autoFocus aria-label="Search title, location or calendar" placeholder="Search title, location or calendar" value={query} onChange={e => setQuery(e.target.value)} onKeyDown={e => {if(e.key === "Escape"){setSearchOpen(false);setQuery("");}}}/><span>{matches.length} {matches.length === 1 ? "event" : "events"}</span></div>}
      {!wideWeek && <div className={`calendar-toolbar ${showMobileMonth ? "is-mobile-month-toolbar" : ""}`}>
        {!showMobileMonth && <div className="toolbar-primary"><button className="button button-outline today-button" onClick={() => navigate("today")}>Today</button><div className="nav-arrows"><button className="icon-button bordered" onClick={() => navigate("prev")} aria-label="Previous period"><ChevronLeft size={19} /></button><button className="icon-button bordered" onClick={() => navigate("next")} aria-label="Next period"><ChevronRight size={19} /></button></div><span className="date-title" aria-live="polite">{calendarRef.current?.getApi().view.title ?? "Calendar"}</span></div>}
        <div className="toolbar-actions">{!showMobileMonth && <div className="toolbar-scroll-controls">{!persistentSidebar && <><button className="button button-primary calendar-create-button" onClick={() => openCreate()} aria-label="New event" title="New event"><Plus size={16} /><span>New event</span></button><button className="button button-outline calendar-filter-button" onClick={() => setSurface({ kind: "filters" })} aria-label="Choose calendars" title="Choose calendars"><CalendarDays size={17} /><span className="calendar-filter-label">Calendars</span></button></>}</div>}{usingCalendarMocks && !showMobileMonth && <span className="mock-data-indicator" role="status">Mock data</span>}{phoneCalendarLayout || !narrowCalendarLayout ? <div className="view-switcher" role="group" aria-label="Calendar view">{VIEW_OPTIONS.map((option) => <button key={option.value} className={view === option.value ? "is-selected" : ""} aria-pressed={view === option.value} onClick={() => changeView(option.value)}>{option.label}</button>)}</div> : <label className="compact-view-picker"><span className="visually-hidden">Calendar view</span><select value={view} onChange={(event) => changeView(event.target.value as ViewName)}>{VIEW_OPTIONS.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}</select></label>}</div>
      </div>}
      <div className="calendar-mobile-filter"><button className="button button-outline" onClick={() => setSurface({ kind: "filters" })}><ListFilter size={16} /> Calendars</button><button className="button button-primary" onClick={() => openCreate()}><Plus size={16} /> New event</button></div>
      {visibleEventStatus && <EventSyncStatus summary={visibleEventStatus} onResume={resumeParkedCalendars} onRepair={refreshDegradedCalendars} refreshing={refreshMutation.isPending} />}
      {notice && <div className={`notice notice--${notice.intent}`} role={notice.intent === "error" ? "alert" : "status"}><span>{notice.message}</span><button className="icon-button" onClick={() => setNotice(null)} aria-label="Dismiss notice"><X size={16} /></button></div>}
      {!selectedCalendarIds.length ? <EmptyState title="No calendars selected" message="Choose at least one calendar from the sidebar to see your events." action={<button className="button button-secondary" onClick={showAllCalendars}>Show all calendars</button>} /> : <div className={`calendar-canvas-wrap ${narrowCalendarLayout && !phoneCalendarLayout && view === "timeGridWeek" ? "is-narrow-week" : ""} ${phoneCalendarLayout && view === "timeGridWeek" ? "is-phone-week" : ""} ${showMobileMonth ? "has-mobile-month" : ""}`}>
        {eventsQuery.isPending && !eventsQuery.data && <div className="calendar-overlay"><LoadingState label="Loading events" /></div>}
        {eventsQuery.isError && !events.length && <div className="calendar-overlay"><ErrorState message={safeError(eventsQuery.error)} retry={() => void eventsQuery.refetch()} /></div>}
        {showMobileMonth && <MobileMonth visibleDate={miniCalendarDate} events={events} calendars={calendarById} onNavigate={navigate} onSelectDay={(date) => { calendarRef.current?.getApi().gotoDate(date); changeView("timeGridDay"); }} onSelectEvent={selectEvent} onCreate={() => openCreate()} onFilters={() => setSurface({ kind: "filters" })} />}
        <FullCalendar ref={calendarRef}
          dayHeaderContent={wideWeek ? arg => <button className={sameDay(arg.date, miniCalendarDate) ? "chosen" : ""}
            aria-pressed={sameDay(arg.date,miniCalendarDate)} onClick={() => jump(arg.date)}>{arg.date.toLocaleDateString("en",{weekday:"short"}).toUpperCase()}<b>{arg.date.getDate()}</b></button> : undefined}
          dayCellClassNames={wideWeek ? arg => sameDay(arg.date, miniCalendarDate) ? ["week-chosen"] : [] : undefined}
          slotLabelFormat={wideWeek ? { hour:"2-digit", minute:"2-digit", hour12:false } : undefined}
          eventClassNames={wideWeek ? arg => arg.event.extendedProps.members ? ["week-cluster"] : [] : undefined}
          eventDidMount={arg => {
            if (arg.event.extendedProps.members) {
              arg.el.setAttribute("aria-label", "Show " + arg.event.extendedProps.members.length + " overlapping events");
              arg.el.setAttribute("role","button");
              arg.el.tabIndex = 0;
              arg.el.onkeydown = key => {
                if (key.key === "Enter" || key.key === " ") { key.preventDefault(); arg.el.click(); }
              };
            }
          }}
           plugins={[dayGridPlugin, timeGridPlugin, listPlugin, interactionPlugin]} initialView={phoneCalendarLayout && view === "timeGridWeek" ? "mobileThreeDay" : view} initialDate={usingCalendarMocks ? "2026-08-25" : undefined} firstDay={1} scrollTime={wideWeek ? String(Math.max(0, new Date(now).getHours()-6)).padStart(2,"0")+":00:00" : initialScrollTime} headerToolbar={false} height="100%" expandRows selectable selectMirror editable eventStartEditable eventDurationEditable nowIndicator slotEventOverlap={false} dayMaxEventRows={3} moreLinkClick="popover" views={{ mobileThreeDay: { type: "timeGrid", duration: { days: 3 } } }} events={calendarEvents} select={handleSelect} eventClick={handleEventClick} eventDrop={handleMove} eventResize={handleMove} datesSet={(arg: DatesSetArg) => { setRange({ start: arg.start.toISOString(), end: arg.end.toISOString() }); setMiniCalendarDate(arg.view.calendar.getDate()); }} eventContent={arg => {
          if (!wideWeek || arg.event.allDay) return <CalendarEventContent arg={arg}/>;
          const ids = arg.event.extendedProps.members as string[] | undefined;
          const color = arg.event.backgroundColor;
          const minutes = ((arg.event.end?.getTime() ?? 0)-(arg.event.start?.getTime() ?? 0))/60000;
          const maybe = (ids ? eventsById.get(ids[0]) : arg.event.extendedProps.event)?.selfResponseStatus === "tentative";
          return <div className={maybe ? "week-card invitation-maybe" : "week-card"} style={{backgroundColor: "color-mix(in srgb, "+color+" 16%, white)", color:"color-mix(in srgb, "+color+" 62%, #132335)"}}>
            {(!ids || minutes >= 35) && <strong>{maybe && "Maybe · "}{arg.event.title}</strong>}
            {ids && minutes>=55 && <strong>{eventsById.get(ids[1])?.selfResponseStatus === "tentative" && "Maybe · "}{eventsById.get(ids[1])?.title}</strong>}
            {ids ? <span>{ids.length} events ↗</span> : minutes >= 40 && arg.event.start && arg.event.end && <span>{time(+arg.event.start)}–{time(+arg.event.end)}</span>}
          </div>;
        }} />
      </div>}
    </main>
    {group.length>0 && <aside className="event-drawer is-open week-group" aria-label="Overlapping events">
      <div className="drawer-header">Overlapping events<button className="icon-button" aria-label="Close group" onClick={() => setMembers([])}><X size={18}/></button></div>
      <h3>{miniCalendarDate.toLocaleDateString(undefined,{weekday:"long",month:"short",day:"numeric"})}</h3>
      {group.map(e => <MeetingRow key={calendarEventKey(e)} event={e} calendars={calendarById} select={selectEvent}/>)}
      <button className="button button-outline" onClick={() => {jump(miniCalendarDate);changeView("timeGridDay");}}>Open day</button>
      <button className="button" onClick={() => {setMembers([]);setExpanded(true);}}>Show separately for dragging</button>
    </aside>}
    {surface.kind === "event" && isCurrentAction(surface.event, surface.epoch) && (compactLayout ? <SurfaceSheet className="event-drawer" labelledBy="event-details-title" onClose={() => setSurface({ kind: "none" })}><EventDrawer event={eventsById.get(calendarEventKey(surface.event)) ?? surface.event}
        controls={<InvitationControls key={calendarEventKey(surface.event)}
          event={eventsById.get(calendarEventKey(surface.event)) ?? surface.event}
          busy={invitation.isPending} send={choice => invitation.mutateAsync({
            event: eventsById.get(calendarEventKey(surface.event)) ?? surface.event, epoch: surface.epoch, choice
          })} />} calendar={calendarById.get(surface.event.calendarId)} onClose={() => setSurface({ kind: "none" })} onEdit={() => openEdit(surface)} onDelete={() => askDelete(surface)} /></SurfaceSheet> : <aside className="event-drawer is-open" aria-label="Event details"><EventDrawer event={eventsById.get(calendarEventKey(surface.event)) ?? surface.event}
        controls={<InvitationControls key={calendarEventKey(surface.event)}
          event={eventsById.get(calendarEventKey(surface.event)) ?? surface.event}
          busy={invitation.isPending} send={choice => invitation.mutateAsync({
            event: eventsById.get(calendarEventKey(surface.event)) ?? surface.event, epoch: surface.epoch, choice
          })} />} calendar={calendarById.get(surface.event.calendarId)} onClose={() => setSurface({ kind: "none" })} onEdit={() => openEdit(surface)} onDelete={() => askDelete(surface)} /></aside>)}
    {surface.kind === "create" && <EventModal mode="create" preset={surface.preset} calendars={calendars.filter((calendar) => !unavailableIds.has(calendar.id))} onClose={() => setSurface({ kind: "none" })} onSave={saveDraft} busy={createMutation.isPending || updateMutation.isPending} />}
    {editEvent && isCurrentAction(editEvent.event, editEvent.epoch) && <EventModal mode="edit" event={editEvent.event} calendars={calendars} onClose={() => setEditEvent(null)} onSave={saveDraft} busy={createMutation.isPending || updateMutation.isPending} />}
    {surface.kind === "scope" && isCurrentAction(surface.event, surface.epoch) && <ScopeDialog event={surface.event} action={surface.action} scopes={calendarById.get(surface.event.calendarId)?.capability.recurrenceScopes} onCancel={() => { if (isCurrentAction(surface.event, surface.epoch)) scopePayloadRef.current?.revert?.(); scopePayloadRef.current = null; setSurface({ kind: "none" }); }} onConfirm={confirmScope} />}
    {deleteConfirm && isCurrentAction(deleteConfirm.event, deleteConfirm.epoch) && <ConfirmDialog event={deleteConfirm.event} busy={deleteMutation.isPending} onCancel={() => setDeleteConfirm(null)} onConfirm={() => { setDeleteConfirm(null); if (isCurrentAction(deleteConfirm.event, deleteConfirm.epoch)) deleteMutation.mutate(deleteConfirm); }} />}
  </div>;
}

function useMediaQuery(query: string) {
  const [matches, setMatches] = useState(() => window.matchMedia?.(query).matches ?? false);
  useEffect(() => {
    const media = window.matchMedia?.(query);
    if (!media) return;
    const update = () => setMatches(media.matches);
    update();
    media.addEventListener?.("change", update);
    return () => media.removeEventListener?.("change", update);
  }, [query]);
  return matches;
}

function safeError(error: unknown) {
  if (!(error instanceof APIError)) return "The request could not be completed.";
  switch (error.code) {
    case "permission_denied": return "Calendar access was denied.";
    case "rate_limited": return "Calendar provider is temporarily rate limited.";
    case "not_found": return "The calendar or event was not found.";
    case "conflict": return "The event changed elsewhere. Please refresh and try again.";
    case "unsupported_capability": return "This calendar operation is not supported.";
    case "invalid_argument":
    case "invalid_recurrence": return "The calendar request is invalid.";
    case "provider_unavailable":
    case "partial_failure": return "Calendar provider is temporarily unavailable.";
    default: return error.status >= 500 ? "Calendar service is temporarily unavailable." : "The request could not be completed.";
  }
}

function mutationNotice(success: string, warnings?: string[]): Notice {
  return { message: warnings?.length ? `${success}. ${warnings.join(" ")}` : success, intent: warnings?.length ? "warning" : "success" };
}

function SurfaceSheet({ children, className, labelledBy, onClose }: { children: ReactNode; className: string; labelledBy: string; onClose: () => void }) {
  const sheetRef = useRef<HTMLElement>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  useEffect(() => {
    previousFocusRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const sheet = sheetRef.current;
    if (!sheet) return;
    const focusable = () => Array.from(sheet.querySelectorAll<HTMLElement>("button, [href], input, select, textarea, [tabindex]:not([tabindex='-1'])")).filter((element) => !element.hasAttribute("disabled"));
    const first = focusable()[0];
    (first ?? sheet).focus();
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") { event.preventDefault(); onCloseRef.current(); return; }
      if (event.key !== "Tab") return;
      const items = focusable();
      if (!items.length) { event.preventDefault(); sheet.focus(); return; }
      const current = document.activeElement;
      const firstItem = items[0];
      const lastItem = items[items.length - 1];
      if (event.shiftKey && current === firstItem) { event.preventDefault(); lastItem.focus(); }
      else if (!event.shiftKey && current === lastItem) { event.preventDefault(); firstItem.focus(); }
    };
    sheet.addEventListener("keydown", handleKeyDown);
    return () => { sheet.removeEventListener("keydown", handleKeyDown); previousFocusRef.current?.isConnected && previousFocusRef.current.focus(); };
  }, []);
  return <><button className="sidebar-scrim" type="button" aria-label="Close panel" onClick={onClose} /><aside ref={sheetRef} className={`${className} is-open`} role="dialog" aria-modal="true" aria-labelledby={labelledBy} tabIndex={-1}>{children}</aside></>;
}

export function EventSyncStatus({ summary, onResume, onRepair, refreshing }: { summary: EventStatusSummary; onResume: () => void; onRepair: () => void; refreshing: boolean }) {
  return <div className={`event-status-strip event-status-row event-status-row--${summary.kind}`} role={summary.kind === "failed" ? "alert" : "status"} aria-live="polite">
    <span>{summary.label}</span>
    {summary.recoveryDetail && <span className="event-status-detail">{summary.recoveryDetail}</span>}
    {summary.kind === "failed" && Boolean(summary.resumeCalendarIds?.length) && <button className="status-action" type="button" onClick={onResume} disabled={refreshing}>{refreshing ? "Scheduling…" : "Resume sync"}</button>}
    {summary.kind === "degraded" && <button className="status-action" type="button" onClick={onRepair} disabled={refreshing}>Refresh affected calendars</button>}
  </div>;
}

export function CalendarSidebar({ onReset, week=false, calendars, selected, onToggle, onCreate, onRefresh, refreshDisabled, refreshing, onClose, onJumpToDate, showClose = true, visibleDate = new Date() }: { onReset?: () => void; week?: boolean; calendars: CalendarRecord[]; selected: string[]; onToggle: (calendar: CalendarRecord) => void; onCreate: () => void; onRefresh: () => void; refreshDisabled: boolean; refreshing: boolean; onClose: () => void; onJumpToDate: (date: Date) => void; showClose?: boolean; visibleDate?: Date }) {
  const sourceLabel = (calendar: CalendarRecord) => calendar.accountLabel ?? providerLabel(calendar.provider);
  const groups = useMemo(() => Array.from(new Set(calendars.map(sourceLabel))), [calendars]);
  const today = new Date();
  const year = visibleDate.getFullYear();
  const month = visibleDate.getMonth();
  const firstWeekday = (new Date(year, month, 1).getDay() + 6) % 7;
  const daysInMonth = new Date(year, month + 1, 0).getDate();
  const miniDays = Array.from({ length: 42 }, (_, index) => {
    const day = index - firstWeekday + 1;
    return day > 0 && day <= daysInMonth ? day : null;
  });
  return <>{!week && <><div className="sidebar-heading"><h1 id="calendar-filters-title"><CalendarDays size={22} /> Calendar</h1>{showClose && <button className="icon-button" onClick={onClose} aria-label="Hide calendar filters"><X size={18} /></button>}</div><button className="button button-primary new-event-button" onClick={onCreate}><Plus size={17} /> New event</button></>}<div className="mini-calendar"><div className="mini-calendar-title"><strong>{new Intl.DateTimeFormat(undefined, { month: "long", year: "numeric" }).format(visibleDate)}</strong></div><div className="mini-weekdays">{["M", "T", "W", "T", "F", "S", "S"].map((day, index) => <span key={`${day}-${index}`}>{day}</span>)}</div><div className="mini-days">{miniDays.map((day, index) => day ? <button type="button" key={index} className={day === today.getDate() && month === today.getMonth() && year === today.getFullYear() ? "is-today" : ""} aria-current={day === today.getDate() && month === today.getMonth() && year === today.getFullYear() ? "date" : undefined} onClick={() => onJumpToDate(new Date(year, month, day))} aria-label={`Go to ${new Intl.DateTimeFormat(undefined, { dateStyle: "long" }).format(new Date(year, month, day))}`}>{day}</button> : <span key={index} />)}</div></div><div className="calendar-list"><div className="section-label">Calendars <span>{selected.length}/{calendars.length}</span></div>{onReset && <button className="button button-outline" onClick={onReset}>Use server defaults</button>}{groups.map((group) => <div className="calendar-group" key={group}><div className="group-title">{group}</div>{calendars.filter((calendar) => sourceLabel(calendar) === group).map((calendar) => { const identity = `${calendar.name} (${sourceLabel(calendar)})`; return <label className={`calendar-filter ${calendar.capability.read ? "" : "is-disabled"}`} key={`${calendar.id}:${calendar.accountLabel ?? calendar.provider}`} title={identity}><input type="checkbox" checked={selected.includes(calendar.id)} onChange={() => onToggle(calendar)} disabled={!calendar.capability.read} aria-label={`${identity} calendar`} /><span className="checkmark" style={{ backgroundColor: calendar.color }} /><span className="calendar-name" title={identity}>{calendar.name}</span></label>; })}</div>)}</div>{!week && <div className="sidebar-footer"><button className="button button-outline" onClick={onRefresh} disabled={refreshDisabled} aria-label="Refresh selected calendars"><RefreshCw size={16} className={refreshing ? "spin" : undefined} /> Refresh</button><div className="sidebar-manage"><ManageMenu /></div></div>}</>;
}

export function ManageMenu() {
  const [open, setOpen] = useState(false);
  const menuRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const close = (restoreFocus = true) => {
    setOpen(false);
    if (restoreFocus) requestAnimationFrame(() => triggerRef.current?.focus());
  };

  useEffect(() => {
    if (!open) return;
    const handlePointerDown = (event: PointerEvent) => {
      if (menuRef.current?.contains(event.target as Node)) return;
      close(false);
    };
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") { event.preventDefault(); close(); }
    };
    document.addEventListener("pointerdown", handlePointerDown);
    document.addEventListener("keydown", handleKeyDown);
    return () => { document.removeEventListener("pointerdown", handlePointerDown); document.removeEventListener("keydown", handleKeyDown); };
  }, [open]);

  return <div className="manage-menu" ref={menuRef}><button ref={triggerRef} type="button" className="button button-outline manage-menu-trigger" aria-haspopup="menu" aria-expanded={open} aria-controls="calendar-manage-menu" onClick={() => setOpen((current) => !current)}><MoreHorizontal size={17} /> Manage</button>{open && <div id="calendar-manage-menu" className="manage-menu-popover" role="menu" aria-label="Manage calendar"><NavLink to="/connections" role="menuitem" onClick={() => close()}>Connections</NavLink><NavLink to="/rules" role="menuitem" onClick={() => close()}>Sync activity</NavLink><NavLink to="/settings" role="menuitem" onClick={() => close()}>Settings</NavLink></div>}</div>;
}

function providerLabel(provider: string) { return provider === "microsoft" ? "Microsoft 365" : provider === "google" ? "Google" : provider === "apple" ? "Apple" : provider; }

export function shouldShowDetailedEventContent(start: Date | null, end: Date | null, allDay: boolean): boolean {
  return !allDay && Boolean(start && end && end.getTime() - start.getTime() >= 60 * 60 * 1000);
}

function addMonths(date: Date, amount: number) {
  return new Date(date.getFullYear(), date.getMonth() + amount, 1);
}

function MobileMonthGrid({ visibleDate, days, calendars, todayKey, onSelectDay, onSelectEvent, hidden = false }: { visibleDate: Date; days: MonthDay[]; calendars: Map<string, CalendarRecord>; todayKey: string; onSelectDay: (date: Date) => void; onSelectEvent: (event: EventRecord) => void; hidden?: boolean }) {
  return <div className="mobile-month-grid" aria-hidden={hidden || undefined} inert={hidden || undefined}>{Array.from({ length: 6 }, (_, row) => <div className="mobile-month-row" key={row}>{days.slice(row * 7, row * 7 + 7).map((day) => {
    const inMonth = day.date.getMonth() === visibleDate.getMonth();
    const visibleEvents = day.events.slice(0, MOBILE_MONTH_EVENT_LIMIT);
    const overflow = day.events.length - visibleEvents.length;
    if (!inMonth) return <div className="mobile-month-day is-outside" key={day.key} aria-hidden="true" />;
    const dateLabel = new Intl.DateTimeFormat(undefined, { dateStyle: "long" }).format(day.date);
    return <div className={`mobile-month-day ${day.key === todayKey ? "is-today" : ""}`} key={day.key} role="gridcell" aria-label={`${dateLabel}${day.events.length ? `, ${day.events.length} events` : ""}`}><button type="button" className="mobile-month-day-number" onClick={() => onSelectDay(day.date)} aria-label={`Open ${dateLabel}`}>{day.date.getDate()}</button>{visibleEvents.map((event) => <button type="button" key={`${event.calendarId}:${event.id}`} className="mobile-month-event" style={{ "--event-color": calendars.get(event.calendarId)?.color ?? "#4762ee" } as React.CSSProperties} onClick={() => onSelectEvent(event)} title={event.title || "Untitled event"}>{event.title || "Untitled event"}</button>)}{overflow > 0 && <button type="button" className="mobile-month-more" onClick={() => onSelectDay(day.date)} aria-label={`Open ${overflow} more events on ${dateLabel}`}>+{overflow}</button>}</div>;
  })}</div>)}</div>;
}

function MobileMonth({ visibleDate, events, calendars, onNavigate, onSelectDay, onSelectEvent, onCreate, onFilters }: { visibleDate: Date; events: EventRecord[]; calendars: Map<string, CalendarRecord>; onNavigate: (direction: "prev" | "next" | "today") => void; onSelectDay: (date: Date) => void; onSelectEvent: (event: EventRecord) => void; onCreate: () => void; onFilters: () => void }) {
  const monthLabel = new Intl.DateTimeFormat(undefined, { month: "long" }).format(visibleDate);
  const year = new Intl.DateTimeFormat(undefined, { year: "numeric" }).format(visibleDate);
  const todayKey = calendarDayKey(new Date());
  const months = useMemo(() => [-1, 0, 1].map((offset) => addMonths(visibleDate, offset)), [visibleDate]);
  const monthGrids = useMemo(() => months.map((month) => monthDays(month, events)), [months, events]);
  const monthSwipe = useRef<MonthSwipe | null>(null);
  const suppressMonthClick = useRef(false);
  const [swipeOffset, setSwipeOffset] = useState(0);
  const [isDragging, setIsDragging] = useState(false);
  const [pendingNavigation, setPendingNavigation] = useState<"prev" | "next" | null>(null);
  const startMonthSwipe = (event: TouchEvent<HTMLDivElement>) => {
    monthSwipe.current = null;
    if (event.touches.length !== 1) return;
    const touch = event.touches[0];
    monthSwipe.current = { identifier: touch.identifier, startX: touch.clientX, startY: touch.clientY, width: event.currentTarget.getBoundingClientRect().width };
    setIsDragging(true);
  };
  const moveMonthSwipe = (event: TouchEvent<HTMLDivElement>) => {
    const gesture = monthSwipe.current;
    if (!gesture || event.touches.length !== 1) return;
    const touch = Array.from(event.touches).find((candidate) => candidate.identifier === gesture.identifier);
    if (!touch) return;
    setSwipeOffset(Math.max(-gesture.width, Math.min(gesture.width, touch.clientX - gesture.startX)));
  };
  const completeMonthSwipe = (event: TouchEvent<HTMLDivElement>) => {
    const gesture = monthSwipe.current;
    monthSwipe.current = null;
    setIsDragging(false);
    if (!gesture || event.touches.length !== 0) { setSwipeOffset(0); return; }
    const touch = Array.from(event.changedTouches).find((candidate) => candidate.identifier === gesture.identifier);
    if (!touch) { setSwipeOffset(0); return; }
    const horizontalDistance = touch.clientX - gesture.startX;
    const verticalDistance = touch.clientY - gesture.startY;
    if (Math.abs(horizontalDistance) < 48 || Math.abs(horizontalDistance) <= Math.abs(verticalDistance)) { setSwipeOffset(0); return; }
    suppressMonthClick.current = true;
    const direction = horizontalDistance > 0 ? "prev" : "next";
    setPendingNavigation(direction);
    setSwipeOffset(direction === "prev" ? gesture.width : -gesture.width);
  };
  const cancelMonthSwipe = () => { monthSwipe.current = null; setIsDragging(false); setSwipeOffset(0); };
  const preventMonthClickAfterSwipe = (event: React.MouseEvent<HTMLDivElement>) => {
    if (!suppressMonthClick.current) return;
    suppressMonthClick.current = false;
    event.preventDefault();
    event.stopPropagation();
  };
  const finishMonthSwipe = (event: React.TransitionEvent<HTMLDivElement>) => {
    if (event.target !== event.currentTarget || event.propertyName !== "transform" || !pendingNavigation) return;
    onNavigate(pendingNavigation);
    setPendingNavigation(null);
    setIsDragging(true);
    setSwipeOffset(0);
    requestAnimationFrame(() => setIsDragging(false));
  };
  return <section className="mobile-month" aria-label={`${monthLabel} ${year}`}>
    <header className="mobile-month-header"><div className="mobile-month-navigation"><button className="button button-outline" onClick={() => onNavigate("prev")} aria-label="Previous month"><ChevronLeft size={19} /> {year}</button><button type="button" className="icon-button bordered" onClick={() => onNavigate("next")} aria-label="Next month"><ChevronRight size={19} /></button></div><div className="mobile-month-actions"><button className="icon-button bordered" onClick={onFilters} aria-label="Choose calendars"><CalendarDays size={18} /></button><button className="icon-button bordered" onClick={onCreate} aria-label="New event"><Plus size={20} /></button></div></header>
    <h1>{monthLabel}</h1><div className="mobile-month-weekdays">{["M", "T", "W", "T", "F", "S", "S"].map((day, index) => <span key={`${day}-${index}`}>{day}</span>)}</div>
    <div className="mobile-month-pager" onTouchStart={startMonthSwipe} onTouchMove={moveMonthSwipe} onTouchEnd={completeMonthSwipe} onTouchCancel={cancelMonthSwipe} onClickCapture={preventMonthClickAfterSwipe}><div className={`mobile-month-track ${isDragging ? "is-dragging" : ""}`} style={{ "--swipe-offset": `${swipeOffset}px` } as React.CSSProperties} onTransitionEnd={finishMonthSwipe}>{months.map((month, index) => <MobileMonthGrid key={`${month.getFullYear()}-${month.getMonth()}`} visibleDate={month} days={monthGrids[index]} calendars={calendars} todayKey={todayKey} onSelectDay={onSelectDay} onSelectEvent={onSelectEvent} hidden={index !== 1} />)}</div></div>
    <footer className="mobile-month-footer"><button className="button button-outline" onClick={() => onNavigate("today")}>Today</button></footer>
  </section>;
}

function CalendarEventContent({ arg }: { arg: EventContentArg }) {
  const event = arg.event.extendedProps.event as EventRecord | undefined;
  const detailed = shouldShowDetailedEventContent(arg.event.start, arg.event.end, arg.event.allDay);
  return <div className={`fc-event-inner ${event?.selfResponseStatus === "tentative" ? "invitation-maybe" : ""} ${detailed ? "is-detailed" : ""}`}><strong>{arg.timeText && <span className="fc-event-time-label">{arg.timeText}</span>}{event?.selfResponseStatus === "tentative" && "Maybe · "}{arg.event.title}</strong>{event?.location && <span className="fc-event-location">{event.location}</span>}</div>;
}

const answerLabels = { accepted: "Yes", tentative: "Maybe", declined: "No" } as const;
function InvitationControls({ event, busy, send }: {
  event: EventRecord; busy: boolean; send: (choice: InvitationChoice) => ReturnType<typeof respondToInvitation>;
}) {
  const [choice, setChoice] = useState<InvitationChoice>();
  const locked = useRef(false);
  if (!event.canRespond || !event.etag) return null;
  async function submit(input: InvitationChoice) {
    if (locked.current || busy) return;
    locked.current = true;
    try {
      const result = await send(input);
      setChoice(result.status === "prepared" ? { ...input, masterTag: result.etag } : undefined);
    } catch {
      // The page handles session expiry, feedback and refreshing the source.
      setChoice(undefined);
    } finally { locked.current = false; }
  }
  return <fieldset className="invitation" disabled={busy}>
    <legend>{busy ? "Checking invitation…" : "Going?"}</legend>
    <div>{(Object.keys(answerLabels) as Answer[]).map(response =>
      <button key={response} aria-pressed={event.selfResponseStatus === response}
        disabled={!!choice || event.selfResponseStatus === response}
        onClick={() => event.recurrence?.isRecurring ? setChoice({ response, series: false }) :
          void submit({ response, series: false })}>{answerLabels[response]}</button>)}</div>
    {choice && <>
      <p>{answerLabels[choice.response]} · {formatEventDate(event)}</p>
      {choice.masterTag ? <button onClick={() => void submit(choice)}>Confirm “{answerLabels[choice.response]}” for the entire series</button> :
        <div><button onClick={() => void submit(choice)}>Only this event</button>
          <button onClick={() => void submit({ ...choice, series: true })}>Entire series…</button></div>}
      <button onClick={() => setChoice(undefined)}>Cancel</button>
    </>}
  </fieldset>;
}

function EventDrawer({ event, controls, calendar, onClose, onEdit, onDelete }: { controls: React.ReactNode; event: EventRecord; calendar?: CalendarRecord; onClose: () => void; onEdit: () => void; onDelete: () => void }) {
  const editable = !event.readOnly && Boolean(calendar?.capability.write);
  const calendarIdentity = calendar ? `${calendar.name} (${calendar.accountLabel ?? providerLabel(calendar.provider)})` : event.calendarId;
  const videoURL = event.conference?.entry_points?.find((entry) => entry.type === "video" && isExternalURL(entry.uri))?.uri;
  return <><div className="drawer-header"><span id="event-details-title">Event details</span><button className="icon-button" onClick={onClose} aria-label="Close event details"><X size={20} /></button></div><div className="drawer-content"><div className="drawer-title-row"><h2>{event.title || "Untitled event"}</h2></div><div className="event-source"><span className="source-swatch" style={{ backgroundColor: calendar?.color }} /><span>{calendar?.name ?? event.calendarId}</span><span className="source-provider">{calendar?.accountLabel ?? providerLabel(calendar?.provider ?? event.source ?? "calendar")}</span>{event.readOnly && <span className="readonly-label">Read only</span>}</div><div className="drawer-divider" /><div className="detail-row"><Clock3 className="detail-icon" size={18} /><div><strong>{formatEventDate(event)}</strong><span>{formatEventTime(event)}</span>{event.recurrence?.isRecurring && <span>Repeats</span>}</div></div>{controls}{event.location && <div className="detail-row"><MapPin className="detail-icon" size={18} /><div><strong>Location</strong><span>{event.location}</span></div></div>}{videoURL && <div className="detail-row"><Video className="detail-icon" size={18} /><div><strong>{event.conference?.solution || "Video meeting"}</strong><a className="event-link" href={videoURL} target="_blank" rel="noreferrer">Join video meeting</a></div></div>}{event.description && <div className="detail-row"><AlignLeft className="detail-icon" size={18} /><div><strong>Description</strong>{event.descriptionFormat === "html" ? <HtmlDescription html={event.description} /> : <span className="description-text">{event.description}</span>}</div></div>}{event.htmlLink && isExternalURL(event.htmlLink) && <div className="drawer-meta"><a className="event-link" href={event.htmlLink} target="_blank" rel="noreferrer">Open in calendar</a></div>}<div className="drawer-meta"><span>Calendar</span><strong title={calendarIdentity}>{calendarIdentity}</strong></div></div><div className="drawer-actions"><button className="button button-outline" disabled={!editable} onClick={onEdit}>Edit</button><button className="button button-danger" disabled={!editable || !calendar?.capability.delete} onClick={onDelete}>Delete</button></div></>;
}

function isExternalURL(value: string): boolean {
  try { return ["http:", "https:"].includes(new URL(value).protocol); } catch { return false; }
}

function Dialog({ children, onClose, labelledBy, role = "dialog", className = "" }: { children: ReactNode; onClose: () => void; labelledBy: string; role?: "dialog" | "alertdialog"; className?: string }) {
  const dialogRef = useRef<HTMLElement>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;

  useEffect(() => {
    previousFocusRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const dialog = dialogRef.current;
    if (!dialog) return;
    const dialogElement: HTMLElement = dialog;
    const focusable = () => Array.from(dialogElement.querySelectorAll<HTMLElement>("button, [href], input, select, textarea, [tabindex]:not([tabindex='-1'])")).filter((element) => !element.hasAttribute("disabled") && element.getAttribute("aria-hidden") !== "true");
    const first = focusable()[0];
    (first ?? dialogElement).focus();
    function handleKeyDown(event: KeyboardEvent) {
      if (event.key === "Escape") {
        event.preventDefault();
        onCloseRef.current();
        return;
      }
      if (event.key !== "Tab") return;
      const elements = focusable();
      if (!elements.length) {
        event.preventDefault();
        dialogElement.focus();
        return;
      }
      const current = document.activeElement;
      const firstElement = elements[0];
      const lastElement = elements[elements.length - 1];
      if (event.shiftKey && current === firstElement) {
        event.preventDefault();
        lastElement.focus();
      } else if (!event.shiftKey && current === lastElement) {
        event.preventDefault();
        firstElement.focus();
      }
    }
    dialogElement.addEventListener("keydown", handleKeyDown);
    return () => {
      dialogElement.removeEventListener("keydown", handleKeyDown);
      if (previousFocusRef.current?.isConnected) previousFocusRef.current.focus();
    };
  }, []);

  return <div className="modal-backdrop" role="presentation"><section ref={dialogRef} className={`modal ${className}`} role={role} aria-modal="true" aria-labelledby={labelledBy} tabIndex={-1}>{children}</section></div>;
}

function EventModal({ mode, event, preset, calendars, onClose, onSave, busy }: { mode: "create" | "edit"; event?: EventRecord; preset?: Partial<EventDraft>; calendars: CalendarRecord[]; onClose: () => void; onSave: (draft: EventDraft, calendarId: string) => void; busy: boolean }) {
  const initial = { ...toEventDraft(event), ...preset };
  const [draft, setDraft] = useState<EventDraft>(initial);
  const writableCalendars = calendars.filter((calendar) => (event ? calendar.capability.write : calendar.capability.create) && !calendar.readOnly);
  const [selectedCalendarId, setCalendarId] = useState(event?.calendarId ?? writableCalendars[0]?.id ?? "");
  const calendarId = mode === "edit" || writableCalendars.some((calendar) => calendar.id === selectedCalendarId) ? selectedCalendarId : "";
  function update<K extends keyof EventDraft>(key: K, value: EventDraft[K]) { setDraft((current) => ({ ...current, [key]: value })); }
  function changeAllDay(allDay: boolean) { setDraft((current) => toggleAllDayDraft(current, allDay)); }
  const valid = draft.title.trim().length > 0 && draft.start && draft.end && new Date(draft.end).getTime() > new Date(draft.start).getTime();
  return <Dialog onClose={onClose} labelledBy="event-modal-title" className="event-modal"><div className="modal-header"><h2 id="event-modal-title">{mode === "create" ? "New event" : "Edit event"}</h2><button className="icon-button" onClick={onClose} aria-label="Close dialog"><X size={20} /></button></div><form onSubmit={(e) => { e.preventDefault(); if (valid && calendarId) onSave(draft, calendarId); }}><label className="field"><span>Title</span><input value={draft.title} onChange={(e) => update("title", e.target.value)} placeholder="Add a title" /></label><label className="field"><span>Calendar</span><select value={calendarId} onChange={(e) => setCalendarId(e.target.value)} disabled={mode === "edit"}>{!calendarId && <option value="" disabled>{writableCalendars.length ? "Choose a calendar" : "No writable calendars"}</option>}{writableCalendars.map((calendar) => <option key={calendar.id} value={calendar.id}>{calendar.name} ({providerLabel(calendar.provider)})</option>)}</select></label><label className="toggle-field"><span>All day</span><input type="checkbox" checked={draft.allDay} onChange={(e) => changeAllDay(e.target.checked)} /><span className="toggle" /></label><div className="field-row"><label className="field"><span>Starts</span><input type={draft.allDay ? "date" : "datetime-local"} value={draft.start} onChange={(e) => update("start", e.target.value)} /></label><label className="field"><span>Ends</span><input type={draft.allDay ? "date" : "datetime-local"} value={draft.end} onChange={(e) => update("end", e.target.value)} /></label></div><label className="field"><span>Location <em>Optional</em></span><input value={draft.location} onChange={(e) => update("location", e.target.value)} placeholder="Add a location" /></label><label className="field"><span>Description <em>Optional</em></span><textarea value={draft.description} onChange={(e) => update("description", e.target.value)} placeholder="Add a description" rows={4} /></label><div className="modal-actions"><button type="button" className="button button-secondary" onClick={onClose}>Cancel</button><button type="submit" className="button button-primary" disabled={!valid || !calendarId || busy}>{busy ? "Saving…" : mode === "create" ? "Create event" : "Save changes"}</button></div></form></Dialog>;
}

function ScopeDialog({ event, action, scopes: supportedScopes, onCancel, onConfirm }: { event: EventRecord; action: "reschedule" | "edit" | "delete"; scopes?: Array<"single" | "following" | "series">; onCancel: () => void; onConfirm: (scope: "single" | "following" | "series") => void }) {
  const scopes = supportedScopes?.length ? supportedScopes : event.recurrence?.scopes ?? ["single", "following", "series"];
  const labels = { single: "This event", following: "This and following", series: "Entire series" };
  return <Dialog onClose={onCancel} labelledBy="scope-title" className="scope-modal"><div className="modal-header"><h2 id="scope-title">Choose what to {action === "delete" ? "delete" : "change"}</h2><button className="icon-button" onClick={onCancel} aria-label="Close dialog"><X size={20} /></button></div><p className="modal-intro">“{event.title}” repeats. Select the occurrences this action should apply to.</p><div className="scope-options">{scopes.map((scope) => <button key={scope} className="scope-option" onClick={() => onConfirm(scope)}><span>{labels[scope]}</span><ChevronRight size={17} /></button>)}</div><button className="button button-secondary full-width" onClick={onCancel}>Cancel</button></Dialog>;
}

function ConfirmDialog({ event, busy, onCancel, onConfirm }: { event: EventRecord; busy: boolean; onCancel: () => void; onConfirm: () => void }) {
  return <Dialog onClose={onCancel} labelledBy="delete-title" role="alertdialog" className="scope-modal"><div className="modal-header"><h2 id="delete-title">Delete event?</h2><button className="icon-button" onClick={onCancel} aria-label="Close dialog"><X size={20} /></button></div><p className="modal-intro">This will permanently remove “{event.title}” from {event.calendarId}. This action cannot be undone.</p><div className="modal-actions"><button className="button button-secondary" onClick={onCancel}>Cancel</button><button className="button button-danger" onClick={onConfirm} disabled={busy}>{busy ? "Deleting…" : "Delete event"}</button></div></Dialog>;
}
