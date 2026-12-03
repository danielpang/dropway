// SPDX-License-Identifier: FSL-1.1-Apache-2.0
//
// Golden-fixture parity test. Both this TypeScript suite and the Go suite
// (services/serve/internal/csvview/csvview_test.go) render the SHARED fixtures under
// testdata/csv/*.{csv,tsv} and assert the output matches the committed golden:
// <file>.html for the table body, and <file>.page.html (where present) for the whole
// viewer page. Because both ports check the same goldens, a drift in either parser
// or renderer fails CI. The goldens are regenerated from the Go side (`-update`).

import { existsSync, readFileSync, readdirSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

import {
  CSV_MAX_RENDER_ROWS,
  delimiterFor,
  isCsvPath,
  renderCsvPage,
  renderCsvTable,
} from "../src/csvview";

// testdata/csv lives at the repo root (shared with the Go suite); this test file
// sits three levels below it (edge/serving-worker/test).
const fixturesDir = fileURLToPath(new URL("../../../testdata/csv/", import.meta.url));

describe("csvview — golden fixtures (TS/Go parity)", () => {
  const cases = readdirSync(fixturesDir).filter((f) => isCsvPath(f));

  it("has fixtures to check, including at least one full-page golden", () => {
    expect(cases.length).toBeGreaterThan(0);
    expect(cases.some((f) => existsSync(`${fixturesDir}${f}.page.html`))).toBe(true);
  });

  for (const file of cases) {
    // Read as UTF-8 text, keeping any BOM (readFileSync does not strip it), the
    // same bytes the Go suite reads.
    const source = readFileSync(`${fixturesDir}${file}`, "utf8");

    it(`renders ${file} to its table golden`, () => {
      const want = readFileSync(`${fixturesDir}${file}.html`, "utf8");
      expect(renderCsvTable(source, delimiterFor(file), CSV_MAX_RENDER_ROWS)).toBe(want);
    });

    const pageGolden = `${fixturesDir}${file}.page.html`;
    if (existsSync(pageGolden)) {
      it(`renders ${file} to its full-page golden`, () => {
        expect(renderCsvPage(file, source)).toBe(readFileSync(pageGolden, "utf8"));
      });
    }
  }
});
