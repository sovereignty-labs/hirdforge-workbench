// Clipboard writes for the copy affordances (context menu, code blocks,
// messages). navigator.clipboard needs a secure context; a plain-http
// remote server falls back to the textarea path.
export function writeClipboard(text: string): Promise<void> {
  const write = navigator.clipboard?.writeText(text);
  if (write !== undefined) {
    return write.catch(() => copyViaTextarea(text));
  }
  copyViaTextarea(text);
  return Promise.resolve();
}

function copyViaTextarea(text: string): void {
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.style.position = "fixed";
  ta.style.left = "-9999px";
  document.body.appendChild(ta);
  ta.select();
  document.execCommand("copy");
  ta.remove();
}
