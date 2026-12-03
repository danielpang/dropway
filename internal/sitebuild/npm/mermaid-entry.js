// Entry for the prebuilt Mermaid bundle that update.sh packs into the vendor
// archive (dropway/mermaid.js). A single-file .mmd build ships it next to an
// index.html whose <pre class="mermaid"> holds the diagram source, HTML-escaped.
// The bundle is the same for every diagram, so it uploads once per org.
import mermaid from "mermaid";

function showError(pre, error) {
  const box = document.createElement("pre");
  box.setAttribute("data-dropway-error", "");
  box.className = "dropway-error";
  box.textContent =
    "This diagram failed to render.\n\n" + ((error && (error.message || error.str)) || String(error));
  pre.after(box);
}

async function render() {
  // "strict" keeps diagram text from adding HTML or click handlers to the page.
  mermaid.initialize({ startOnLoad: false, securityLevel: "strict" });
  for (const pre of document.querySelectorAll("pre.mermaid")) {
    try {
      await mermaid.run({ nodes: [pre] });
    } catch (error) {
      pre.classList.add("dropway-source");
      showError(pre, error);
    }
  }
}

if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", render);
else render();
