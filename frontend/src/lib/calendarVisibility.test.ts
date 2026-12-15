// @vitest-environment jsdom
import { beforeEach, expect, it } from "vitest";
import { loadVisibility, persistVisibility, visibleIds } from "./calendarVisibility";
import type { CalendarRecord } from "./types";

const calendars = ["work", "home", "team"].map(id => ({
  id, capability: { read: true }, hiddenByDefault: id === "team"
} as CalendarRecord));
beforeEach(() => localStorage.clear());

it("migrates omissions once, applies defaults and isolates users", () => {
  localStorage.setItem("calendar:selected", '["work","team"]');
  const overrides = loadVisibility("one", calendars);
  expect(overrides).toEqual({ home: false });
  expect(visibleIds(calendars, overrides)).toEqual(["work"]);
  persistVisibility("one", overrides);
  expect(loadVisibility("two", calendars)).toEqual({});
  expect(loadVisibility("one", calendars)).toEqual(overrides);
});

it("keeps empty selections, explicit exceptions and access boundaries across refreshes", () => {
  localStorage.setItem("calendar:selected", "[]");
  expect(visibleIds(calendars, loadVisibility("one", calendars))).toEqual([]);
  const refreshed = calendars.map(c => ({ ...c, hiddenByDefault: true }));
  expect(visibleIds(refreshed, { team: true })).toEqual(["team"]);
  expect(visibleIds(refreshed, {})).toEqual([]);
  expect(visibleIds([{ ...calendars[0], enabled: false }], { work: true })).toEqual([]);
  expect(visibleIds([{ ...calendars[0], hiddenByDefault: undefined }], {})).toEqual(["work"]);
});
