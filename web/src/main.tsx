import { createRoot } from "react-dom/client";
import App from "./App";
import { ErrorBoundary } from "./ErrorBoundary";
import { applyPreferences, loadPreferences } from "./preferences";
import { initThemeEngine } from "./theme";
import "./theme.css";
import "./workbench-identity.css";

// Before the first render, so stored skin, theme pack, and preferences never flash.
initThemeEngine();
applyPreferences(loadPreferences());

const el = document.getElementById("root");
if (!el) {
  throw new Error("missing #root element");
}
createRoot(el).render(
  <ErrorBoundary scope="Workbench">
    <App />
  </ErrorBoundary>,
);
