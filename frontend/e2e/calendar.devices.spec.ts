import { test, expect } from "@playwright/test";
import { calendarFixture } from "./fixtures/calendar";

test("only the owner can manage devices and the token is shown only on issue", async ({page}) => {
  let admin = false;
  let active = false;
  const device = { name: "My iPad", id: "test", created_ms: Date.now() };
  const token = "fake-device-value";
  const bootstrap = calendarFixture.bootstrap;
  await page.route("**/api/ui/**", async route => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    if (path.endsWith("/bootstrap")) return route.fulfill({json:{...bootstrap,device_admin:admin}});
    expect(admin).toBe(true);
    if(req.method()==="GET") return route.fulfill({json:{server:"https://calendar.example",devices:active?[device]:[]}});
    expect(req.headers()["x-csrf-token"]).toBe(bootstrap.csrf_token);
    if(req.method()==="POST") {
      expect(req.postDataJSON()).toEqual({name:device.name});
      active = true;
      return route.fulfill({status:201,json:{device,token}});
    }
    expect(path).toBe("/api/ui/devices/test");
    expect(req.method()).toBe("DELETE");
    active = false;
    return route.fulfill({status:204});
  });
  await page.route("**/settings", async route => {
    const response = await route.fetch({ url: new URL("/spa/", route.request().url()).href });
    await route.fulfill({response});
  });
  await page.goto("/settings");
  await expect(page.getByRole("heading",{name:"Calendar display"})).toBeVisible();
  await expect(page.getByRole("heading",{name:"Devices"})).toHaveCount(0);
  admin = true;
  await page.reload();
  await page.getByLabel("Device name").fill(device.name);
  await page.getByRole("button",{name:"Add device"}).click();
  await expect(page.getByLabel("App token",{exact:true})).toHaveValue(token);
  await page.getByRole("button",{name:"Done",exact:true}).click();
  await page.reload();
  await expect(page.getByText(device.name,{exact:true})).toBeVisible();
  await expect(page.getByLabel("App token",{exact:true})).toHaveCount(0);
  await page.getByRole("button",{name:"Revoke",exact:true}).click();
  await page.getByRole("button",{name:"Confirm revoke"}).click();
  await expect(page.getByText("Device access revoked.")).toBeVisible();
  expect(active).toBe(false);
});
