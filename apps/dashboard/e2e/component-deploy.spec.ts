// SPDX-License-Identifier: FSL-1.1-Apache-2.0
//
// End-to-end: deploy ONE React component file from the dashboard. The API
// compiles it (POST /v1/sites/{id}/builds/jsx) into index.html + bundled assets,
// the browser deploys those like a dropped folder, and the live site renders the
// component (React state, a lucide icon, Tailwind styles). A component that fails
// to build shows the compiler's message instead of deploying.

import { expect, test, type Page } from "@playwright/test";

const API_URL = process.env.E2E_API_URL ?? "http://localhost:8080";

const COMPONENT = `import { useState } from "react";
import { Heart } from "lucide-react";

export default function App() {
  const [likes, setLikes] = useState(0);
  return (
    <main className="p-8">
      <h1 className="text-3xl font-bold text-indigo-600">Hello from JSX</h1>
      <button id="like" className="mt-4 inline-flex gap-2 rounded bg-rose-600 px-4 py-2 text-white" onClick={() => setLikes(likes + 1)}>
        <Heart size={16} /> Likes: {likes}
      </button>
    </main>
  );
}
`;

async function signUpWithSite(page: Page, stamp: number): Promise<string> {
  await page.goto("/sign-up");
  await page.locator("#name").fill("JSX Tester");
  await page.locator("#email").fill(`e2e-jsx-${stamp}@example.com`);
  await page.locator("#password").fill("e2e-password-123");
  await page.locator("#agree-terms").check();
  await page.getByRole("button", { name: "Sign up with email" }).click();

  await page.waitForURL(/\/onboarding/, { timeout: 30_000 });
  await page.locator("#org-name").fill(`JSX Org ${stamp}`);
  await page.getByRole("button", { name: "Create organization" }).click();
  await page.waitForURL(/\/dashboard/, { timeout: 30_000 });

  await page.getByRole("button", { name: "New site" }).first().click();
  await page.locator("#site-slug").fill(`e2e-jsx-${stamp}`);
  await page.getByRole("button", { name: "Create site" }).click();
  await page.waitForURL(/\/sites\/[0-9a-f-]+/, { timeout: 30_000 });
  return new URL(page.url()).pathname.split("/").pop() ?? "";
}

test("a single .jsx file builds, deploys and renders live", async ({ page, browser }) => {
  const siteId = await signUpWithSite(page, Date.now());

  await page.getByTestId("deploy-component-input").setInputFiles({
    name: "App.jsx",
    mimeType: "text/plain",
    buffer: Buffer.from(COMPONENT),
  });
  await expect(page.getByText("Deployed and live.")).toBeVisible({ timeout: 90_000 });
  const liveUrl = await page
    .locator('a[href*="--e2e-jsx-"]')
    .first()
    .getAttribute("href");
  expect(liveUrl).toBeTruthy();

  // Sites start org-only; gated sites need https, so make this one public (with
  // the org's external sharing on) to fetch it over the local http stack.
  const { token } = (await (await page.request.get("/api/auth/token")).json()) as { token: string };
  const auth = { Authorization: `Bearer ${token}` };
  expect(
    (await page.request.put(`${API_URL}/v1/orgs/allow-external-sharing`, { headers: auth, data: { enabled: true } })).ok(),
  ).toBe(true);
  expect(
    (await page.request.put(`${API_URL}/v1/sites/${siteId}/access`, { headers: auth, data: { mode: "public" } })).ok(),
  ).toBe(true);

  // A fresh context: the visitor has no dashboard session.
  const visitor = await (await browser.newContext()).newPage();
  const errors: string[] = [];
  visitor.on("pageerror", (e) => errors.push(String(e)));
  await visitor.goto(liveUrl!);
  const heading = visitor.getByRole("heading", { name: "Hello from JSX" });
  await expect(heading).toBeVisible({ timeout: 30_000 });
  // Tailwind ran: text-3xl is 30px.
  await expect(heading).toHaveCSS("font-size", "30px");
  await expect(visitor.locator("#like svg")).toBeVisible();
  await visitor.locator("#like").click();
  await visitor.locator("#like").click();
  await expect(visitor.locator("#like")).toHaveText(/Likes: 2/);
  expect(errors).toEqual([]);

  // The source is kept next to the build, readable as text. Fetched through the
  // browser: it resolves *.localhost content hosts, Node's resolver does not.
  const src = await visitor.goto(new URL("App.jsx", liveUrl!).toString());
  expect(src?.headers()["content-type"]).toContain("text/plain");
  expect(await src?.text()).toBe(COMPONENT);
});

test("a component that fails to build shows the compiler error", async ({ page }) => {
  await signUpWithSite(page, Date.now());

  await page.getByTestId("deploy-component-input").setInputFiles({
    name: "Broken.jsx",
    mimeType: "text/plain",
    buffer: Buffer.from('import pad from "left-pad";\nexport default () => <p>{pad("x", 3)}</p>;\n'),
  });
  await expect(page.getByText("Deploy failed")).toBeVisible({ timeout: 60_000 });
  await expect(page.getByText(/Broken\.jsx:1:\d+: cannot import "left-pad"/)).toBeVisible();
  await expect(page.getByText("Not deployed")).toBeVisible();
});
