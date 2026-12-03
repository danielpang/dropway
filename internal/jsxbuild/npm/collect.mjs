// Prints the node_modules files a single-file JSX deploy can reach, one per line,
// relative to the install root given as argv[2]. update.sh packs exactly these.
//
// The list comes from esbuild's own metafile for an entry that imports every
// allowed specifier, built with the same NODE_ENV define the real build uses, so
// it holds the production files only. Every package.json is added too, because
// esbuild reads them to resolve imports and to honour "sideEffects": false.
import { createRequire } from "node:module";
import { readdirSync, statSync } from "node:fs";
import { join, relative } from "node:path";

const root = process.argv[2];
if (!root) throw new Error("usage: node collect.mjs <install-root>");
const require = createRequire(join(root, "package.json"));
const esbuild = require("esbuild");

// Keep in step with allowedImports in ../jsxbuild.go.
const specifiers = [
  "react",
  "react/jsx-runtime",
  "react-dom",
  "react-dom/client",
  "lucide-react",
  "recharts",
];

const result = await esbuild.build({
  stdin: {
    contents: specifiers.map((s, i) => `export * as m${i} from "${s}";`).join("\n"),
    resolveDir: root,
  },
  absWorkingDir: root,
  bundle: true,
  write: false,
  metafile: true,
  format: "esm",
  platform: "browser",
  define: { "process.env.NODE_ENV": '"production"' },
  logLevel: "error",
});

const files = new Set(
  Object.keys(result.metafile.inputs).filter((p) => p.startsWith("node_modules/")),
);
files.add("node_modules/@tailwindcss/browser/dist/index.global.js");

function walk(dir) {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (name === "esbuild" || name === "@esbuild" || name === ".bin") continue;
    if (statSync(p).isDirectory()) walk(p);
    else if (name === "package.json") files.add(relative(root, p));
  }
}
walk(join(root, "node_modules"));

process.stdout.write([...files].sort().join("\n") + "\n");
