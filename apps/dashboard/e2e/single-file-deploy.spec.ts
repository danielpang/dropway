// SPDX-License-Identifier: FSL-1.1-Apache-2.0
//
// End-to-end: deploy ONE file from the dashboard.
//  - A React component: the API compiles it (POST /v1/sites/{id}/builds/jsx) into
//    index.html + bundled assets, the browser deploys those like a dropped
//    folder, and the live site renders it (React state, a lucide icon, Tailwind,
//    shadcn/ui). A component that fails to build shows the compiler's message.
//  - A Mermaid diagram: built the same way, and drawn on the live page.
//  - A lone .html, .md or .csv file: deployed as is, and shown at the site root.

import { expect, test, type Browser, type Page } from "@playwright/test";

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
  // The stack runs auth's production rate limit (a few sign-ups per 10 seconds
  // per IP), and this spec signs up once per test: wait it out and resubmit.
  const submit = page.getByRole("button", { name: "Sign up with email" });
  await submit.click();
  await expect(async () => {
    if (await page.getByText("Too many requests").isVisible()) {
      await page.waitForTimeout(5_000);
      await submit.click();
    }
    await page.waitForURL(/\/onboarding/, { timeout: 5_000 });
  }).toPass({ timeout: 60_000 });
  await page.locator("#org-name").fill(`JSX Org ${stamp}`);
  await page.getByRole("button", { name: "Create organization" }).click();
  await page.waitForURL(/\/dashboard/, { timeout: 30_000 });

  await page.getByRole("button", { name: "New site" }).first().click();
  await page.locator("#site-slug").fill(`e2e-jsx-${stamp}`);
  await page.getByRole("button", { name: "Create site" }).click();
  await page.waitForURL(/\/sites\/[0-9a-f-]+/, { timeout: 30_000 });
  return new URL(page.url()).pathname.split("/").pop() ?? "";
}

/** Pick one file in the dashboard's file picker. */
async function chooseFile(page: Page, name: string, content: string) {
  await page.getByTestId("deploy-file-input").setInputFiles({
    name,
    mimeType: "text/plain",
    buffer: Buffer.from(content),
  });
}

/**
 * Deploy one file to a fresh site, make the site public and return its live URL
 * and a visitor page with no dashboard session (collecting page errors).
 */
async function deployLive(
  page: Page,
  browser: Browser,
  name: string,
  content: string,
): Promise<{ liveUrl: string; visitor: Page; errors: string[] }> {
  const siteId = await signUpWithSite(page, Date.now());
  await chooseFile(page, name, content);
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

  const visitor = await (await browser.newContext()).newPage();
  const errors: string[] = [];
  visitor.on("pageerror", (e) => errors.push(String(e)));
  return { liveUrl: liveUrl!, visitor, errors };
}

test("a single .jsx file builds, deploys and renders live", async ({ page, browser }) => {
  const { liveUrl, visitor, errors } = await deployLive(page, browser, "App.jsx", COMPONENT);
  await visitor.goto(liveUrl);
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
  const src = await visitor.goto(new URL("App.jsx", liveUrl).toString());
  expect(src?.headers()["content-type"]).toContain("text/plain");
  expect(await src?.text()).toBe(COMPONENT);
});

test("a component that fails to build shows the compiler error", async ({ page }) => {
  await signUpWithSite(page, Date.now());

  await page.getByTestId("deploy-file-input").setInputFiles({
    name: "Broken.jsx",
    mimeType: "text/plain",
    buffer: Buffer.from('import pad from "left-pad";\nexport default () => <p>{pad("x", 3)}</p>;\n'),
  });
  await expect(page.getByText("Deploy failed")).toBeVisible({ timeout: 60_000 });
  await expect(page.getByText(/Broken\.jsx:1:\d+: cannot import "left-pad"/)).toBeVisible();
  await expect(page.getByText("Not deployed")).toBeVisible();
});

const SHADCN = `import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Dialog, DialogContent, DialogDescription, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import { Badge } from "@/components/ui/badge";
import _ from "lodash";

export default function App() {
  const [count, setCount] = useState(0);
  return (
    <Card className="m-8 max-w-md">
      <CardHeader><CardTitle>Built with shadcn</CardTitle></CardHeader>
      <CardContent className="flex gap-2">
        <Button id="inc" onClick={() => setCount(count + 1)}>Clicked {count}</Button>
        <Badge variant="secondary">{_.sum([1, 2, 3])}</Badge>
        <Dialog>
          <DialogTrigger asChild><Button variant="outline">Details</Button></DialogTrigger>
          <DialogContent><DialogTitle>About</DialogTitle><DialogDescription>A dialog from radix-ui.</DialogDescription></DialogContent>
        </Dialog>
      </CardContent>
    </Card>
  );
}
`;

test("a component using shadcn/ui and lodash renders live", async ({ page, browser }) => {
  const { liveUrl, visitor, errors } = await deployLive(page, browser, "Panel.tsx", SHADCN);
  await visitor.goto(liveUrl);
  await expect(visitor.getByText("Built with shadcn")).toBeVisible({ timeout: 30_000 });
  // The theme's --primary (near black) styles the default button.
  await expect(visitor.locator("#inc")).toHaveCSS("background-color", "oklch(0.205 0 0)");
  await visitor.locator("#inc").click();
  await expect(visitor.locator("#inc")).toHaveText("Clicked 1");
  await expect(visitor.getByText("6", { exact: true })).toBeVisible();
  await visitor.getByRole("button", { name: "Details" }).click();
  await expect(visitor.getByRole("dialog")).toContainText("A dialog from radix-ui.");
  expect(errors).toEqual([]);
});

// One site, redeployed: each sign-up counts against the auth rate limit.
test("a Mermaid diagram, or a lone .html, .md or .csv file, becomes the page", async ({ page, browser }) => {
  const { liveUrl, visitor, errors } = await deployLive(
    page,
    browser,
    "report.html",
    "<!doctype html><title>Report</title><h1>Quarterly report</h1>",
  );
  await visitor.goto(liveUrl);
  await expect(visitor.getByRole("heading", { name: "Quarterly report" })).toBeVisible();

  // Each redeploy replaces the site. Public HTML may be cached for a minute, so
  // poll the root with a fresh query until the new version shows.
  const redeploy = async (name: string, content: string, shows: () => Promise<void>) => {
    await page.getByRole("button", { name: "Deploy again" }).click();
    await chooseFile(page, name, content);
    await expect(page.getByText("Deployed and live.")).toBeVisible({ timeout: 90_000 });
    await expect(async () => {
      await visitor.goto(`${liveUrl}?v=${Date.now()}`);
      await shows();
    }).toPass({ timeout: 30_000 });
  };

  await redeploy("notes.md", "# Meeting notes\n\n- one\n- two\n", () =>
    expect(visitor.getByRole("heading", { name: "Meeting notes" })).toBeVisible({ timeout: 1_000 }),
  );
  await redeploy("people.csv", "name,city\nAda,London\nGrace,Arlington\n", () =>
    expect(visitor.getByRole("columnheader", { name: "city" })).toBeVisible({ timeout: 1_000 }),
  );
  await expect(visitor.getByRole("cell", { name: "Grace" })).toBeVisible();

  // A diagram is built into index.html + Mermaid, then drawn.
  await redeploy("flow.mmd", "graph TD\n  A[Plan] --> B{Ready?}\n  B -->|yes| C[Ship]\n", () =>
    expect(visitor.locator("pre.mermaid svg")).toBeVisible({ timeout: 10_000 }),
  );
  await expect(visitor.locator("pre.mermaid svg")).toContainText("Ship");
  expect(errors).toEqual([]);
});
