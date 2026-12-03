// Bundled ahead of the component by internal/sitebuild. It runs before the
// component's module code, so an error thrown while the module loads, or while
// React renders, shows on the page instead of leaving it blank.
import { createElement } from "react";
import { createRoot } from "react-dom/client";

let shown = false;

function showError(error) {
  if (shown) return;
  shown = true;
  const detail =
    (error && (error.stack || error.message)) || String(error || "Unknown error");
  const box = document.createElement("pre");
  box.setAttribute("data-dropway-error", "");
  box.style.cssText =
    "margin:16px;padding:12px 14px;border:1px solid #f1aeb5;border-radius:8px;" +
    "background:#fff5f5;color:#842029;white-space:pre-wrap;overflow:auto;" +
    "font:13px/1.5 ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;";
  box.textContent = "This page failed to render.\n\n" + detail;
  const root = document.getElementById("root") || document.body;
  root.replaceChildren(box);
}

// Only take over an empty page: an error in a click handler of a page that
// rendered fine belongs in the console, not over the page.
function onError(error) {
  const root = document.getElementById("root");
  if (!root || root.childElementCount === 0) showError(error);
}

window.addEventListener("error", (e) => onError(e.error || e.message));
window.addEventListener("unhandledrejection", (e) => onError(e.reason));

export function mount(App) {
  const root = createRoot(document.getElementById("root"), {
    onUncaughtError: (error) => showError(error),
  });
  root.render(createElement(App));
}
