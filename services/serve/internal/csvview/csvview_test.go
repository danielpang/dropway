// SPDX-License-Identifier: FSL-1.1-Apache-2.0
//
// Golden-fixture parity test. Both this Go suite and the TypeScript suite
// (edge/serving-worker/test/csvview.golden.test.ts) render the SHARED fixtures under
// testdata/csv/*.{csv,tsv} and assert the output matches the committed golden:
// <file>.html for the table body, and <file>.page.html (where present) for the
// whole viewer page. Because both ports check the same goldens, a drift in either
// parser or renderer fails CI.
//
// Regenerate the goldens after an intended change with:
//
//	go test ./services/serve/internal/csvview -run TestGoldenFixtures -update
//
// then run the Worker suite to confirm the TypeScript port still matches.
package csvview

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the testdata/csv golden files")

// fixturesDir is testdata/csv at the repo root (shared with the TS suite); this
// package sits four levels below it.
var fixturesDir = filepath.Join("..", "..", "..", "..", "testdata", "csv")

func TestGoldenFixtures(t *testing.T) {
	entries, err := os.ReadDir(fixturesDir)
	if err != nil {
		t.Fatal(err)
	}
	var inputs []string
	for _, e := range entries {
		if IsCSVPath(e.Name()) {
			inputs = append(inputs, e.Name())
		}
	}
	if len(inputs) == 0 {
		t.Fatalf("no fixtures found in %s", fixturesDir)
	}
	pages := 0
	for _, name := range inputs {
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(filepath.Join(fixturesDir, name))
			if err != nil {
				t.Fatal(err)
			}
			checkGolden(t, name+".html", RenderTable(string(src), DelimiterFor(name), MaxRenderRows), true)
			if checkGolden(t, name+".page.html", RenderCSVPage(name, string(src)), false) {
				pages++
			}
		})
	}
	if pages == 0 && !*update {
		t.Errorf("no full-page golden (*.page.html) found in %s", fixturesDir)
	}
}

// checkGolden compares got with the named golden (or rewrites it under -update).
// A missing golden fails when required, else is skipped; returns whether checked.
func checkGolden(t *testing.T, golden, got string, required bool) bool {
	t.Helper()
	path := filepath.Join(fixturesDir, golden)
	want, err := os.ReadFile(path)
	if *update && (required || err == nil) {
		if werr := os.WriteFile(path, []byte(got), 0o644); werr != nil {
			t.Fatal(werr)
		}
		return true
	}
	if err != nil {
		if required {
			t.Fatalf("missing golden %s: %v", golden, err)
		}
		return false
	}
	if got != string(want) {
		t.Errorf("%s mismatch:\n got: %q\nwant: %q", golden, got, want)
	}
	return true
}

func TestParse(t *testing.T) {
	cases := []struct {
		name  string
		src   string
		delim byte
		want  [][]string
	}{
		{"empty", "", ',', nil},
		{"only newlines", "\n\r\n\r", ',', nil},
		{"trailing newline adds no row", "a,b\n", ',', [][]string{{"a", "b"}}},
		{"no trailing newline", "a,b", ',', [][]string{{"a", "b"}}},
		{"crlf", "a\r\nb\r\n", ',', [][]string{{"a"}, {"b"}}},
		{"lone cr", "a\rb", ',', [][]string{{"a"}, {"b"}}},
		{"blank line skipped", "a\n\nb\n", ',', [][]string{{"a"}, {"b"}}},
		{"empty fields", ",\n", ',', [][]string{{"", ""}}},
		{"quoted empty line is a record", "\"\"\n", ',', [][]string{{""}}},
		{"doubled quote", `"a""b"`, ',', [][]string{{`a"b`}}},
		{"quoted delimiter + newline", "\"a,b\nc\",d", ',', [][]string{{"a,b\nc", "d"}}},
		{"quote mid-field is literal", `a"b,c`, ',', [][]string{{`a"b`, "c"}}},
		{"text after closing quote", `"ab"cd,e`, ',', [][]string{{"abcd", "e"}}},
		{"unterminated quote", "a,\"b\nc,d", ',', [][]string{{"a", "b\nc,d"}}},
		{"bom stripped", "\xEF\xBB\xBFa,b", ',', [][]string{{"a", "b"}}},
		{"tab delimiter", "a\tb,c", '\t', [][]string{{"a", "b,c"}}},
		{"spaces kept", " a , b ", ',', [][]string{{" a ", " b "}}},
		{"multibyte", "é,東\n", ',', [][]string{{"é", "東"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Parse(tc.src, tc.delim); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Parse(%q) = %q, want %q", tc.src, got, tc.want)
			}
		})
	}
}

// TestRenderTableTruncates pins the row cap + note. The TS suite asserts the
// identical string (csvview.test.ts).
func TestRenderTableTruncates(t *testing.T) {
	got := RenderTable("h\n1\n2\n3\n", ',', 2)
	want := `<p class="csv-meta">3 rows, 1 column</p>
<p class="csv-note">Showing the first 2 of 3 rows. <a href="?raw=1">Open the raw file</a> to see every row.</p>
<div class="csv-table-wrap">
<table>
<thead><tr><th>h</th></tr></thead>
<tbody>
<tr><td>1</td></tr>
<tr><td>2</td></tr>
</tbody>
</table>
</div>`
	if got != want {
		t.Errorf("RenderTable truncated:\n got: %q\nwant: %q", got, want)
	}
}

func TestRenderTableDefaultCap(t *testing.T) {
	var b strings.Builder
	b.WriteString("n\n")
	for i := 0; i < 1234; i++ {
		b.WriteString("x\n")
	}
	got := RenderTable(b.String(), ',', MaxRenderRows)
	if !strings.Contains(got, "Showing the first 1,000 of 1,234 rows.") {
		t.Errorf("missing truncation note; got prefix %q", got[:200])
	}
	if n := strings.Count(got, "<tr><td>"); n != MaxRenderRows {
		t.Errorf("rendered %d rows, want %d", n, MaxRenderRows)
	}
}

func TestFormatCount(t *testing.T) {
	for n, want := range map[int]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 12345: "12,345", 1234567: "1,234,567"} {
		if got := formatCount(n); got != want {
			t.Errorf("formatCount(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestIsCSVPathAndDelimiter(t *testing.T) {
	for path, want := range map[string]bool{"a.csv": true, "B.CSV": true, "x/y.tsv": true, "a.Tsv": true, "a.txt": false, "csv": false, "a.csv.gz": false} {
		if got := IsCSVPath(path); got != want {
			t.Errorf("IsCSVPath(%q) = %v, want %v", path, got, want)
		}
	}
	if DelimiterFor("a.TSV") != '\t' || DelimiterFor("a.csv") != ',' {
		t.Error("DelimiterFor mismatch")
	}
}

func TestRenderCSVPageEscapesNameAndSource(t *testing.T) {
	page := RenderCSVPage(`dir/<x>.csv`, "a\n<b>\n")
	for _, want := range []string{
		"<title>&lt;x&gt;.csv</title>",
		`<pre id="csv-raw" hidden>a` + "\n" + `&lt;b&gt;` + "\n</pre>",
		"<td>&lt;b&gt;</td>",
		`id="csv-toggle"`,
		`id="csv-copy"`,
		`href="?raw=1"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(page, "<b>") {
		t.Error("unescaped tenant markup in page")
	}
}
