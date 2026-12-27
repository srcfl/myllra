import { render } from "preact";
import { applyTheme, go, phase } from "./app";
import { work } from "./install";
import { begin } from "./session";
import { App } from "./ui/shell";
import "./app.css";

applyTheme();

// A phone's keyboard lies over the page, and only the visual viewport tells. The app fits what is
// left. A page that is zoomed in has a small one too, and keeps its height.
const view = visualViewport;
if (view) {
  const root = document.documentElement;
  const fit = () => {
    if (view.scale > 1.01) return;
    root.style.setProperty("--height", `${view.height}px`);
    root.classList.toggle("keyboard", innerHeight - view.height > 100);
    if (view.offsetTop) scrollTo(0, 0);
  };
  view.addEventListener("resize", fit);
  fit();
}

const root = document.getElementById("app")!;
const started = begin();
// What was kept from the last time is there within a few milliseconds: better to wait for it than to
// show an empty screen first. Someone who has to sign in waits for nothing.
void Promise.race([started, new Promise((done) => setTimeout(done, phase.value === "out" ? 0 : 150))]).finally(() => {
  root.textContent = "";
  render(<App />, root);
});
void work(go);
