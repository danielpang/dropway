// SPDX-License-Identifier: FSL-1.1-Apache-2.0

package jsxbuild

import (
	"bytes"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const counterJSX = `import { useState } from "react";
import { Heart } from "lucide-react";

export default function App() {
  const [n, setN] = useState(0);
  return (
    <button className="p-4 text-rose-600" onClick={() => setN(n + 1)}>
      <Heart /> {n}
    </button>
  );
}
`

func mustBuild(t *testing.T, name, src string) map[string]File {
	t.Helper()
	files, err := Build(name, []byte(src))
	if err != nil {
		t.Fatalf("Build(%s): %v", name, err)
	}
	out := map[string]File{}
	for _, f := range files {
		out[f.Path] = f
	}
	return out
}

func appFile(t *testing.T, files map[string]File) File {
	t.Helper()
	for p, f := range files {
		if strings.HasPrefix(p, "assets/app-") {
			return f
		}
	}
	t.Fatalf("no assets/app-*.js in %v", keys(files))
	return File{}
}

func keys(m map[string]File) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestBuildProducesSite(t *testing.T) {
	files := mustBuild(t, "Counter.jsx", counterJSX)
	if len(files) != 4 {
		t.Fatalf("got files %v, want index.html, app, tailwind and source", keys(files))
	}

	src, ok := files["Counter.jsx"]
	if !ok || string(src.Data) != counterJSX || src.ContentType != "text/plain; charset=utf-8" {
		t.Errorf("source file not kept as text: %+v", src.ContentType)
	}

	index := files["index.html"]
	if index.ContentType != "text/html; charset=utf-8" {
		t.Errorf("index content type = %q", index.ContentType)
	}
	app := appFile(t, files)
	var tw File
	for p, f := range files {
		if strings.HasPrefix(p, "assets/tailwind-") {
			tw = f
		}
	}
	for _, ref := range []string{`<script type="module" src="./` + app.Path + `">`, `<script src="./` + tw.Path + `">`, `<div id="root">`, "<title>Counter</title>"} {
		if !bytes.Contains(index.Data, []byte(ref)) {
			t.Errorf("index.html missing %q:\n%s", ref, index.Data)
		}
	}
	if app.ContentType != "text/javascript; charset=utf-8" || tw.ContentType != app.ContentType {
		t.Errorf("asset content types: app %q, tailwind %q", app.ContentType, tw.ContentType)
	}
	if !regexp.MustCompile(`^assets/app-[0-9a-f]{12}\.js$`).MatchString(app.Path) {
		t.Errorf("app path %q is not content-hashed", app.Path)
	}
}

func TestBuildTreeShakesVendorPackages(t *testing.T) {
	app := appFile(t, mustBuild(t, "App.jsx", counterJSX))
	// React + react-dom are ~190 KB minified; all of lucide-react is ~900 KB.
	if n := len(app.Data); n > 300<<10 {
		t.Errorf("bundle is %d KiB; lucide-react was not tree-shaken", n>>10)
	}
	if bytes.Contains(app.Data, []byte(`"alarm-clock"`)) {
		t.Error("bundle contains an icon the component never imported")
	}
}

func TestBuildRechartsAndTSX(t *testing.T) {
	src := `import { LineChart, Line, XAxis, YAxis, Tooltip } from "recharts";
import type { ReactElement } from "react";

type Point = { x: number; y: number };
const data: Point[] = [{ x: 1, y: 2 }, { x: 2, y: 5 }];

export default function Chart(): ReactElement {
  return (
    <LineChart width={320} height={200} data={data}>
      <XAxis dataKey="x" /><YAxis /><Tooltip /><Line dataKey="y" />
    </LineChart>
  );
}
`
	app := appFile(t, mustBuild(t, "chart.tsx", src))
	if len(app.Data) < 200<<10 {
		t.Errorf("bundle is only %d KiB; recharts does not look bundled", len(app.Data)>>10)
	}
}

func TestBuildIsDeterministic(t *testing.T) {
	a := mustBuild(t, "App.jsx", counterJSX)
	b := mustBuild(t, "App.jsx", counterJSX)
	for p, f := range a {
		if !bytes.Equal(f.Data, b[p].Data) {
			t.Errorf("%s differs between two builds of the same source", p)
		}
	}
}

func TestBuildSelfMountingFile(t *testing.T) {
	src := `import { createRoot } from "react-dom/client";
function Page() { return <h1>Hi</h1>; }
createRoot(document.getElementById("root")).render(<Page />);
`
	mustBuild(t, "page.jsx", src)
}

func TestBuildErrors(t *testing.T) {
	cases := []struct {
		name, file, src string
		want            string
	}{
		{"not a component file", "App.js", counterJSX, "not a .jsx or .tsx file"},
		{"empty", "App.jsx", "", "is empty"},
		{"bad name", "<App>.jsx", counterJSX, "rename"},
		{"syntax error", "App.jsx", "export default function App() {\n  return <div></span>;\n}\n", "App.jsx:2:"},
		{"no default export", "App.jsx", "export function App() { return <p/>; }\n", "no default export"},
		{"disallowed package", "App.jsx", "import _ from \"lodash\";\nexport default () => <p>{_.x}</p>;\n", `cannot import "lodash"`},
		{"relative import", "App.jsx", "import x from \"./util\";\nexport default () => <p>{x}</p>;\n", "single-file build has no other files"},
		{"internal module", "App.jsx", "import { mount } from \"dropway:runtime\";\nexport default () => <p>{String(mount)}</p>;\n", "not an importable package"},
		{"url import", "App.jsx", "import x from \"https://esm.sh/lodash\";\nexport default () => <p>{x}</p>;\n", "cannot import"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Build(tc.file, []byte(tc.src))
			var be *Error
			if !errors.As(err, &be) {
				t.Fatalf("err = %v, want *Error", err)
			}
			if !strings.Contains(be.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", be.Error(), tc.want)
			}
		})
	}
}

func TestBuildErrorNamesTheFileAndLine(t *testing.T) {
	_, err := Build("Widget.jsx", []byte("import x from \"left-pad\";\nexport default () => <p>{x}</p>;\n"))
	if err == nil || !strings.HasPrefix(err.Error(), "Widget.jsx:1:") {
		t.Errorf("err = %v, want it located at Widget.jsx:1", err)
	}
}

func TestBuildRejectsOversizedSource(t *testing.T) {
	src := counterJSX + "//" + strings.Repeat("x", MaxSourceBytes)
	_, err := Build("App.jsx", []byte(src))
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("err = %v, want a size-limit error", err)
	}
}

func TestBuildUsesBaseName(t *testing.T) {
	files := mustBuild(t, "src/components/App.jsx", counterJSX)
	if _, ok := files["App.jsx"]; !ok {
		t.Errorf("source kept as %v, want App.jsx at the root", keys(files))
	}
}

// A default-export component whose text merely mentions createRoot (a comment)
// is still mounted: the bundle must include the runtime's mount call.
func TestBuildMountsDefaultExportDespiteCreateRootInComment(t *testing.T) {
	plain := appFile(t, mustBuild(t, "App.jsx", "export default function App() { return <p>hi</p>; }\n"))
	commented := appFile(t, mustBuild(t, "App.jsx", "// do not call createRoot() here\nexport default function App() { return <p>hi</p>; }\n"))
	if len(commented.Data) != len(plain.Data) {
		t.Errorf("bundle sizes differ (%d vs %d): the comment changed whether the component is mounted", len(commented.Data), len(plain.Data))
	}
}

func TestBuildNoExportAndOnlyACommentIsAnError(t *testing.T) {
	_, err := Build("App.jsx", []byte("// createRoot(document.body)\nfunction App() { return <p/>; }\n"))
	if err == nil || !strings.Contains(err.Error(), "no default export") {
		t.Errorf("err = %v, want a no-default-export error", err)
	}
}

func TestBuildRecoversFromPrunedVendorPackage(t *testing.T) {
	dir, err := vendorRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir + "/node_modules/react"); err != nil {
		t.Fatal(err)
	}
	mustBuild(t, "App.jsx", counterJSX)
}

func TestBuildRecoversFromRemovedVendorDir(t *testing.T) {
	mustBuild(t, "App.jsx", counterJSX)
	Cleanup()
	mustBuild(t, "App.jsx", counterJSX)
	dir, err := vendorRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	mustBuild(t, "App.jsx", counterJSX)
}

func TestMain(m *testing.M) {
	code := m.Run()
	Cleanup()
	os.Exit(code)
}

func TestIsSource(t *testing.T) {
	for p, want := range map[string]bool{"App.jsx": true, "a/B.TSX": true, "x.js": false, "index.html": false, "jsx": false} {
		if got := IsSource(p); got != want {
			t.Errorf("IsSource(%q) = %v, want %v", p, got, want)
		}
	}
}

// The vendor archive is packed from the specifier list in collect.mjs; a package
// allowed here but missing there would fail every build that imports it.
func TestCollectorListsAllowedImports(t *testing.T) {
	src, err := os.ReadFile("npm/collect.mjs")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)const specifiers = \[(.*?)\];`).FindSubmatch(src)
	if block == nil {
		t.Fatal("specifiers list not found in collect.mjs")
	}
	var got []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(block[1], -1) {
		got = append(got, string(m[1]))
	}
	slices.Sort(got)
	if want := AllowedImports(); !slices.Equal(got, want) {
		t.Errorf("collect.mjs specifiers = %v, allowedImports = %v", got, want)
	}
}
