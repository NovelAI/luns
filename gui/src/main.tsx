import { createRoot } from "react-dom/client";
import { App } from "./App";
import { startSession } from "./lib/session";
import "./styles.css";

window.addEventListener("error", (e) => window.luns?.log("error", `${e.message} at ${e.filename}:${e.lineno}`));
window.addEventListener("unhandledrejection", (e) => {
  // Monaco rejects pending work with "Canceled" when an editor is disposed.
  if (e.reason?.name === "Canceled" || e.reason?.message === "Canceled") {
    e.preventDefault();
    return;
  }
  window.luns?.log("error", `unhandled rejection: ${String(e.reason?.stack ?? e.reason)}`);
});

void startSession();
createRoot(document.getElementById("root")!).render(<App />);
