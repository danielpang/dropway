// SPDX-License-Identifier: FSL-1.1-Apache-2.0
import { chromium, type Browser, type BrowserContext, type Page } from "@playwright/test";
import { afterAll, afterEach, beforeAll, beforeEach } from "vitest";

/** Keep cold Chrome startup outside the security assertions' 20-second budget.
 * Each test still gets its own context, cookies, storage, and page.
 */
export function chromiumPage(executablePath: string): () => Page {
  let browser: Browser | undefined;
  let context: BrowserContext | undefined;
  let page: Page;

  beforeAll(async () => {
    browser = await chromium.launch({
      executablePath,
      headless: true,
      // Chrome 158 crashes (CHECK has_site_ in site_instance_impl.cc) when
      // DevTools attaches to a sandboxed srcdoc iframe given its own process.
      // Keeping such iframes in their parent's process avoids it; the sandbox
      // flags the tests assert (no scripts, no requests) are enforced either way.
      args: ["--no-sandbox", "--disable-features=IsolateSandboxedIframes"],
      timeout: 45_000,
    });
  }, 60_000);
  beforeEach(async () => {
    context = await browser!.newContext();
    page = await context.newPage();
    page.setDefaultNavigationTimeout(10_000);
  }, 30_000);
  afterEach(async () => {
    await context?.close();
    context = undefined;
  }, 15_000);
  afterAll(async () => {
    await browser?.close();
  }, 15_000);

  return () => page;
}
