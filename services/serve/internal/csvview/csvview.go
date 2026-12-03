// SPDX-License-Identifier: FSL-1.1-Apache-2.0
//
// Package csvview is the Go port of the serving Worker's CSV/TSV viewer
// (edge/serving-worker/src/csvview.ts). It mirrors the Markdown viewer
// (internal/markdown): when a request resolves to a .csv/.tsv blob, serve.go
// renders this self-contained HTML page instead of streaming the raw bytes, which
// a browser would show as plain text or download. The page shows the data as a
// table (first row as the header) with a row count; a toggle flips to the raw
// source, a button copies it, and a `?raw` link fetches the original bytes.
//
// The parser is hand-written (NOT encoding/csv, whose lenient/strict quote rules,
// blank-line skipping and field-count checks differ from anything the TypeScript
// side would do) so both ports share one exact definition:
//
//   - The delimiter is ',' for .csv and '\t' for .tsv.
//   - A field that STARTS with '"' is quoted: it runs to the next lone '"', a
//     doubled '""' inside it is one literal '"', and it may contain delimiters,
//     CR and LF. Characters after the closing quote (before the next delimiter or
//     line end) are appended literally. A '"' anywhere else is a literal char.
//   - A record ends at LF, CRLF or a lone CR (outside quotes).
//   - An empty line produces no record, so a trailing newline adds no empty row
//     (a line holding only `""` is a real record with one empty field).
//   - A leading UTF-8 BOM is stripped.
//   - An unterminated quoted field consumes the rest of the input.
//   - Ragged rows are allowed. The table is as wide as its widest row (header or
//     shown data row); every shorter row, the header included, is padded with
//     empty cells to that width, so extra cells are rendered, never dropped.
//
// PARITY: the golden suite (csvview_test.go + csvview.golden.test.ts) renders the
// shared testdata/csv fixtures on both sides against the same committed HTML.
//
// SECURITY: every cell (and the file name and raw source) is tenant content and
// is HTML-escaped before it is placed in the page; no cell value is ever
// interpreted as markup or a URL.
package csvview

import (
	"strconv"
	"strings"

	"github.com/danielpang/dropway/services/serve/internal/servehttp"
)

// MaxRenderRows is the number of DATA rows (after the header) rendered into the
// table. Larger files show the first MaxRenderRows with a note and a link to the
// raw file, which keeps the page (and the browser's DOM) a sane size. Mirrors
// csvview.ts CSV_MAX_RENDER_ROWS.
const MaxRenderRows = 1000

// htmlEscaper matches csvview.ts esc() (and markdown's) exactly.
var htmlEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&quot;",
	"'", "&#39;",
)

func esc(s string) string { return htmlEscaper.Replace(s) }

// IsCSVPath reports whether a served path is a delimited-text table we render
// (.csv / .tsv, case-insensitive). Mirrors isCsvPath.
func IsCSVPath(path string) bool {
	ext := servehttp.ExtensionOf(path)
	return ext == "csv" || ext == "tsv"
}

// DelimiterFor returns the field delimiter for a path: tab for .tsv, comma
// otherwise. Mirrors delimiterFor.
func DelimiterFor(path string) byte {
	if servehttp.ExtensionOf(path) == "tsv" {
		return '\t'
	}
	return ','
}

// utf8BOM is the UTF-8 encoding of U+FEFF.
const utf8BOM = "\xEF\xBB\xBF"

// Parse splits delimited text into records using the rules in the package doc.
// It works on bytes: every structural character (delimiter, quote, CR, LF) is
// ASCII, so multi-byte UTF-8 sequences pass through fields untouched — the same
// fields the TS port produces by scanning UTF-16 code units. Mirrors parseDelimited.
func Parse(source string, delim byte) [][]string {
	s := strings.TrimPrefix(source, utf8BOM)
	var records [][]string
	var record []string
	var field strings.Builder
	inQuotes := false
	atFieldStart := true
	started := false // the current record has consumed at least one character

	endRecord := func() {
		if started {
			record = append(record, field.String())
			records = append(records, record)
		}
		record = nil
		field.Reset()
		atFieldStart = true
		started = false
	}

	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if inQuotes {
			if c == '"' {
				if i+1 < n && s[i+1] == '"' {
					field.WriteByte('"')
					i += 2
					continue
				}
				inQuotes = false
				i++
				continue
			}
			field.WriteByte(c)
			i++
			continue
		}
		switch {
		case c == '"' && atFieldStart:
			inQuotes = true
			atFieldStart = false
			started = true
			i++
		case c == delim:
			record = append(record, field.String())
			field.Reset()
			atFieldStart = true
			started = true
			i++
		case c == '\r' || c == '\n':
			endRecord()
			if c == '\r' && i+1 < n && s[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
		default:
			field.WriteByte(c)
			atFieldStart = false
			started = true
			i++
		}
	}
	endRecord()
	return records
}

// formatCount renders a non-negative count with ',' thousands separators
// (1234567 → "1,234,567"), identically to csvview.ts formatCount (which avoids
// toLocaleString so the output never depends on the runtime's locale).
func formatCount(n int) string {
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	lead := len(s) % 3
	if lead > 0 {
		b.WriteString(s[:lead])
	}
	for i := lead; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// plural returns "1 row" / "2 rows" style text with a formatted count.
func plural(n int, one, many string) string {
	if n == 1 {
		return formatCount(n) + " " + one
	}
	return formatCount(n) + " " + many
}

// RenderTable renders the viewer body for delimited source: a summary line (data
// row + column counts), a truncation note when more than maxRows data rows
// exist, and the table itself. Mirrors renderCsvTable.
func RenderTable(source string, delim byte, maxRows int) string {
	records := Parse(source, delim)
	if len(records) == 0 {
		return `<p class="csv-meta">This file is empty.</p>`
	}
	header := records[0]
	rows := records[1:]
	total := len(rows)
	shown := rows
	if maxRows >= 0 && len(shown) > maxRows {
		shown = shown[:maxRows]
	}
	width := len(header)
	for _, r := range shown {
		if len(r) > width {
			width = len(r)
		}
	}

	var b strings.Builder
	b.WriteString(`<p class="csv-meta">` + plural(total, "row", "rows") + `, ` + plural(width, "column", "columns") + "</p>\n")
	if len(shown) < total {
		b.WriteString(`<p class="csv-note">Showing the first ` + formatCount(len(shown)) + ` of ` + formatCount(total) +
			` rows. <a href="?raw=1">Open the raw file</a> to see every row.</p>` + "\n")
	}
	b.WriteString("<div class=\"csv-table-wrap\">\n<table>\n<thead><tr>")
	writeCells(&b, "th", header, width)
	b.WriteString("</tr></thead>\n<tbody>\n")
	for _, r := range shown {
		b.WriteString("<tr>")
		writeCells(&b, "td", r, width)
		b.WriteString("</tr>\n")
	}
	b.WriteString("</tbody>\n</table>\n</div>")
	return b.String()
}

// writeCells writes one row's cells (escaped), padded with empty cells to width.
func writeCells(b *strings.Builder, tag string, cells []string, width int) {
	for i := 0; i < width; i++ {
		v := ""
		if i < len(cells) {
			v = cells[i]
		}
		b.WriteString("<" + tag + ">" + esc(v) + "</" + tag + ">")
	}
}

// baseName returns the final path segment (basename) for the page title/header.
// Mirrors baseName.
func baseName(path string) string {
	trimmed := strings.TrimRight(path, "/")
	if i := strings.LastIndex(trimmed, "/"); i != -1 {
		seg := trimmed[i+1:]
		if seg != "" {
			return seg
		}
	}
	return trimmed
}

// viewerScript is the inline toggle + copy-to-clipboard script, the Markdown
// viewer's script with this page's element ids. Kept identical to csvview.ts
// VIEWER_SCRIPT. The content CSP permits it via script-src 'unsafe-inline'.
const viewerScript = `(function(){
  var raw=document.getElementById('csv-raw');
  var rendered=document.getElementById('csv-rendered');
  var toggle=document.getElementById('csv-toggle');
  var copy=document.getElementById('csv-copy');
  var showingRaw=false;
  toggle.addEventListener('click',function(){
    showingRaw=!showingRaw;
    raw.hidden=!showingRaw;
    rendered.hidden=showingRaw;
    toggle.textContent=showingRaw?'View table':'View raw';
  });
  copy.addEventListener('click',function(){
    var text=raw.textContent||'';
    function done(){var t=copy.textContent;copy.textContent='Copied!';setTimeout(function(){copy.textContent=t;},1500);}
    if(navigator.clipboard&&navigator.clipboard.writeText){
      navigator.clipboard.writeText(text).then(done,fallback);
    }else{fallback();}
    function fallback(){
      var ta=document.createElement('textarea');ta.value=text;ta.style.position='fixed';ta.style.opacity='0';
      document.body.appendChild(ta);ta.focus();ta.select();
      try{document.execCommand('copy');done();}catch(e){}
      document.body.removeChild(ta);
    }
  });
})();`

// RenderCSVPage renders a complete, self-contained HTML page for a CSV/TSV file:
// the Markdown viewer's sticky toolbar (file name + Raw toggle + Copy + raw link),
// the table, and the raw source in a hidden <pre>. Inline styles + one inline
// script only; every piece of tenant content is escaped. Mirrors renderCsvPage.
func RenderCSVPage(path, source string) string {
	name := esc(baseName(path))
	// The raw pane drops a leading BOM too: the Worker reads the blob with
	// Response.text(), whose UTF-8 decode already strips it, so both pages match.
	source = strings.TrimPrefix(source, utf8BOM)
	table := RenderTable(source, DelimiterFor(path), MaxRenderRows)
	return `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>` + name + `</title>
<style>
:root { color-scheme: light dark; }
* { box-sizing: border-box; }
body { font: 16px/1.6 -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif; margin: 0; background: #fafafa; color: #1a1a1a; }
header { position: sticky; top: 0; z-index: 10; display: flex; align-items: center; gap: 0.75rem; min-height: 3.4rem; padding: 0.6rem 1.25rem; background: rgba(250,250,250,0.85); backdrop-filter: saturate(1.8) blur(8px); border-bottom: 1px solid #e3e3e3; }
header a.brand { display: inline-flex; align-items: center; gap: 0.45rem; text-decoration: none; color: inherit; font-size: 0.9rem; font-weight: 700; white-space: nowrap; }
header a.brand svg { width: 1.3rem; height: 1.3rem; display: block; }
header a.brand svg .c { fill: #5647e1; }
header a.brand svg .f { fill: #ffffff; }
header .sep { color: #c4c4c4; }
header .name { font-size: 0.85rem; font-weight: 500; color: #555; word-break: break-all; margin-right: auto; }
header button { font: inherit; font-size: 0.82rem; font-weight: 500; cursor: pointer; padding: 0.35rem 0.7rem; border: 1px solid #d4d4d4; border-radius: 0.4rem; background: #fff; color: #1a1a1a; }
header button:hover { background: #f0f0f0; }
header a.raw { font-size: 0.82rem; font-weight: 500; text-decoration: none; color: #1a56db; white-space: nowrap; }
header a.raw:hover { text-decoration: underline; }
main { max-width: 1200px; margin: 0 auto; padding: 2rem 1.25rem 4rem; }
.csv-meta { margin: 0 0 0.75rem; font-size: 0.85rem; color: #555; }
.csv-note { margin: 0 0 0.75rem; padding: 0.5rem 0.75rem; font-size: 0.85rem; background: #fff8e1; border: 1px solid #f0e0a8; border-radius: 0.4rem; }
.csv-note a { color: #1a56db; }
.csv-table-wrap { width: fit-content; max-width: 100%; overflow: auto; max-height: calc(100vh - 9rem); border: 1px solid #e3e3e3; border-radius: 0.5rem; background: #fff; }
table { border-collapse: collapse; font-size: 0.85rem; line-height: 1.45; }
th, td { padding: 0.35rem 0.7rem; border-bottom: 1px solid #ececec; border-right: 1px solid #ececec; text-align: left; vertical-align: top; white-space: pre-wrap; min-width: 4rem; max-width: 32rem; overflow-wrap: anywhere; }
th { position: sticky; top: 0; background: #f4f4f5; font-weight: 600; }
tbody tr:nth-child(even) td { background: #fafafa; }
#csv-raw { white-space: pre-wrap; word-break: break-word; font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.875rem; line-height: 1.5; background: #f4f4f5; padding: 1rem; border-radius: 0.5rem; overflow: auto; }
@media (prefers-color-scheme: dark) {
  body { background: #16181c; color: #e6e6e6; }
  header { background: rgba(22,24,28,0.85); border-bottom-color: #2a2d34; }
  header a.brand svg .c { fill: #ffffff; }
  header a.brand svg .f { fill: #5647e1; }
  header button { background: #1f2228; border-color: #34383f; color: #e6e6e6; }
  header button:hover { background: #2a2d34; }
  header .sep { color: #41454d; }
  header .name, .csv-meta { color: #9aa0a8; }
  header a.raw, .csv-note a { color: #6ea8ff; }
  .csv-note { background: #2a2618; border-color: #4a4128; }
  .csv-table-wrap { background: #16181c; border-color: #2a2d34; }
  th, td { border-color: #2a2d34; }
  th, #csv-raw { background: #1f2228; }
  tbody tr:nth-child(even) td { background: #1b1d22; }
}
</style>
</head>
<body>
<header>
<a class="brand" href="https://dropway.dev" target="_blank" rel="noopener noreferrer">
<svg viewBox="0 0 100 100" aria-hidden="true"><rect class="c" x="32" y="4.5" width="60" height="69" rx="10.5" opacity=".3"></rect><rect class="c" x="20" y="16.5" width="60" height="69" rx="10.5" opacity=".6"></rect><path class="c" d="M18.5 28.5 H50 L68 46.5 V87 A10.5 10.5 0 0 1 57.5 97.5 H18.5 A10.5 10.5 0 0 1 8 87 V39 A10.5 10.5 0 0 1 18.5 28.5 Z"></path><path class="f" opacity=".5" d="M50 28.5 V40.5 A6 6 0 0 0 56 46.5 H68 Z"></path></svg>
<span>Dropway</span>
</a>
<span class="sep">/</span>
<span class="name">` + name + `</span>
<button type="button" id="csv-toggle">View raw</button>
<button type="button" id="csv-copy">Copy</button>
<a class="raw" href="?raw=1" title="Open the original file — append ?raw to the URL">Open raw ↗</a>
</header>
<main>
<section id="csv-rendered">
` + table + `
</section>
<pre id="csv-raw" hidden>` + esc(source) + `</pre>
</main>
<script>` + viewerScript + `</script>
</body>
</html>
`
}
