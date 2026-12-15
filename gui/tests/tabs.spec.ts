// Pinned tabs without Electron: the store keeps them first and open, and a pinned tab's view
// position survives a save and load through StateStore.
import { expect, test } from "@playwright/test";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { StateStore } from "../electron/state";
import { STATE_VERSION } from "../src/lib/bridge";
import { closeTab, getState, newTab, pinnedFirst, savedTab, setPinned, setState, tabFromSaved } from "../src/lib/store";

const DEPLOY = { group: "apps", version: "v1", resource: "deployments" };

function names(): string[] {
  return getState().tabs.map((t) => `${t.context}${t.pinned ? "*" : ""}`);
}

test("pinning moves a tab to the pinned group, and a pinned tab cannot be closed", () => {
  const [a, b, c, d] = ["a", "b", "c", "d"].map((n) => newTab(n));
  setState({ tabs: [a, b, c, d], activeTab: c.id });
  setPinned(c.id, true);
  setPinned(a.id, true);
  expect(names()).toEqual(["c*", "a*", "b", "d"]);
  // Unpinning puts the tab first among the unpinned ones.
  setPinned(c.id, false);
  expect(names()).toEqual(["a*", "c", "b", "d"]);
  closeTab(a.id);
  expect(names()).toEqual(["a*", "c", "b", "d"]);
  closeTab(c.id);
  expect(names()).toEqual(["a*", "b", "d"]);
  expect(pinnedFirst([b, { ...d, pinned: true }, a].map((t) => t)).map((t) => t.context)).toEqual(["d", "b", "a"]);
});

test("a pinned tab saves its selection and detail; an unpinned tab does not", () => {
  const ref = { context: "nyarly", gvr: DEPLOY, namespace: "prod", name: "web" };
  const t = { ...newTab("nyarly", DEPLOY), namespaces: ["prod"], selected: 4, selectedKey: "prod/web", scrollTop: 96.4, detail: { ref } };
  expect(savedTab(t)).toEqual({ context: "nyarly", gvr: DEPLOY, namespaces: ["prod"], search: t.search, sort: { column: "", desc: false } });
  const pinned = savedTab({ ...t, pinned: true });
  expect(pinned).toMatchObject({ pinned: true, selected: 4, selectedKey: "prod/web", scrollTop: 96, detail: ref });
  const back = tabFromSaved(pinned);
  expect(back).toMatchObject({ pinned: true, selected: 4, selectedKey: "prod/web", scrollTop: 96, detail: { ref }, detailBack: [] });
});

test("StateStore keeps pinned fields, drops malformed ones, and keeps unpinned tabs lean", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "luns-tabs-"));
  const search = { query: "web", caseSensitive: false, regex: false };
  const sort = { column: "Age", desc: true };
  const ref = { context: "nyarly", gvr: DEPLOY, namespace: "prod", name: "web" };
  fs.writeFileSync(
    path.join(dir, "state.json"),
    JSON.stringify({
      version: STATE_VERSION,
      activeTab: 1,
      columnWidths: {},
      tabs: [
        { context: "nyarly", gvr: DEPLOY, namespaces: ["prod"], search, sort, pinned: true, selected: 2, selectedKey: "prod/web", scrollTop: 40, detail: ref },
        { context: "gone", gvr: DEPLOY, namespaces: [], search, sort, pinned: true, selectedKey: 7, scrollTop: -1, detail: { context: "gone", name: "x" } },
        { context: "cthully", gvr: DEPLOY, namespaces: [], search, sort, selectedKey: "ignored", detail: ref },
      ],
    }),
  );
  const tabs = new StateStore(dir).load().state!.tabs;
  expect(tabs[0]).toEqual({ context: "nyarly", gvr: DEPLOY, namespaces: ["prod"], search, sort, pinned: true, selected: 2, selectedKey: "prod/web", scrollTop: 40, detail: ref });
  expect(tabs[1]).toEqual({ context: "gone", gvr: DEPLOY, namespaces: [], search, sort, pinned: true });
  expect(tabs[2]).toEqual({ context: "cthully", gvr: DEPLOY, namespaces: [], search, sort });
});
