<!-- SPDX-License-Identifier: FSL-1.1-Apache-2.0 -->

# Single-file React deploys

You can deploy one React component file (`.jsx` or `.tsx`) and get a live page. This
fits a component someone wrote by hand or that an AI tool generated. Dropway compiles
the file when you deploy it, so visitors get a ready-to-run, minified bundle, and the
page loads nothing from a third-party CDN.

## How to deploy one

| Where | How |
|---|---|
| Dashboard | Drop the file on a site's deploy area, or use **Choose .jsx file**. |
| CLI | `dropway deploy App.jsx --site-id <id> --send` |
| MCP | Call `deploy_site` with exactly one file whose path ends in `.jsx` or `.tsx`. |
| API | `POST /v1/sites/{id}/builds/jsx`, then deploy the returned files as usual. |

A component error stops the deploy and returns the compiler's message, for example
`App.jsx:12:5: cannot import "lodash"`.

## What the file can do

- **Rendering.** The file's `export default` component renders into the page. A file
  with no default export can mount itself instead by calling
  `createRoot(document.getElementById("root"))`.
- **Imports.** Only these packages can be imported, at the pinned versions in
  [`internal/jsxbuild/npm/package.json`](../internal/jsxbuild/npm/package.json):

  | Package | Version |
  |---|---|
  | `react`, `react/jsx-runtime` | 19.3.1 |
  | `react-dom`, `react-dom/client` | 19.3.1 |
  | `lucide-react` | 1.87.0 |
  | `recharts` | 3.11.3 |

  Anything else fails the build. That includes other npm packages, relative imports
  and URLs.
- **Styling.** Tailwind utility classes work: the page ships Tailwind's browser build
  (4.3.5).
- **TypeScript.** `.tsx` files have their types stripped. Nothing is type-checked.
- **Size.** The source can be at most 512 KiB.

## What gets deployed

| File | Contents |
|---|---|
| `index.html` | The page. It loads Tailwind, then the app. |
| `assets/app-<hash>.js` | The component, bundled with only the parts of React, lucide-react and recharts it uses. |
| `assets/tailwind-<hash>.js` | Tailwind's browser build. Identical across deploys, so it uploads once per org. |
| `<the source file>` | Your file, unchanged, served as text so the deploy can be read, downloaded and edited. |

If the component throws while loading or rendering, the page shows the error in place
of a blank screen.

## How it works

[`internal/jsxbuild`](../internal/jsxbuild) runs esbuild's Go API. The packages
above are packed into `internal/jsxbuild/npm/vendor.tar.gz` and embedded in the
binary. Only the production files esbuild needs (about 1 MB compressed) are packed.
On a process's first build the archive is unpacked to a private temp directory, so
builds need no network. esbuild then tree-shakes each package using its
`"sideEffects": false` metadata. For example, a page that uses two lucide icons
ships two icons, not about 900 KB of them.

The CLI calls the package in-process, on the user's own machine. The dashboard and
the MCP server call the API endpoint, so every server-side build goes through one
place. The endpoint is site-scoped, needs permission to deploy to the site, and is
rate limited per user. It stores nothing; its response lists the files inline
(`SiteFilePayload`, the same shape as a site download).

### Changing a pinned version

1. Edit `internal/jsxbuild/npm/package.json`.
2. Run `npm install --package-lock-only` in that directory.
3. Run `internal/jsxbuild/npm/update.sh`. It needs node, npm and GNU tar, and it
   writes a byte-reproducible archive.
4. To allow a new package, add it in two places: `allowedImports` in `jsxbuild.go`
   and `specifiers` in `npm/collect.mjs`. A test checks that the two lists match.

## Limits

- A deploy is exactly one file. A component plus images or extra modules is a
  folder deploy, which needs its own build step first.
- Room AI-edit candidates change files but do not rebuild. An edit to the kept
  source is not reflected in the bundle until it is deployed again.
