import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { CheckCircle2, ChevronRight, CircleAlert, ExternalLink, KeyRound, Link2, ListChecks, PlayCircle, Plus, RefreshCw, Settings2, ShieldCheck } from "lucide-react";
import { useBootstrapData } from "../../app/App";
import { Devices } from "./Devices";
import { getSyncRunPreview, setCalendarVisibility, isSessionExpiredError, navigateToApp } from "../../lib/api";
import { EmptyState } from "../../components/AsyncState";
import type { Bootstrap, CalendarRecord, SyncPreview } from "../../lib/types";

export type ControlPlaneSection = "connections" | "rules" | "rule-new" | "settings";

const flashMessages: Record<string, string> = {
  display_settings_saved: "Calendar display setting saved.",
  display_settings_failed: "Calendar display setting could not be saved.",
  connected: "Connection verified and calendars discovered.",
  calendar_selection_saved: "Calendar selection saved.",
  calendar_selection_failed: "Calendar selection could not be saved.",
  connection_deleted: "Connection deleted.",
  connection_in_use: "This connection is used by a sync rule and cannot be deleted.",
  connection_delete_failed: "The connection could not be deleted.",
  connection_failed: "The connection could not be saved.",
  rule_created: "Rule saved paused and a dry run was queued.",
  rule_enabled: "Rule enabled.",
  pause_requested: "Pause requested. An already sent request may still finish; check the rule status.",
  stop_requested: "Stop requested. An already sent request may still finish.",
  rule_removed: "Rule removed from active rules. Copied events and history were retained.",
  control_conflict: "This action is unavailable. Check for active or unresolved work and refresh the page.",
  run_queued: "Run queued.",
  dry_run_required: "A successful dry run is required before enablement.",
  cache_not_ready: "The source cache is not ready, or the destination conflicts with another rule. Wait for the source calendar to sync and check the destination calendar.",
  preview_stale: "The source calendar changed or the dry run expired since it ran. Run a new dry run, review it, then enable.",
  oauth_start_failed: "Authorization could not be started. Try again.",
  oauth_rejected: "The provider rejected the authorization request.",
  oauth_failed: "Authorization could not be completed. Start the connection again.",
  verification_failed: "Credentials were accepted but calendar access could not be verified.",
  invalid_rule: "The sync rule settings are invalid.",
  queue_failed: "The rule was saved, but its dry run could not be queued.",
};

const successStatuses = new Set(["display_settings_saved", "calendar_selection_saved", "connected", "connection_deleted", "rule_created", "rule_enabled", "run_queued", "pause_requested", "stop_requested", "rule_removed"]);

export default function ControlPlanePage({ section }: { section: ControlPlaneSection }) {
  const bootstrap = useBootstrapData();
  const [searchParams] = useSearchParams();
  const status = searchParams.get("status") ?? "";
  const flash = flashMessages[status];
  const titles: Record<ControlPlaneSection, string> = { connections: "Connections", rules: "Sync activity", "rule-new": "New sync rule", settings: "Settings" };
  return <main className="control-plane-page"><div className="page-heading"><div><h1>{titles[section]}</h1><p>{section === "connections" ? "Manage the calendars that feed your unified view." : section === "rules" || section === "rule-new" ? "Control one-way sync rules and review their recent activity." : "Review the browser connection and MCP endpoint settings."}</p></div>{section === "rules" && <Link className="button button-primary" to="/rules/new"><Plus size={17} /> New rule</Link>}</div>{flash && <div className={`flash-message ${successStatuses.has(status) ? "success" : "error"}`} role={successStatuses.has(status) ? "status" : "alert"}>{successStatuses.has(status) ? <CheckCircle2 size={17} aria-hidden="true" /> : <CircleAlert size={17} aria-hidden="true" />}<span>{flash}</span></div>}{section === "connections" && <Connections calendars={bootstrap.calendars} csrfToken={bootstrap.csrf_token} />}{section === "rules" && <div className="sync-activity-stack"><Rules calendars={bootstrap.calendars} csrfToken={bootstrap.csrf_token} /><Runs /></div>}{section === "rule-new" && <RuleForm calendars={bootstrap.calendars} csrfToken={bootstrap.csrf_token} />}{section === "settings" && <Settings csrfToken={bootstrap.csrf_token} />}</main>;
}

function providerAccessLabel(calendar: CalendarRecord): string {
  const access = calendar.providerAccess;
  if (!access || access.read === null) return "Last reported access unknown";
  if (!access.read) return "Last reported: no access";
  if (access.write === null) return "Last reported: read access";
  return access.write ? "Last reported: read & write" : "Last reported: read only";
}

function Connections({ calendars, csrfToken }: { calendars: CalendarRecord[]; csrfToken: string }) {
  const { connections } = useBootstrapData();
  const [appleOpen, setAppleOpen] = useState(false);
  return <div className="control-grid"><section className="surface-panel connection-actions"><div className="panel-heading"><div><h2>Add a connection</h2><p>OAuth starts in a top-level navigation so provider authentication can complete safely.</p></div><Link className="text-link" to="/app">Back to calendar <ChevronRight size={15} /></Link></div><div className="provider-actions"><OAuthStartForm action="/oauth/google/start" csrfToken={csrfToken}><button className="provider-action" type="submit"><span className="provider-logo google">G</span><span><strong>Google Calendar</strong><small>Connect or authorize a Google account</small></span><ExternalLink size={16} /></button></OAuthStartForm><OAuthStartForm action="/oauth/microsoft/start" csrfToken={csrfToken}><button className="provider-action" type="submit"><span className="provider-logo microsoft">M</span><span><strong>Microsoft 365</strong><small>Connect or authorize a Microsoft account</small></span><ExternalLink size={16} /></button></OAuthStartForm><button className="provider-action" onClick={() => setAppleOpen((open) => !open)}><span className="provider-logo apple">A</span><span><strong>Apple Calendar</strong><small>Use an app-specific password</small></span><ChevronRight size={16} /></button></div>{appleOpen && <AppleForm csrfToken={csrfToken} />}</section><section className="surface-panel"><div className="panel-heading"><div><h2>Connected accounts</h2><p>{connections.length} account{connections.length === 1 ? "" : "s"} connected</p></div><RefreshCw size={17} className="panel-icon" /></div>{connections.length === 0 ? <EmptyState title="No connections yet" message="Connect Google, Microsoft 365, or Apple to populate your calendar." /> : <div className="connection-list">{connections.map((connection) => <div className="connection-row" key={connection.id}><span className={`provider-logo ${connection.provider}`}>{connection.provider === "google" ? "G" : connection.provider === "microsoft" ? "M" : "A"}</span><div className="connection-copy"><strong>{connection.label}</strong><span>{connection.email ?? providerLabel(connection.provider)}</span></div><span className={`connection-status ${connection.status}`}>{connection.status === "connected" ? <CheckCircle2 size={14} /> : <CircleAlert size={14} />}{connection.status.replaceAll("_", " ")}</span><div className="row-actions">{connection.provider === "apple" ? <details><summary className="button button-outline">Reconnect</summary><AppleForm csrfToken={csrfToken} connectionId={connection.id} /></details> : <OAuthStartForm action={`/connections/${encodeURIComponent(connection.id)}/oauth/${connection.provider}/start`} csrfToken={csrfToken}><button className="icon-button" type="submit" aria-label={`Reconnect ${connection.label}`}><RefreshCw size={16} /></button></OAuthStartForm>}<form action={`/connections/${encodeURIComponent(connection.id)}/delete`} method="post" onSubmit={(event) => { if (!window.confirm(`Delete ${connection.label}?`)) event.preventDefault(); }}><input type="hidden" name="csrf_token" value={csrfToken} /><button className="button button-danger" type="submit">Delete</button></form></div></div>)}</div>}</section><section className="surface-panel calendar-inventory"><div className="panel-heading"><div><h2>Available calendars</h2><p>Read and write capabilities are reported by the provider.</p></div><Link2 size={17} className="panel-icon" /></div>{calendars.length === 0 ? <EmptyState title="No calendars discovered" message="Connect an account and refresh to discover its calendars." /> : <div className="inventory-list">{calendars.map((calendar) => <div className="inventory-row" key={calendar.id}><span className="source-swatch" style={{ backgroundColor: calendar.color }} /><div><strong>{calendar.name}</strong><span>{calendar.accountLabel ?? providerLabel(calendar.provider)}</span></div><span className="capability-label">{calendar.enabled === false ? `Disabled · ${providerAccessLabel(calendar)}` : calendar.capability.read ? (calendar.capability.write ? "Read & write" : "Read only") : "No access"}</span><form action={`/connections/calendars/${encodeURIComponent(calendar.id)}/selection`} method="post"><input type="hidden" name="csrf_token" value={csrfToken} /><input type="hidden" name="enabled" value={calendar.enabled === false ? "true" : "false"} /><button className="button button-outline" type="submit" aria-label={`${calendar.enabled === false ? "Enable" : "Disable"} ${calendar.name}`}>{calendar.enabled === false ? "Enable" : "Disable"}</button></form></div>)}</div>}</section></div>;
}

// OAuth starts are CSRF-protected POSTs; display: contents keeps the button
// in the surrounding grid or row layout.
function OAuthStartForm({ action, csrfToken, children }: { action: string; csrfToken: string; children: ReactNode }) { return <form action={action} method="post" style={{ display: "contents" }}><input type="hidden" name="csrf_token" value={csrfToken} /><input type="hidden" name="return" value="/connections" />{children}</form>; }

function AppleForm({ csrfToken, connectionId }: { csrfToken: string; connectionId?: string }) { return <form className="apple-form" action="/connections/apple" method="post"><input type="hidden" name="csrf_token" value={csrfToken} />{connectionId && <input type="hidden" name="connection_id" value={connectionId} />}<label className="field"><span>Apple identifier</span><input name="username" autoComplete="username" required /></label><label className="field"><span>App-specific password</span><input name="app_password" type="password" autoComplete="current-password" required /></label><button className="button button-primary" type="submit">{connectionId ? "Verify and reconnect" : "Connect Apple Calendar"}</button></form>; }

function Rules({ calendars, csrfToken }: { calendars: CalendarRecord[]; csrfToken: string }) {
  const { rules } = useBootstrapData();
  const visible = rules.filter((rule) => rule.state !== "archived");
  const active = visible.filter((rule) => rule.state === "enabled" && rule.controlStatus === "active").length;
  const paused = visible.filter((rule) => rule.state === "paused" && rule.controlStatus === "paused").length;
  const other = visible.length - active - paused;
  return <div className="surface-panel"><div className="panel-heading"><div><h2>Sync rules</h2><p>Rules are one-way. Sync requests omit invitees and request no notifications; provider behavior can vary.</p></div><ListChecks size={17} className="panel-icon" /></div>
    {visible.length > 0 && <p role="status">{active} active · {paused} paused{other > 0 ? ` · ${other} pending or unknown` : ""}</p>}
    {visible.length === 0 ? <EmptyState title="No sync rules" message="Create a rule when you want provider calendars mirrored in one direction." action={<Link className="button button-primary" to="/rules/new">Create a rule</Link>} /> : <div className="data-list">{visible.map((rule) => {
      const source = labelForCalendar(calendars, rule.sourceCalendarId), target = labelForCalendar(calendars, rule.targetCalendarId);
      const ready = rule.state === "paused" && rule.controlStatus === "paused";
      const status = rule.state === "enabled" ? (rule.controlStatus === "stopping" ? "Stopping" : rule.controlStatus === "needs_review" ? "Active · needs review" : rule.controlStatus === "active" ? "Active" : "Status unknown") : rule.state !== "paused" ? "Status unknown" : rule.controlStatus === "pausing" ? "Pausing" : rule.controlStatus === "busy" ? "Dry run in progress" : rule.controlStatus === "needs_review" ? "Paused · needs review" : rule.controlStatus === "paused" ? "Paused" : "Status unknown";
      const disabledCalendar = calendars.some((c) => (c.id === rule.sourceCalendarId || c.id === rule.targetCalendarId) && c.enabled === false);
      return <div className="data-row" key={rule.id}><div><strong>{source} <ChevronRight size={14} /> {target}</strong><span>{status}</span>{rule.syncMode && <span>Mode: {rule.syncMode === "direct" ? "Direct" : rule.syncMode === "cached_instances" ? "Cached individual events" : "Unknown"}</span>}{(rule.controlStatus === "pausing" || rule.controlStatus === "stopping") && <span>An already sent request may still finish. <a href="/rules">Refresh status</a></span>}{rule.controlStatus === "needs_review" && <span>Unresolved work or a dispatch reservation requires review.</span>}</div><div className="row-actions">
        {rule.state === "enabled" && <form action={`/rules/${encodeURIComponent(rule.id)}/pause`} method="post"><input type="hidden" name="csrf_token" value={csrfToken} /><button className="button button-outline" type="submit">Pause</button></form>}
        {((rule.state === "enabled" && rule.controlStatus === "active") || ready) && <form action={`/rules/${encodeURIComponent(rule.id)}/run`} method="post"><input type="hidden" name="csrf_token" value={csrfToken} /><input type="hidden" name="kind" value={rule.enabled ? "manual" : "dry_run"} /><button className="button button-outline" type="submit" disabled={disabledCalendar}>{rule.enabled ? "Run now" : "Dry run"}</button></form>}
        {ready && <form action={`/rules/${encodeURIComponent(rule.id)}/enable`} method="post"><input type="hidden" name="csrf_token" value={csrfToken} /><button className="button button-primary" type="submit" disabled={disabledCalendar}>Enable</button></form>}
        {rule.state === "paused" && <form action={`/rules/${encodeURIComponent(rule.id)}/delete`} method="post" onSubmit={(event) => { if (!window.confirm(`Delete rule ${source} → ${target}? Copied events and history will be retained.`)) event.preventDefault(); }}><input type="hidden" name="csrf_token" value={csrfToken} /><button className="button button-danger" type="submit" disabled={!ready}>Delete rule</button></form>}
      </div></div>;
    })}</div>}
  </div>;
}

function RuleForm({ calendars, csrfToken }: { calendars: CalendarRecord[]; csrfToken: string }) { const [source, setSource] = useState(""); const [target, setTarget] = useState(""); return <section className="surface-panel narrow-panel"><div className="panel-heading"><div><h2>New sync rule</h2><p>Choose a source and destination. The server will validate provider capabilities before saving.</p></div><ShieldCheck size={18} className="panel-icon" /></div><form action="/rules" method="post"><input type="hidden" name="csrf_token" value={csrfToken} /><input type="hidden" name="interval_seconds" value="600" /><input type="hidden" name="lookback_days" value="0" /><input type="hidden" name="lookahead_days" value="14" /><div className="field-row"><label className="field"><span>Source calendar</span><select name="source_calendar_id" value={source} onChange={(e) => setSource(e.target.value)} required><option value="">Select source</option>{calendars.filter((calendar) => calendar.capability.read).map((calendar) => <option key={calendar.id} value={calendar.id}>{calendar.name}</option>)}</select></label><label className="field"><span>Destination calendar</span><select name="target_calendar_id" value={target} onChange={(e) => setTarget(e.target.value)} required><option value="">Select destination</option>{calendars.filter((calendar) => calendar.capability.create && calendar.capability.write).map((calendar) => <option key={calendar.id} value={calendar.id}>{calendar.name}</option>)}</select></label></div><label className="field"><span>Sync mode</span><select name="sync_mode" defaultValue="direct" aria-describedby="sync-mode-note"><option value="direct">Direct</option><option value="cached_instances">Cached individual events</option></select></label><p className="form-note" id="sync-mode-note">Cached individual events requires a ready, fresh source cache covering the rule’s window. The dry run checks only the source; the destination is not checked until synchronization.</p><p className="form-note">Sync requests omit invitees and request no notifications; provider behavior can vary. The new rule starts paused and requires a successful dry run before enablement.</p><div className="modal-actions"><Link className="button button-secondary" to="/rules">Cancel</Link><button className="button button-primary" type="submit" disabled={!source || !target || source === target}>Create rule</button></div></form></section>; }

function Runs() {
  const { runs, rules, calendars, csrf_token, pending_jobs = [] } = useBootstrapData();
  const groups: typeof runs[] = [];
  for (const run of runs) {
    const previous = groups.at(-1);
    if (run.errorCode === "sync_dispatch_blocked" && run.outcome === "failed" && previous?.[0].errorCode === run.errorCode && previous[0].ruleId === run.ruleId && previous[0].outcome === "failed") previous.push(run);
    else groups.push([run]);
  }
  function row(run: (typeof runs)[number]) {
    const rule = rules.find((item) => item.id === run.ruleId);
    const label = rule ? `${labelForCalendar(calendars, rule.sourceCalendarId)} → ${labelForCalendar(calendars, rule.targetCalendarId)} · ${rule.syncMode === "cached_instances" ? "Cached individual events" : rule.syncMode === "direct" ? "Direct" : "Unknown mode"}` : "Sync run";
    return <div key={run.id}><div className="data-row"><div><strong>{label}</strong><span>{run.trigger ?? "Scheduled"} · {run.startedAt ? new Date(run.startedAt).toLocaleString(undefined, { timeZoneName: "short" }) : "Time unavailable"}</span>{run.message && <span>{run.message}</span>}</div><span className={`status-pill ${(run.outcome === "success" || run.outcome === "succeeded") ? "success" : run.outcome === "failed" ? "danger" : "muted"}`}>{run.stopRequested && run.outcome === "running" ? "Stopping" : run.outcome ?? run.status}</span>{run.outcome === "running" && run.jobId && !run.stopRequested && <form action={`/jobs/${encodeURIComponent(run.jobId)}/stop`} method="post"><input type="hidden" name="csrf_token" value={csrf_token} /><button className="button button-outline" type="submit">Stop run</button></form>}</div>{run.trigger === "dry_run" && <RunPreview id={run.id} />}</div>;
  }
  return <section className="surface-panel"><div className="panel-heading"><div><h2>Recent activity</h2><p>Provider jobs and their safe, server-reported outcomes.</p></div><PlayCircle size={17} className="panel-icon" /></div>{pending_jobs.length > 0 && <div><h3>Queued jobs</h3>{pending_jobs.map((job) => { const rule = rules.find((item) => item.id === job.rule_id); return <div className="data-row" key={job.id}><div><strong>{rule ? `${labelForCalendar(calendars, rule.sourceCalendarId)} → ${labelForCalendar(calendars, rule.targetCalendarId)}` : "Sync job"}</strong><span>{job.kind} · Queued</span></div><form action={`/jobs/${encodeURIComponent(job.id)}/stop`} method="post"><input type="hidden" name="csrf_token" value={csrf_token} /><button className="button button-outline" type="submit">Cancel queued job</button></form></div>; })}</div>}{runs.length === 0 ? <EmptyState title="No activity yet" message="Sync activity will appear here after a rule executes." /> : <div className="data-list">{groups.map((group) => group.length === 1 ? row(group[0]) : <details key={group[0].id}><summary>{group.length} runs blocked by a dispatch reservation · View runs</summary>{group.map(row)}</details>)}</div>}</section>;
}

const previewKinds: Record<string, string> = { series: "Series", exception: "Series exception", occurrence: "Series occurrence", cancelled_occurrence: "Cancelled occurrence", detached_occurrence: "Individual event", event: "Event" };
const previewReasons: Record<string, string> = { part_of_series: "Included in series", cancelled_recovered_copy: "Cancelled recovered copy", cancelled_copy_not_found: "Cancelled copy not found", cancelled_series_instance: "Cancelled series instance", series_exception: "Changed series instance", cancelled_mapped_event: "Cancelled mapped event", cancelled_without_mapping: "Cancelled without a mapping", no_mapping: "No existing mapping", unchanged_mapping: "Mapping unchanged", changed_mapping: "Mapped event changed", target_not_checked: "Source event; target not checked", restore_series_occurrence: "Restore ordinary series instance" };
function RunPreview({ id }: { id: string }) {
  const [open, setOpen] = useState(false); const [data, setData] = useState<SyncPreview>(); const [error, setError] = useState(false); const [action, setAction] = useState("all"); const [target, setTarget] = useState("all");
  const requestVersion = useRef(0);
  useEffect(() => () => { requestVersion.current++; }, [id]);
  async function toggle() { const version = ++requestVersion.current; if (open) { setOpen(false); return; } setOpen(true); setData(undefined); setError(false); try { const result = await getSyncRunPreview(id); if (requestVersion.current === version) setData(result); } catch { if (requestVersion.current === version) setError(true); } }
  const entries = data?.preview?.entries.filter((entry) => (action === "all" || entry.action === action) && (target === "all" || entry.target_status === target)) ?? [];
  return <div className="run-preview"><button className="button button-outline" type="button" aria-expanded={open} onClick={() => void toggle()}>{open ? "Hide details" : "View dry run details"}</button>{open && <div>{error ? <p role="alert">Could not load dry run details.</p> : !data ? <p role="status">Loading details…</p> : data.status !== "available" ? <p>{data.status === "expired" ? "Details expired after seven days." : "Details are unavailable for this run. Run a new dry run to see them."}</p> : <><p>These are estimates, not a guarantee of the next sync. An unchecked target has not been verified.</p>{data.preview?.target_status === "not_checked" && <p role="status">Source-only preview. The destination was not checked.</p>}{data.preview?.truncated && <p role="status">Only the first 1000 of {data.preview.total} actions are shown.</p>}<div className="run-preview-filters"><label>Action <select value={action} onChange={(e) => setAction(e.target.value)}><option value="all">All</option><option value="candidate">Candidate</option><option value="create">Create</option><option value="update">Update</option><option value="delete">Delete</option><option value="skip">Skip</option></select></label>{" "}<label>Target <select value={target} onChange={(e) => setTarget(e.target.value)}><option value="all">All</option><option value="not_checked">Not checked</option><option value="found">Found</option><option value="not_found">Not found</option></select></label></div><ul className="run-preview-list">{entries.map((entry, i) => <li key={i}><strong>{entry.action}: {entry.title || "Untitled event"}</strong>{" · "}{entry.start.date || entry.start.date_time || "Time unavailable"}{" · "}{previewReasons[entry.reason] ?? "Action estimated"}{" · "}{previewKinds[entry.kind] ?? "Event"}{" · "}{entry.target_status === "not_checked" ? "Target not checked" : entry.target_status === "found" ? "Target found" : "Target not found"}</li>)}</ul>{entries.length === 0 && <p>No actions match these filters.</p>}</>}</div>}</div>;
}

function CalendarDefaults({ csrfToken, calendars }: { csrfToken: string; calendars: CalendarRecord[] }) {
  const client = useQueryClient();
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState("");
  const available = calendars.filter(c => c.capability.read && typeof c.hiddenByDefault === "boolean");
  if (!available.length) return null;

  async function change(id: string, hidden: boolean) {
    setMessage("");
    setSaving(true);
    try {
      await setCalendarVisibility(csrfToken, id, hidden);
      await client.cancelQueries({ queryKey: ["bootstrap"] });
      client.setQueryData<Bootstrap>(["bootstrap"], current => current?.csrf_token === csrfToken ? {
        ...current, calendars: current.calendars.map(c => c.id === id ? { ...c, hiddenByDefault: hidden } : c)
      } : current);
    } catch (error) {
      if (isSessionExpiredError(error)) navigateToApp();
      else setMessage("Could not confirm the new calendar default. Refresh to check.");
    } finally { setSaving(false); }
  }

  return <section className="surface-panel">
    <div className="panel-heading"><div><h2>Hide by default</h2>
      <p>Checked calendars keep syncing. Local selections override these defaults until you choose “Use server defaults” in the calendar sidebar.</p></div></div>
    {available.map(c => <label className="calendar-default-row" key={c.id}>
      <input type="checkbox" checked={c.hiddenByDefault} disabled={saving}
        onChange={e => void change(c.id, e.target.checked)} />
      <span>{c.name} · {c.accountLabel || providerLabel(c.provider)}</span>
    </label>)}
    {message && <p role="alert">{message}</p>}
  </section>;
}

function Settings({ csrfToken }: { csrfToken: string }) {
  const { settings, device_admin, calendars } = useBootstrapData();
  const [token, setToken] = useState("");
  const [message, setMessage] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => { if (!token) return; const timer = window.setTimeout(() => setToken(""), 30_000); return () => window.clearTimeout(timer); }, [token]);
  async function reveal() {
    setBusy(true); setMessage("");
    try {
      const body = new URLSearchParams({ csrf_token: csrfToken });
      const response = await fetch("/settings/mcp-key/reveal", { method: "POST", credentials: "same-origin", headers: { Accept: "application/json", "Content-Type": "application/x-www-form-urlencoded" }, body });
      const result = await response.json() as { token?: string; error?: string };
      if (!response.ok || !result.token) throw new Error(result.error ?? "The MCP key could not be revealed.");
      setToken(result.token);
    } catch (error) { setToken(""); setMessage(error instanceof Error ? error.message : "The MCP key could not be revealed."); }
    finally { setBusy(false); }
  }
  return <div className="settings-grid">{device_admin && <Devices csrfToken={csrfToken} />}{device_admin && <CalendarDefaults csrfToken={csrfToken} calendars={calendars} />}<section className="surface-panel"><div className="panel-heading"><div><h2>Calendar display</h2><p>This setting syncs across browsers and connected Dayline apps. Events with unknown responses remain visible.</p></div><Settings2 size={17} className="panel-icon" /></div><form action="/settings/calendar-display" method="post"><input type="hidden" name="csrf_token" value={csrfToken} /><input type="hidden" name="hide_declined_events" value={settings.hideDeclinedEvents ? "false" : "true"} /><p>Hide declined events: <strong>{settings.hideDeclinedEvents ? "On" : "Off"}</strong></p><button className="button button-outline" type="submit">{settings.hideDeclinedEvents ? "Show declined events" : "Hide declined events"}</button></form></section><section className="surface-panel"><div className="panel-heading"><div><h2>Browser API</h2><p>The React client uses same-origin authenticated requests.</p></div><Settings2 size={17} className="panel-icon" /></div><div className="settings-list"><div><span>MCP endpoint</span><strong>{settings.mcpEndpoint ?? settings.publicURL ?? "Not configured"}</strong></div><div><span>Legacy API key</span><strong>{settings.legacyApiKeyConfigured ? "Configured" : "Not configured"}</strong></div></div></section><section className="surface-panel"><div className="panel-heading"><div><h2>MCP access</h2><p>The primary key appears only after an explicit action and hides after 30 seconds.</p></div><KeyRound size={17} className="panel-icon" /></div><div className="token-reveal"><code>{token || "••••••••••••••••"}</code><div className="row-actions"><button className="button button-primary" type="button" onClick={() => void reveal()} disabled={busy}>{busy ? "Revealing…" : "Reveal key"}</button>{token && <><button className="button button-outline" type="button" onClick={() => void navigator.clipboard.writeText(token).then(() => setMessage("Copied"), () => setMessage("Copy failed"))}>Copy</button><button className="button button-outline" type="button" onClick={() => setToken("")}>Hide</button></>}</div>{message && <span className="form-message" role="status">{message}</span>}</div><div className="security-callout"><ShieldCheck size={19} /><span>Calendar mutations request notification suppression and never send the MCP key.</span></div></section></div>;
}

function labelForCalendar(calendars: CalendarRecord[], id?: string) { return calendars.find((calendar) => calendar.id === id)?.name ?? "Unknown calendar"; }
function providerLabel(provider: string) { return provider === "microsoft" ? "Microsoft 365" : provider === "google" ? "Google Calendar" : provider === "apple" ? "Apple Calendar" : provider; }
