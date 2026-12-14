import { describe, expect, it } from "vitest";
import { slots, weekCards } from "./WeekPlan";
import type { EventRecord } from "../../lib/types";

const monday = new Date(2026,11,14);
const at = (hour: number) => new Date(2026,11,14,hour).getTime();
function event(id: string, from: number, to: number, fields: Partial<EventRecord> = {}): EventRecord {
  return {id, title:id, calendarId:"a", start:new Date(at(from)).toISOString(),
    end:new Date(at(to)).toISOString(), allDay:false, ...fields};
}

describe("week planner", () => {
  it("merges overlapping and adjacent intervals without extending busy time for declined or transparent events", () => {
    const schedule = [event("one",9,12), event("two",10,11), event("three",12,14),
      event("four",14,16,{transparency:"transparent"}),event("five",16,18,{selfResponseStatus:"declined"})];
    expect(slots(schedule,monday,at(8))).toEqual([{from:at(14), to:at(18)}]);
    expect(slots(schedule,monday,at(17)+31*60000)).toEqual([]);
  });
  it("accepts iCalendar status and transparency in uppercase", () => {
    expect(slots([event("free",9,12,{transparency:"TRANSPARENT"}), event("gone",12,18,{status:"CANCELLED"})],
      monday,at(8))).toEqual([{from:at(9),to:at(18)}]);
    expect(slots([event("away",0,24,{allDay:true,start:"2026-12-14",end:"2026-12-15",transparency:"OPAQUE"})],monday,at(8))).toEqual([]);
  });
  it("clips overnight events and respects blocking all-day events", () => {
    expect(slots([event("night",-1,10)],monday,at(7))).toEqual([{from:at(10),to:at(18)}]);
    expect(slots([event("away",0,24,{allDay:true,start:"2026-12-14",end:"2026-12-15",transparency:"opaque"})],monday,at(8))).toEqual([]);
  });
  it("keeps every event reachable and isolates adjacent meetings", () => {
    const rows = [event("a",10,11),event("b",10,12),event("c",11,12),event("d",12,13)];
    const cards = weekCards(rows,new Map(),false);
    expect(cards).toHaveLength(2);
    expect(cards[0].extendedProps?.members).toHaveLength(3);
    expect(cards[0].editable).toBe(false);
    expect(cards[1].title).toBe("d");
    expect(weekCards(rows,new Map(),true)).toHaveLength(4);
  });
});
