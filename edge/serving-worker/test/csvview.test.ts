// SPDX-License-Identifier: FSL-1.1-Apache-2.0
//
// Unit tests for the CSV/TSV parser + viewer. The parser cases mirror the Go
// TestParse table (services/serve/internal/csvview/csvview_test.go) case for case.

import { describe, expect, it } from "vitest";

import {
  CSV_MAX_RENDER_ROWS,
  delimiterFor,
  isCsvPath,
  parseDelimited,
  renderCsvPage,
  renderCsvTable,
} from "../src/csvview";

describe("parseDelimited", () => {
  const cases: Array<[string, string, string, string[][]]> = [
    ["empty", "", ",", []],
    ["only newlines", "\n\r\n\r", ",", []],
    ["trailing newline adds no row", "a,b\n", ",", [["a", "b"]]],
    ["no trailing newline", "a,b", ",", [["a", "b"]]],
    ["crlf", "a\r\nb\r\n", ",", [["a"], ["b"]]],
    ["lone cr", "a\rb", ",", [["a"], ["b"]]],
    ["blank line skipped", "a\n\nb\n", ",", [["a"], ["b"]]],
    ["empty fields", ",\n", ",", [["", ""]]],
    ["quoted empty line is a record", '""\n', ",", [[""]]],
    ["doubled quote", '"a""b"', ",", [['a"b']]],
    ["quoted delimiter + newline", '"a,b\nc",d', ",", [["a,b\nc", "d"]]],
    ["quote mid-field is literal", 'a"b,c', ",", [['a"b', "c"]]],
    ["text after closing quote", '"ab"cd,e', ",", [["abcd", "e"]]],
    ["unterminated quote", 'a,"b\nc,d', ",", [["a", "b\nc,d"]]],
    ["bom stripped", "﻿a,b", ",", [["a", "b"]]],
    ["tab delimiter", "a\tb,c", "\t", [["a", "b,c"]]],
    ["spaces kept", " a , b ", ",", [[" a ", " b "]]],
    ["multibyte", "é,東\n", ",", [["é", "東"]]],
  ];
  for (const [name, src, delim, want] of cases) {
    it(name, () => {
      expect(parseDelimited(src, delim)).toEqual(want);
    });
  }
});

describe("renderCsvTable", () => {
  it("caps rendered rows with a note + raw link (same string as the Go test)", () => {
    expect(renderCsvTable("h\n1\n2\n3\n", ",", 2)).toBe(
      `<p class="csv-meta">3 rows, 1 column</p>
<p class="csv-note">Showing the first 2 of 3 rows. <a href="?raw=1">Open the raw file</a> to see every row.</p>
<div class="csv-table-wrap">
<table>
<thead><tr><th>h</th></tr></thead>
<tbody>
<tr><td>1</td></tr>
<tr><td>2</td></tr>
</tbody>
</table>
</div>`,
    );
  });

  it("applies the default cap of CSV_MAX_RENDER_ROWS data rows", () => {
    const src = `n\n${"x\n".repeat(1234)}`;
    const out = renderCsvTable(src, ",", CSV_MAX_RENDER_ROWS);
    expect(out).toContain("Showing the first 1,000 of 1,234 rows.");
    expect(out.split("<tr><td>").length - 1).toBe(CSV_MAX_RENDER_ROWS);
  });
});

describe("isCsvPath / delimiterFor", () => {
  it("matches .csv/.tsv case-insensitively", () => {
    expect(isCsvPath("a.csv")).toBe(true);
    expect(isCsvPath("B.CSV")).toBe(true);
    expect(isCsvPath("x/y.tsv")).toBe(true);
    expect(isCsvPath("a.Tsv")).toBe(true);
    expect(isCsvPath("a.txt")).toBe(false);
    expect(isCsvPath("csv")).toBe(false);
    expect(isCsvPath("a.csv.gz")).toBe(false);
    expect(delimiterFor("a.TSV")).toBe("\t");
    expect(delimiterFor("a.csv")).toBe(",");
  });
});

describe("renderCsvPage", () => {
  it("escapes the file name, cells and raw source", () => {
    const page = renderCsvPage("dir/<x>.csv", "a\n<b>\n");
    expect(page).toContain("<title>&lt;x&gt;.csv</title>");
    expect(page).toContain('<pre id="csv-raw" hidden>a\n&lt;b&gt;\n</pre>');
    expect(page).toContain("<td>&lt;b&gt;</td>");
    expect(page).toContain('id="csv-toggle"');
    expect(page).toContain('id="csv-copy"');
    expect(page).toContain('href="?raw=1"');
    expect(page).not.toContain("<b>");
  });
});
