<!-- SPDX-License-Identifier: FSL-1.1-Apache-2.0 -->

# Single-file deploys

You can deploy one file and get a live page. What happens depends on the file:

| File | What visitors see | When it happens |
|---|---|---|
| `.jsx`, `.tsx` | The React component, compiled and bundled | At deploy time |
| `.mmd` | The Mermaid diagram, drawn | At deploy time |
| `.html`, `.htm` (any name) | The page itself | When the page is served |
| `.md`, `.mdx` | The formatted Markdown | When the page is served |
| `.csv`, `.tsv` | A table | When the page is served |

Components and diagrams are built when you deploy, so visitors get ready-to-run files
and the page loads nothing from a third-party CDN. The other types are deployed as
uploaded, and the content server shows them at the site root. Sites deployed before
this change benefit without a redeploy.

## How to deploy one

| Where | How |
|---|---|
| Dashboard | Drop the file on a site's deploy area, or use **Choose a file**. |
| CLI | `dropway deploy App.jsx --site-id <id> --send` (any single file works the same way) |
| MCP | Call `deploy_site` with exactly one file. |
| API | For `.jsx`, `.tsx` and `.mmd`: `POST /v1/sites/{id}/builds/jsx`, then deploy the returned files as usual. Deploy any other file as is. |

A component error stops the deploy and returns the compiler's message, for example
`App.jsx:12:5: cannot import "left-pad"`.

## A lone page (.html, .md, .csv, .tsv)

When a deploy holds exactly one file and it is HTML, Markdown or CSV/TSV, the site
root (`/`) serves it. You do not need to name it `index.html`. The file's own URL
(`/report.html`) keeps working too.

- **HTML** is served as itself.
- **Markdown** goes through the existing Markdown viewer.
- **CSV and TSV** go through a table viewer. The first row is the header. The page
  includes a toggle to the raw text and a copy button.
- **Raw text.** Add `?raw` to a Markdown or CSV URL to get the original bytes.
  Files over 1 MiB are always sent raw.
- **Other cases.** A deploy with two or more files, or one file of another type (an
  image, say), keeps the file listing at the root. A `404.html` in the deploy also
  turns the rule off.

CSV and TSV files in a folder deploy also open in the table viewer when their URL is
visited.

## A React component (.jsx, .tsx)

- **Rendering.** The file's `export default` component renders into the page. A file
  with no default export can mount itself instead by calling
  `createRoot(document.getElementById("root"))`.
- **Imports.** Only these packages can be imported, at the pinned versions in
  [`internal/sitebuild/npm/package.json`](../internal/sitebuild/npm/package.json):

  | Import | Version |
  |---|---|
  | `react`, `react/jsx-runtime`, `react-dom`, `react-dom/client` | 19.3.1 |
  | `lucide-react` | 1.87.0 |
  | `recharts` | 3.11.3 |
  | `lodash` | 4.18.1 |
  | `d3` | 7.9.2 |
  | `three`, `three/addons/controls/OrbitControls.js` (or `three/examples/jsm/...`) | 0.187.0 |
  | `mathjs` | 15.3.0 |
  | `papaparse` | 5.7.1 |
  | `chart.js`, `chart.js/auto` | 4.6.2 |
  | `framer-motion` | 14.14.0 |
  | `@/components/ui/<name>`, `@/lib/utils` | shadcn/ui, see below |

  Anything else fails the build. That includes other npm packages, other `@/` paths,
  relative imports and URLs. `xlsx` (SheetJS) is not offered: the npm release has
  known vulnerabilities, and fixed versions are published only on SheetJS's own CDN.
- **shadcn/ui.** Components written against shadcn/ui import as usual, for example
  `import { Button } from "@/components/ui/button"` and
  `import { cn } from "@/lib/utils"`.
  - **Available:** accordion, alert, avatar, badge, button, card, checkbox, dialog,
    dropdown-menu, input, label, popover, progress, radio-group, scroll-area, select,
    separator, skeleton, slider, switch, table, tabs, textarea, toggle and tooltip.
  - **Where they live:** [`internal/sitebuild/ui`](../internal/sitebuild/ui). They
    follow shadcn/ui's API, are built on `radix-ui`, `class-variance-authority`,
    `clsx` and `tailwind-merge`, and carry shadcn/ui's MIT notice.
  - **Theme:** a page that imports them gets shadcn's neutral theme as CSS variables.
    Put `className="dark"` on a wrapper to switch it to the dark palette.
- **Styling.** Tailwind utility classes work: the page ships Tailwind's browser build
  (4.3.5).
- **TypeScript.** `.tsx` files have their types stripped. Nothing is type-checked.
- **Size.** The source can be at most 512 KiB.

| File | Contents |
|---|---|
| `index.html` | The page. It loads Tailwind, then the app. |
| `assets/app-<hash>.js` | The component, bundled with only the parts of each package it uses. |
| `assets/tailwind-<hash>.js` | Tailwind's browser build. Identical across deploys, so it uploads once per org. |
| `<the source file>` | Your file, unchanged, served as text so the deploy can be read, downloaded and edited. |

If the component throws while loading or rendering, the page shows the error in place
of a blank screen.

## A Mermaid diagram (.mmd)

The file holds one diagram in Mermaid syntax (for example, starting `graph TD`).

- **Build.** The page holds the diagram text, escaped, plus Mermaid 12.4.1, which
  draws it in the browser with `securityLevel: "strict"`.
- **Syntax errors** do not fail the deploy. The page shows the diagram's source and
  Mermaid's error message.

| File | Contents |
|---|---|
| `index.html` | The page, holding the diagram text. |
| `assets/mermaid-<hash>.js` | Mermaid, prebuilt (about 5.6 MB, 1.6 MB gzipped). Identical across deploys, so it uploads once per org. |
| `<the source file>` | Your file, unchanged. |

## How builds work

[`internal/sitebuild`](../internal/sitebuild) runs esbuild's Go API. The packages
above are packed into `internal/sitebuild/npm/vendor.tar.gz` and embedded in the
binary. Only the production files esbuild needs are packed, along with a prebuilt
Mermaid bundle; the archive is about 4.4 MB.

On a process's first build, the archive and the shadcn/ui components are unpacked to
a private temp directory, so builds need no network. esbuild then tree-shakes each
package using its `"sideEffects": false` metadata. For example, a page that uses two
lucide icons ships two icons, not about 900 KB of them.

The CLI calls the package in-process, on the user's own machine. The dashboard and
the MCP server call the API endpoint, so every server-side build goes through one
place. The endpoint is site-scoped, needs permission to deploy to the site, and is
rate limited per user. It stores nothing; its response lists the files inline
(`SiteFilePayload`, the same shape as a site download). Its path still ends in
`/builds/jsx`, from before it built diagrams.

### Changing a pinned version

1. Edit `internal/sitebuild/npm/package.json`.
2. Run `npm install --package-lock-only` in that directory.
3. Run `internal/sitebuild/npm/update.sh`. It needs node, npm and GNU tar, and it
   writes a byte-reproducible archive.
4. To allow a new package, add it in two places: `allowedImports` in `sitebuild.go`
   and `specifiers` in `npm/collect.mjs`. A test checks that the two lists match.
5. A new shadcn/ui component is a `.tsx` file in `internal/sitebuild/ui`. It may
   import only packages the archive holds; run `update.sh` again so their files are
   packed.

## Limits

- A deploy is exactly one file. A component plus images or extra modules is a
  folder deploy, which needs its own build step first.
- Room AI-edit candidates change files but do not rebuild. An edit to the kept
  source of a component or diagram is not reflected until it is deployed again.
