import { useState } from "react";
import { ChevronLeft, ChevronRight } from "lucide-react";
import type { CalendarRecord, EventRecord } from "../../lib/types";
import { calendarEventKey, toCalendarEvent } from "../../lib/calendar";
import "./week-plan.css";

const clock = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit" });
export const time = (value: number | string) => clock.format(new Date(value));
export const sameDay = (a: Date, b: Date) => a.toDateString() === b.toDateString();
const midnight = (date: Date, offset = 0) => new Date(date.getFullYear(), date.getMonth(), date.getDate() + offset);
const start = (e: EventRecord) => Date.parse(e.start + (e.allDay ? "T00:00:00" : ""));
const end = (e: EventRecord) => Date.parse(e.end + (e.allDay ? "T00:00:00" : ""));

export function slots(events: EventRecord[], day: Date, now: number) {
  const from = midnight(day).setHours(9);
  const until = midnight(day).setHours(18);
  let cursor = Math.max(from, Math.ceil(now / 60000) * 60000);
  const result: { from: number; to: number }[] = [];
  if ([0, 6].includes(day.getDay())) return result;
  const add = (to: number) => {
    if (to - cursor >= 1800000) result.push({ from: cursor, to });
  };
  const busy = events.filter(e => {
    const transparency = e.transparency?.toLowerCase();
    return e.selfResponseStatus?.toLowerCase() !== "declined" && transparency !== "transparent" &&
      (!e.allDay || transparency === "opaque") && !["cancelled", "canceled"].includes(e.status?.toLowerCase() ?? "");
  });
  for (const e of busy.sort((a,b) => start(a) - start(b))) {
    if (!(end(e) > start(e))) return [];
    if (end(e) <= cursor || start(e) >= until) continue;
    add(start(e));
    cursor = Math.max(cursor, end(e));
  }
  add(until);
  return result;
}

// Keep originals available for dragging and resizing via the expanded layout.
export function weekCards(events: EventRecord[], calendars: Map<string, CalendarRecord>, expanded: boolean) {
  const card = (e: EventRecord) => toCalendarEvent(e, calendars.get(e.calendarId));
  if (expanded) return events.map(card);
  const output = events.filter(e => e.allDay).map(card);
  let group: EventRecord[] = [];
  let limit = 0;
  function flush() {
    if (!group.length) return;
    const first = group[0];
    if (group.length < 3 || !sameDay(new Date(start(first)), new Date(limit - 1))) {
      output.push(...group.map(card));
    } else {
      output.push({ ...card(first), id: "cluster:" + calendarEventKey(first), end: new Date(limit),
        editable: false, startEditable: false, durationEditable: false,
        extendedProps: { members: group.map(calendarEventKey) } });
    }
    group = [];
  }
  for (const e of events.filter(e => !e.allDay).sort((a,b) => start(a) - start(b) || end(a) - end(b))) {
    if (start(e) >= limit) flush();
    limit = Math.max(limit, end(e));
    group.push(e);
  }
  flush();
  return output;
}

type Rows = { events: EventRecord[]; calendars: Map<string, CalendarRecord>; select: (event: EventRecord) => void };
export function MeetingRow({ event, calendars, select }: Omit<Rows, "events"> & { event: EventRecord }) {
  const cal = calendars.get(event.calendarId);
  return <button className={event.selfResponseStatus === "tentative" ? "week-meeting invitation-maybe" : "week-meeting"} onClick={() => select(event)}>
    <time>{event.allDay ? "All day" : time(event.start)}</time>
    <span style={{ borderColor: cal?.color }}><strong>{event.selfResponseStatus === "tentative" && "Maybe · "}{event.title || "Untitled event"}</strong>
      <small>{event.allDay ? "" : time(event.end) + " · "}{cal?.name}</small>
    </span></button>;
}

const duration = (ms: number) => {
  const minutes = Math.round(ms / 60000);
  return [Math.floor(minutes / 60) ? Math.floor(minutes / 60) + "h" : "", minutes % 60 ? minutes % 60 + "m" : ""].filter(Boolean).join(" ");
};

export function WeekPlan({ events, schedule, calendars, select, date, now, jump }: Rows & {
  schedule?: EventRecord[]; date: Date; now: number; jump: (date: Date) => void;
}) {
  const [earlier, setEarlier] = useState(false);
  const first = new Date(date.getFullYear(), date.getMonth(), 1);
  const week = midnight(date, -(date.getDay() + 6) % 7);
  const days = Array.from({length: 7 - (date.getDay() + 6) % 7}, (_, i) => midnight(date, i));
  const count = Math.ceil(((first.getDay() + 6) % 7 + new Date(first.getFullYear(), first.getMonth()+1, 0).getDate()) / 7) * 7;
  return <>
    <div className="week-mini">
      <div><strong>{date.toLocaleDateString(undefined, {month:"long", year:"numeric"})}</strong>
        {[-1,1].map(n => <button key={n} aria-label={n < 0 ? "Previous month" : "Next month"}
          onClick={() => jump(new Date(first.getFullYear(), first.getMonth()+n, 1))}>{n < 0 ? <ChevronLeft size={16}/> : <ChevronRight size={16}/>}</button>)}</div>
      {Array.from("MTWTFSS", (v,i) => <small key={i}>{v}</small>)}
      {Array.from({ length: count }, (_,i) => {
        const d = midnight(first, i - (first.getDay()+6)%7);
        return <button key={i} aria-label={"Go to " + d.toLocaleDateString(undefined, {dateStyle:"long"})}
          aria-pressed={sameDay(d,date)} className={d >= week && d < midnight(week,7) ? "this-week" : d.getMonth() !== date.getMonth() ? "outside" : ""}
          onClick={() => jump(d)}>{d.getDate()}</button>;
      })}
    </div>
    <div className="week-scroll" key={date.toDateString()}>
      {days.map((d,i) => {
        const today = sameDay(d,new Date(now));
        const rows = events.filter(e => start(e) < +midnight(d,1) && end(e) > +d).sort((a,b) => start(a)-start(b));
        if (i && !today && !rows.length) return null;
        const isPast = (e: EventRecord) => today && !e.allDay && end(e) <= now;
        const past = rows.filter(isPast);
        const remaining = rows.filter(e => !isPast(e));
        const gaps = !i && schedule ? slots(schedule,d,now) : [];
        const row = (e: EventRecord) => <MeetingRow key={calendarEventKey(e)} event={e} calendars={calendars} select={select}/>;
        const entries = remaining.filter(e => !e.allDay).map(e => ({ at:start(e), node:row(e) }));
        for (const g of gaps) entries.push({ at:g.from, node:<div key={g.from} className="week-free">{time(g.from)}–{time(g.to)} · {duration(g.to-g.from)} free</div> });
        return <section key={+d}><h3>{today ? "Today, " : ""}{d.toLocaleDateString(undefined, {weekday:today ? undefined : "short", month:"short", day:"numeric"})}</h3>
          <small>{remaining.length} events{gaps.length ? " · " + duration(gaps.reduce((sum,g) => sum + g.to-g.from,0)) + " free" : ""}</small>
          {remaining.filter(e => e.allDay).map(row)}
          {today && <div className="week-now">Now · {time(now)}</div>}
          {entries.sort((a,b) => a.at-b.at).map(e => e.node)}
          {!!past.length && <><button className="week-earlier" aria-expanded={earlier} onClick={() => setEarlier(!earlier)}>Earlier ({past.length})</button>{earlier && past.map(row)}</>}
        </section>;
      })}
    </div>
  </>;
}
