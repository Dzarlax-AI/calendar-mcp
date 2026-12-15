import type { Bootstrap, CalendarRecord, EventCreateRequest, EventListResponse, EventRecord, EventSourceStatus, EventTime, EventUpdateRequest, RawCalendarCapabilities, RunRecord, SyncArtifact, SyncDiagnosticCalendar, SyncDiagnostics, SyncProviderCorrection, SyncRule } from "./types";
import type { SyncPreview } from "./types";

const API_ROOT = "/api/ui";
const MAX_BROWSER_WARNINGS = 3;

export class APIError extends Error {
  readonly status: number;
  readonly code?: string;

  constructor(message: string, status: number, code?: string) {
    super(message);
    this.name = "APIError";
    this.status = status;
    this.code = code;
  }
}

export type CalendarRefreshResult = {
  queued: string[];
  sessionExpired: string[];
  rejected: string[];
  unknown: string[];
};

let appNavigationStarted = false;

export function isSessionExpiredError(error: unknown): error is APIError {
  return error instanceof APIError && error.code === "session_expired";
}

export function navigateToApp(navigate: (url: string) => void = (url) => window.location.assign(url)): boolean {
  if (appNavigationStarted) return false;
  appNavigationStarted = true;
  navigate("/app");
  return true;
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers);
  headers.set("Accept", "application/json");
  if (init.body && !headers.has("Content-Type")) headers.set("Content-Type", "application/json");
  const response = await fetch(`${API_ROOT}${path}`, { ...init, headers, credentials: "same-origin", redirect: "manual" });
  if (response.type === "opaqueredirect") {
    throw new APIError("Your session expired. Sign in again.", 401, "session_expired");
  }
  const raw = await response.text();
  let payload: unknown;
  try {
    payload = raw ? JSON.parse(raw) : undefined;
  } catch {
    payload = undefined;
  }
  if (!response.ok) {
    const body = payload as { message?: string; error?: string | { message?: string; code?: string }; code?: string } | undefined;
    const nested = typeof body?.error === "object" ? body.error : undefined;
    const message = body?.message ?? nested?.message ?? (typeof body?.error === "string" ? body.error : undefined) ?? `Request failed (${response.status})`;
    throw new APIError(message, response.status, body?.code ?? nested?.code);
  }
  return payload as T;
}

export function getBootstrap(): Promise<Bootstrap> {
  return request<RawBootstrap>("/bootstrap").then(normalizeBootstrap);
}

export function getSyncRunPreview(id: string): Promise<SyncPreview> {
  return request<SyncPreview>(`/runs/${encodeURIComponent(id)}/preview`);
}

type RawSyncDiagnosticItem = { calendar_id: string; object_id: string; etag?: string; error_code?: string; calendar_name?: string; provider?: string; sync_status?: string; last_error_code?: string; first_seen_at?: string; last_seen_at?: string; next_repair_at?: string; repair_attempts?: number; last_success_at?: string | null; artifact?: { etag?: string } | null };

export async function getSyncDiagnostics(): Promise<SyncDiagnostics> {
  const items: RawSyncDiagnosticItem[] = [];
  const pageSize = 100;
  for (let offset = 0; ; offset += pageSize) {
    const page = await request<{ items?: RawSyncDiagnosticItem[] }>(`/diagnostics/quarantine?limit=${pageSize}&offset=${offset}`);
    const pageItems = page.items ?? [];
    items.push(...pageItems);
    if (pageItems.length < pageSize) break;
  }
  const grouped = new Map<string, SyncDiagnosticCalendar>();
  for (const item of items) {
      const calendar = grouped.get(item.calendar_id) ?? { calendar_id: item.calendar_id, display_name: item.calendar_name ?? item.calendar_id, provider: item.provider ?? "", status: item.sync_status ?? "degraded", active_quarantine_count: 0, last_success_at: item.last_success_at, last_error: item.last_error_code, next_repair_at: item.next_repair_at, objects: [] };
      calendar.active_quarantine_count += 1;
      if (earlierTimestamp(item.next_repair_at, calendar.next_repair_at)) calendar.next_repair_at = item.next_repair_at;
      calendar.objects.push({ object_id: item.object_id, etag: item.etag, error_code: item.error_code, first_seen_at: item.first_seen_at, last_seen_at: item.last_seen_at, next_repair_at: item.next_repair_at, repair_attempts: item.repair_attempts, artifact_available: Boolean(item.artifact) });
      grouped.set(item.calendar_id, calendar);
  }
  const calendars = [...grouped.values()];
  const corrections = await request<{ items?: SyncProviderCorrection[] }>("/diagnostics/corrections");
  return { summary: { degraded_calendars: calendars.length, active_objects: items.length, artifacts_available: calendars.reduce((count, calendar) => count + calendar.objects.filter((object) => object.artifact_available).length, 0) }, calendars, recent_provider_corrections: corrections.items ?? [] };
}

function earlierTimestamp(candidate?: string, current?: string | null): boolean {
  if (!candidate) return false;
  if (!current) return true;
  const candidateTime = Date.parse(candidate);
  const currentTime = Date.parse(current);
  return Number.isFinite(candidateTime) && (!Number.isFinite(currentTime) || candidateTime < currentTime);
}

export function getSyncArtifact(csrfToken: string, calendarId: string, objectId: string): Promise<SyncArtifact> {
  return request<SyncArtifact>("/sync-artifact", { method: "POST", headers: csrfHeaders(csrfToken), body: JSON.stringify({ calendar_id: calendarId, object_id: objectId }) });
}

export function scheduleSyncRepair(csrfToken: string, calendarId: string, objectId: string, expectedETag: string): Promise<{ status: "scheduled" | "already_queued" }> {
  return request<{ status: "scheduled" | "already_queued" }>("/diagnostics/quarantine/repair", { method: "POST", headers: csrfHeaders(csrfToken), body: JSON.stringify({ calendar_id: calendarId, object_id: objectId, expected_etag: expectedETag }) });
}

export function getEvents(start: string, end: string, calendarIds: string[]): Promise<EventListResponse> {
  const params = new URLSearchParams({ start, end });
  calendarIds.forEach((id) => params.append("calendar_id", id));
  return request<RawEventListResponse>(`/events?${params.toString()}`).then(normalizeEventList);
}

export function refreshCalendar(csrfToken: string, calendarId: string): Promise<void> {
  return request<void>(`/calendars/${encodeURIComponent(calendarId)}/refresh`, {
    method: "POST",
    headers: csrfHeaders(csrfToken),
  });
}

export async function refreshCalendars(csrfToken: string, calendarIds: string[]): Promise<CalendarRefreshResult> {
  const outcomes = await Promise.all(calendarIds.map(async (calendarId) => {
    try {
      await refreshCalendar(csrfToken, calendarId);
      return { calendarId, outcome: "queued" as const };
    } catch (error) {
      if (error instanceof APIError && error.code === "session_expired") return { calendarId, outcome: "session_expired" as const };
      if (error instanceof APIError) return { calendarId, outcome: "rejected" as const };
      return { calendarId, outcome: "unknown" as const };
    }
  }));
  return {
    queued: outcomes.filter((item) => item.outcome === "queued").map((item) => item.calendarId),
    sessionExpired: outcomes.filter((item) => item.outcome === "session_expired").map((item) => item.calendarId),
    rejected: outcomes.filter((item) => item.outcome === "rejected").map((item) => item.calendarId),
    unknown: outcomes.filter((item) => item.outcome === "unknown").map((item) => item.calendarId),
  };
}

export function getEvent(calendarId: string, eventId: string): Promise<EventRecord> {
  const params = new URLSearchParams({ calendar_id: calendarId, event_id: eventId });
  return request<RawEvent>(`/event?${params.toString()}`).then(normalizeEvent);
}

export type NativeDevice = { id: string; name: string; created_ms: number };

export function listDevices() {
  return request<{ devices: NativeDevice[]; server: string }>("/devices", { cache: "no-store" });
}

export function addDevice(csrf: string, name: string) {
  return request<{ device: NativeDevice; token: string }>("/devices", {
    method: "POST", headers: csrfHeaders(csrf), body: JSON.stringify({ name }), cache: "no-store"
  });
}

export function revokeDevice(csrf: string, id: string) {
  return request<void>("/devices/" + encodeURIComponent(id), { method: "DELETE", headers: csrfHeaders(csrf) });
}

function csrfHeaders(csrfToken: string): HeadersInit {
  return { "X-CSRF-Token": csrfToken };
}

export function setCalendarVisibility(csrfToken: string, id: string, hidden: boolean) {
  return request<void>("/calendars/visibility", {
    method: "PUT", headers: csrfHeaders(csrfToken),
    body: JSON.stringify({ calendar_id: id, hidden_by_default: hidden }),
  });
}

export function createEvent(csrfToken: string, payload: EventCreateRequest): Promise<EventRecord> {
  return request<RawEvent>("/events", { method: "POST", headers: csrfHeaders(csrfToken), body: JSON.stringify(payload) }).then(normalizeEvent);
}

export type Answer = "accepted" | "tentative" | "declined";
export type InvitationChoice = { response: Answer; series: boolean; masterTag?: string };

export async function respondToInvitation(csrf: string, event: EventRecord, choice: InvitationChoice) {
  if (!event.canRespond || !event.etag || (choice.series && !event.recurrence?.masterId)) {
    throw new Error("Invitation unavailable");
  }
  const prepare = choice.series && !choice.masterTag;
  const result = await request<{ status: string; etag?: string; response?: string; sync_warning?: boolean }>("/events/respond", {
    method: "POST", headers: csrfHeaders(csrf),
    body: JSON.stringify({
      calendar_id: event.calendarId, event_id: event.id, response: choice.response,
      scope: choice.series ? "series" : "instance", prepare,
      series_id: choice.series ? event.recurrence?.masterId : undefined,
      expected_etag: choice.masterTag ?? event.etag,
    }),
  });
  if (prepare ? result.status !== "prepared" || !result.etag :
      result.status !== "completed" || result.response !== choice.response) {
    throw new Error("Check the invitation before trying again");
  }
  return result;
}

export function updateEvent(csrfToken: string, calendarId: string, eventId: string, payload: EventUpdateRequest): Promise<EventRecord> {
  const params = new URLSearchParams({ calendar_id: calendarId, event_id: eventId });
  return request<RawOperationResult>(`/event?${params.toString()}`, {
    method: "PATCH",
    headers: csrfHeaders(csrfToken),
    body: JSON.stringify(payload),
  }).then((result) => {
    const event = normalizeEvent(result.event ?? result.related_events?.[0] ?? result);
    event.warnings = safeWarnings(result.warnings);
    return event;
  });
}

export function deleteEvent(csrfToken: string, calendarId: string, eventId: string, payload: Pick<EventUpdateRequest, "scope" | "expected_etag" | "effective_from"> = {}): Promise<{ warnings?: string[] }> {
  const params = new URLSearchParams({ calendar_id: calendarId, event_id: eventId });
  return request<{ warnings?: unknown }>(`/event?${params.toString()}`, {
    method: "DELETE",
    headers: csrfHeaders(csrfToken),
    body: JSON.stringify(payload),
  }).then((result) => ({ warnings: safeWarnings(result.warnings) }));
}

type RawCalendar = { id: string; name: string; provider?: string; connection_name?: string; time_zone?: string; timezone?: string; can_read?: boolean; can_write?: boolean; supports_recurrence?: boolean; enabled?: boolean; hidden_by_default?: boolean; color?: string };
type RawBootstrap = Omit<Bootstrap, "calendars" | "connections" | "settings" | "rules" | "runs"> & { calendars: RawCalendar[]; capabilities?: Record<string, RawCalendarCapabilities>; connections: Array<{ id: string; provider: string; display_name?: string; label?: string; status: string; connect_url?: string; can_reconnect?: boolean; email?: string }>; rules: RawRule[]; runs: RawRun[]; settings: Bootstrap["settings"] & { mcp_endpoint?: string; legacy_api_key_configured?: boolean; hide_declined_events?: boolean } };
type RawRule = { id: string; source_calendar_id?: string; target_calendar_id?: string; state?: string; control_status?: string; sync_mode?: string; notification_policy?: string; next_run_at?: string; created_at?: string; updated_at?: string };
type RawRun = { id: string; rule_id?: string; job_id?: string; stop_requested?: boolean; trigger?: string; outcome?: string; started_at?: string; finished_at?: string; error_summary?: string; error_code?: string; created_count?: number; updated_count?: number; deleted_count?: number };
type RawEvent = Omit<EventRecord, "start" | "end" | "recurrence" | "calendarId" | "timezone" | "source" | "descriptionFormat" | "htmlLink"> & { calendar_id: string; provider?: string; can_respond?: boolean; self_response_status?: unknown; description_format?: string; html_link?: string; start: EventTime; end: EventTime; original_start?: EventTime; recurring_event_id?: string; instance_kind?: string; recurrence?: string[]; read_only?: boolean; warnings?: unknown };
type RawEventListResponse = { items: RawEvent[]; sources?: RawEventSourceStatus[]; complete: boolean };
type RawEventSourceStatus = { revision?: unknown; valid_until?: unknown; provider?: string; calendar_id?: string; complete: boolean; error?: unknown; status?: string; last_success_at?: string | null; next_sync_at?: unknown; stale?: boolean; error_code?: unknown };
type RawOperationResult = RawEvent & { event?: RawEvent; related_events?: RawEvent[]; warnings?: unknown };

const colors = ["#4762ee", "#2d9b5c", "#f39a2f", "#8959d9", "#d64367", "#2b9bb1"];
function normalizeBootstrap(raw: RawBootstrap): Bootstrap {
  return {
    ...raw,
    calendars: raw.calendars.map((calendar, index): CalendarRecord => {
      const capability = raw.capabilities?.[calendar.id];
      const scopes = capability?.mutation_scopes?.length ? capability.mutation_scopes : calendar.supports_recurrence ? ["single", "following", "series"] as const : ["single"] as const;
      return ({
      id: calendar.id,
      name: calendar.name,
      provider: calendar.provider ?? "calendar",
      accountLabel: calendar.connection_name,
      timezone: calendar.time_zone ?? calendar.timezone,
      color: calendar.color ?? colors[index % colors.length],
      hiddenByDefault: calendar.hidden_by_default,
      enabled: calendar.enabled !== false,
      providerAccess: { read: calendar.can_read ?? null, write: calendar.can_write ?? null },
      readOnly: calendar.enabled === false || (capability?.read_only ?? !calendar.can_write),
      capability: { read: calendar.enabled !== false && (capability?.operations?.list ?? calendar.can_read !== false), create: calendar.enabled !== false && (capability?.operations?.create ?? calendar.can_write === true), write: calendar.enabled !== false && (capability?.operations?.update ?? calendar.can_write === true), delete: calendar.enabled !== false && (capability?.operations?.delete ?? calendar.can_write === true), recurring: calendar.supports_recurrence === true, recurrenceScopes: [...scopes] },
    }); }),
    connections: raw.connections.map((connection) => ({ id: connection.id, provider: connection.provider, label: connection.display_name ?? connection.label ?? connection.provider, email: connection.email, status: connection.status, connectURL: connection.connect_url, canReconnect: connection.can_reconnect })),
    rules: raw.rules.map((rule): SyncRule => ({ id: rule.id, sourceCalendarId: rule.source_calendar_id, targetCalendarId: rule.target_calendar_id, state: rule.state, controlStatus: rule.control_status, syncMode: rule.sync_mode, enabled: rule.state === "enabled", lastRun: rule.next_run_at })),
    runs: raw.runs.map((run): RunRecord => ({ id: run.id, ruleId: run.rule_id, jobId: run.job_id, stopRequested: run.stop_requested, trigger: run.trigger, outcome: run.outcome, status: run.outcome ?? "unknown", startedAt: run.started_at, finishedAt: run.finished_at, message: run.error_summary, errorCode: run.error_code, createdCount: run.created_count, updatedCount: run.updated_count, deletedCount: run.deleted_count })),
    settings: { ...raw.settings, publicURL: raw.settings.mcp_endpoint, mcpEndpoint: raw.settings.mcp_endpoint, legacyApiKeyConfigured: raw.settings.legacy_api_key_configured, hideDeclinedEvents: raw.settings.hide_declined_events === true },
  };
}

function eventTimeValue(time: EventTime): { value: string; allDay: boolean; timezone?: string } {
  return time.date ? { value: time.date, allDay: true } : { value: time.date_time ?? "", allDay: false, timezone: time.time_zone };
}
function normalizeEvent(raw: RawEvent | RawOperationResult): EventRecord {
  const start = eventTimeValue(raw.start);
  const end = eventTimeValue(raw.end);
  const descriptionFormat = raw.description_format === "html" || (raw.description_format === undefined && raw.provider === "google") ? "html" : "text";
  const selfResponseStatus = raw.self_response_status === "accepted" || raw.self_response_status === "declined" || raw.self_response_status === "tentative" || raw.self_response_status === "needsAction" ? raw.self_response_status : undefined;
  return { canRespond: raw.can_respond === true, selfResponseStatus, status: raw.status, transparency: raw.transparency, id: raw.id, calendarId: raw.calendar_id, title: raw.title ?? "", description: raw.description, descriptionFormat, location: raw.location, start: start.value, end: end.value, allDay: start.allDay, timezone: start.timezone, etag: raw.etag, htmlLink: raw.html_link, conference: raw.conference, readOnly: raw.read_only, source: raw.provider, originalStart: raw.original_start, warnings: safeWarnings(raw.warnings), recurrence: { isRecurring: Boolean(raw.recurring_event_id || (raw.recurrence?.length ?? 0) > 0), masterId: raw.recurring_event_id, occurrenceStart: raw.original_start?.date_time ?? raw.original_start?.date, scopes: raw.recurring_event_id ? ["single", "following", "series"] : undefined } };
}

function safeWarnings(value: unknown): string[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const warnings = value.filter((item): item is string => typeof item === "string" && item.length > 0 && item.length <= 200).slice(0, MAX_BROWSER_WARNINGS);
  return warnings.length ? warnings : undefined;
}
function normalizeEventList(raw: RawEventListResponse): EventListResponse {
  return { items: raw.items.map(normalizeEvent), complete: raw.complete, sources: raw.sources?.map(normalizeSourceStatus) };
}

const SAFE_ERROR_CODES = new Set(["invalid_argument", "invalid_recurrence", "unsupported_capability", "not_found", "permission_denied", "conflict", "rate_limited", "provider_unavailable", "partial_failure"]);
const SAFE_STATUS = new Set(["pending", "syncing", "ready", "failed", "parked", "degraded", "unavailable", "disabled"]);

function safeErrorCode(value: unknown): string | null {
  if (typeof value !== "string") return null;
  const code = value.trim();
  return /^[a-z][a-z0-9_]{0,63}$/.test(code) ? code : null;
}

function safeTimestamp(value: unknown): string | null {
  if (typeof value !== "string") return null;
  const timestamp = new Date(value).getTime();
  return Number.isNaN(timestamp) ? null : value;
}

function sourceErrorMessage(code: string | null): string | undefined {
  if (!code) return undefined;
  switch (code) {
    case "permission_denied": return "Calendar access was denied";
    case "rate_limited": return "Calendar provider is rate limited";
    case "not_found": return "Calendar was not found";
    case "unsupported_capability": return "This calendar operation is not supported";
    case "invalid_argument":
    case "invalid_recurrence": return "Calendar request is invalid";
    case "conflict": return "The calendar changed elsewhere";
    case "partial_failure": return "Some calendar sources could not be loaded";
    case "provider_unavailable": return "Calendar provider is temporarily unavailable";
    default: return SAFE_ERROR_CODES.has(code) ? "Calendar provider could not be reached" : "Calendar provider is temporarily unavailable";
  }
}

function normalizeSourceStatus(source: RawEventSourceStatus): EventSourceStatus {
  const errorCode = safeErrorCode(source.error_code);
  const status = typeof source.status === "string" && SAFE_STATUS.has(source.status) ? source.status : source.complete && !source.error ? "ready" : "failed";
  return {
    provider: source.provider ?? "calendar",
    calendar_id: source.calendar_id ?? source.provider ?? "calendar",
    complete: source.complete,
    status,
    last_success_at: source.last_success_at ?? null,
    next_sync_at: safeTimestamp(source.next_sync_at),
    ...(typeof source.revision === "string" && /^[0-9a-f]{64}$/.test(source.revision)
      ? { revision: source.revision, valid_until: safeTimestamp(source.valid_until) } : {}),
    stale: source.stale === true,
    error_code: errorCode,
    ...(source.error || errorCode ? { error: sourceErrorMessage(errorCode) ?? "Calendar provider is temporarily unavailable" } : {}),
  };
}
