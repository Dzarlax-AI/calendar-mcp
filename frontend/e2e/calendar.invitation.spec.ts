import { expect, test } from "@playwright/test";
import { createCalendarMockStore } from "../src/dev/calendarMockData";

for (const series of [false, true]) {
  test("Google invitation " + (series ? "series confirmation" : "single response"), async ({ page }) => {
    await page.setViewportSize(series ? { width: 390, height: 844 } : { width: 1440, height: 900 });
    await page.clock.install({ time: new Date("2026-08-25T08:00:00Z") });
    const store = createCalendarMockStore("populated");
    const requests: Record<string, unknown>[] = [];
    await page.route("**/api/ui/**", route => {
      const request = route.request();
      const { pathname, searchParams } = new URL(request.url());
      if (pathname.endsWith("/events/respond")) {
        expect(request.method()).toBe("POST");
        expect(request.headers()["x-csrf-token"]).toBeTruthy();
        const body = request.postDataJSON();
        requests.push(body);
        return route.fulfill({ json: body.prepare ? { status: "prepared", etag: "master-v1" } :
          { status: "completed", response: body.response, etag: "v2" } });
      }
      const result = store.handle({ method: request.method(), pathname, searchParams });
      if (pathname.endsWith("/events")) {
        const data = result.body as { items: { id: string }[] };
        return route.fulfill({ json: { ...data, items: data.items.map(item => item.id === "rich-event" ?
          { ...item, can_respond: true, self_response_status: "accepted", etag: "v1",
            recurring_event_id: series ? "google:master" : undefined, recurrence: [] } : item) } });
      }
      return route.fulfill({ status: result.status, json: result.body });
    });
    await page.goto("/spa/app");
    const open = () => page.getByText("Quarterly planning with a deliberately long title").first().click();
    await open();
    const button = (name: string) => page.getByRole("button", { name, exact: true });
    await expect(button("Yes")).toBeDisabled();
    await button("Maybe").click();
    if (series) {
      await button("Cancel").click();
      expect(requests).toHaveLength(0);
      await button("Maybe").click();
      await button("Entire series…").click();
      const confirm = button("Confirm “Maybe” for the entire series");
      await expect(confirm).toBeVisible();
      expect(requests).toHaveLength(1);
      expect(requests[0]).toMatchObject({ prepare: true, expected_etag: "v1" });
      await confirm.click();
    }
    await expect(page.locator(".invitation")).toHaveCount(0);
    expect(requests).toHaveLength(series ? 2 : 1);
    expect(requests.at(-1)).toMatchObject({ response: "tentative", prepare: false,
      expected_etag: series ? "master-v1" : "v1", scope: series ? "series" : "instance" });
    if (!series) {
      await open();
      await expect(button("Maybe")).toBeDisabled();
      await button("No").click();
      await expect.poll(() => requests.length).toBe(2);
      expect(requests[1]).toMatchObject({ response: "declined", expected_etag: "v2" });
    }
  });
}
