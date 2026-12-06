// Render ```mermaid fenced blocks client-side. mdBook emits them as
// <pre><code class="language-mermaid">; swap each for a <pre class="mermaid">.
(async () => {
  const blocks = document.querySelectorAll("code.language-mermaid");
  if (!blocks.length) return;
  const { default: mermaid } = await import(
    "https://cdn.jsdelivr.net/npm/mermaid@11/dist/mermaid.esm.min.mjs");
  const dark = /\b(coal|navy|ayu)\b/.test(document.documentElement.className);
  mermaid.initialize({ startOnLoad: false, theme: dark ? "dark" : "default" });
  const nodes = [...blocks].map(code => {
    const pre = document.createElement("pre");
    pre.className = "mermaid";
    pre.textContent = code.textContent;
    code.parentElement.replaceWith(pre);
    return pre;
  });
  await mermaid.run({ nodes });
})();
