import type { CalendarRecord } from "./types";

export type VisibilityOverrides = Record<string, boolean>;
const legacyKey = "calendar:selected";

export function loadVisibility(key: string, calendars: CalendarRecord[]): VisibilityOverrides {
  try {
    const stored = localStorage.getItem(key);
    if (stored !== null) {
      const parsed = JSON.parse(stored);
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
      return Object.fromEntries(Object.entries(parsed).filter((entry): entry is [string, boolean] => typeof entry[1] === "boolean"));
    }
    const saved = JSON.parse(localStorage.getItem(legacyKey) ?? "null");
    if (!Array.isArray(saved) || !saved.every(id => typeof id === "string")) return {};
    // The old selection was a whitelist. Only omissions represent hidden calendars.
    const selected = new Set(saved);
    if (selected.size && !calendars.some(c => selected.has(c.id))) return {};
    return Object.fromEntries(calendars.filter(c => c.capability.read && !selected.has(c.id)).map(c => [c.id, false]));
  } catch { return {}; }
}

export function persistVisibility(key: string, overrides: VisibilityOverrides) {
  try {
    localStorage.setItem(key, JSON.stringify(overrides));
    localStorage.removeItem(legacyKey);
  } catch { /* The in-memory selection still works without storage. */ }
}

export function visibleIds(calendars: CalendarRecord[], overrides: VisibilityOverrides) {
  return calendars.filter(c => c.enabled !== false && c.capability.read &&
    (Object.hasOwn(overrides, c.id) ? overrides[c.id] : !c.hiddenByDefault)).map(c => c.id);
}
