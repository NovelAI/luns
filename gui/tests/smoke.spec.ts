// End-to-end tests that launch the built Electron app (out/ and dist/) with the real sidecar
// from ../bin, a packaged app when LUNS_E2E_APP is set, or the renderer from the Vite dev server
// when LUNS_E2E_DEV is set. Any renderer error that the app logs fails the test.
// The cluster test needs LUNS_E2E_KUBECONFIG pointing at a kubeconfig whose current
// context runs pods (for example a minified rancher-desktop kubeconfig). Never point it at production.
import { _electron as electron, expect, test, type ElectronApplication, type Locator, type Page } from "@playwright/test";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { ViteDevServer } from "vite";
import { colorFor, hexToRgb } from "../src/lib/color";

const guiDir = path.resolve(__dirname, "..");
const kubeconfig = process.env.LUNS_E2E_KUBECONFIG ?? "";
const shots = process.env.LUNS_E2E_SHOTS ?? path.join(guiDir, "test-results", "shots");

// kubectl runs kubectl against the test kubeconfig, never the default one.
function kubectl(args: string[], input?: string): string {
  return execFileSync("kubectl", ["--kubeconfig", kubeconfig, ...args], { input }).toString();
}

// Objects for the detail and log flows, applied in the test's namespace.
const fixtures = `
apiVersion: v1
kind: Secret
metadata:
  name: luns-e2e-secret
type: Opaque
data:
  password: czNjcmV0LXZhbHVl
  token: dG9rZW4tMTIz
  blob: /w==
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: luns-e2e-config
data:
  color: blue
  mode: fast
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: luns-e2e-files
data:
  app.conf: |
${Array.from({ length: 10 }, (_, i) => `    line ${i + 1} = value-${i + 1}`).join("\n")}
binaryData:
  logo.bin: AAECAwQ=
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: luns-e2e-web
spec:
  replicas: 1
  selector:
    matchLabels: {app: luns-e2e-web}
  template:
    metadata:
      labels: {app: luns-e2e-web}
    spec:
      terminationGracePeriodSeconds: 1
      initContainers:
      - name: init
        image: busybox:1.36
        imagePullPolicy: IfNotPresent
        command: ["sleep", "8"]
      containers:
      - name: main
        image: busybox:1.36
        imagePullPolicy: IfNotPresent
        command: ["sh", "-c", "printf '\\\\033[31mred-alert\\\\033[0m plain \\\\033[1;32mbold-green\\\\033[0m\\\\n'; sleep 3600"]
        resources:
          requests: {cpu: 10m, memory: 16Mi}
          limits: {cpu: 100m, memory: 64Mi}
        env:
        - name: LITERAL
          value: hello
        - name: FROM_CM
          valueFrom: {configMapKeyRef: {name: luns-e2e-config, key: color}}
        - name: FROM_SECRET
          valueFrom: {secretKeyRef: {name: luns-e2e-secret, key: password}}
        - name: POD_NAME
          valueFrom: {fieldRef: {fieldPath: metadata.name}}
        envFrom:
        - prefix: CM_
          configMapRef: {name: luns-e2e-config}
        volumeMounts:
        - {name: files, mountPath: /etc/files}
      volumes:
      - name: files
        configMap: {name: luns-e2e-files}
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: luns-e2e-cron
spec:
  schedule: "0 0 1 1 *"
  suspend: false
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: Never
          terminationGracePeriodSeconds: 1
          containers:
          - name: job
            image: busybox:1.36
            imagePullPolicy: IfNotPresent
            command: ["sh", "-c", "echo done; sleep 2"]
`;

// Objects for the M8 overviews: a Service for the Deployment, an Ingress to it with a TLS
// Secret, a NetworkPolicy for its pods, a PVC of the cluster's default StorageClass, and an object
// of the test's own custom resource (see crdFixture). The Ingress names a class no controller
// serves, so that an ingress controller ignores it and its dummy certificate.
const m8Fixtures = (storageClass: string, group: string) => `
apiVersion: v1
kind: Service
metadata:
  name: luns-e2e-svc
spec:
  selector: {app: luns-e2e-web}
  ports:
  - {name: http, port: 80, targetPort: 8080, protocol: TCP}
---
apiVersion: v1
kind: Secret
metadata:
  name: luns-e2e-tls
type: kubernetes.io/tls
data:
  tls.crt: ZHVtbXk=
  tls.key: ZHVtbXk=
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: luns-e2e-ing
spec:
  ingressClassName: luns-e2e-none
  tls:
  - hosts: [web.luns-e2e.test]
    secretName: luns-e2e-tls
  rules:
  - host: web.luns-e2e.test
    http:
      paths:
      - path: /
        pathType: Prefix
        backend: {service: {name: luns-e2e-svc, port: {name: http}}}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: luns-e2e-np
spec:
  podSelector: {matchLabels: {app: luns-e2e-web}}
  policyTypes: [Ingress]
  ingress:
  - from:
    - podSelector: {matchLabels: {role: frontend}}
    ports:
    - {protocol: TCP, port: 8080}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: luns-e2e-pvc
spec:
  storageClassName: ${storageClass}
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Mi}}
---
apiVersion: ${group}/v1
kind: Widget
metadata:
  name: luns-e2e-widget
  labels: {tier: edge}
spec:
  headers:
    customRequestHeaders: {X-Luns: e2e}
`;

// A Deployment for the workload log: each pod prints 1500 lines at once, then a tick a second,
// and a second container prints a line every 2 seconds. Every line names its pod.
const multiFixture = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: luns-e2e-multi
spec:
  replicas: 2
  selector:
    matchLabels: {app: luns-e2e-multi}
  template:
    metadata:
      labels: {app: luns-e2e-multi}
    spec:
      terminationGracePeriodSeconds: 1
      containers:
      - name: app
        image: busybox:1.36
        imagePullPolicy: IfNotPresent
        command: ["sh", "-c", "i=1; while [ $i -le 1500 ]; do echo burst-$i $HOSTNAME; i=$((i+1)); done; sleep 2; i=1; while true; do echo tick-$i $HOSTNAME; i=$((i+1)); sleep 1; done"]
      - name: side
        image: busybox:1.36
        imagePullPolicy: IfNotPresent
        command: ["sh", "-c", "while true; do echo side $HOSTNAME; sleep 2; done"]
`;

// A Deployment for the fast-open test: each pod prints 300 lines, then a line every 100 ms.
const fastFixture = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: luns-fast
spec:
  replicas: 2
  selector:
    matchLabels: {app: luns-fast}
  template:
    metadata:
      labels: {app: luns-fast}
    spec:
      terminationGracePeriodSeconds: 1
      containers:
      - name: app
        image: busybox:1.36
        imagePullPolicy: IfNotPresent
        command: ["sh", "-c", "i=1; while [ $i -le 300 ]; do echo burst-$i $HOSTNAME; i=$((i+1)); done; sleep 2; i=1; while true; do echo tick-$i $HOSTNAME; i=$((i+1)); sleep 0.1; done"]
`;

// A namespaced custom resource for the generic overview sections. CRDs are cluster-scoped, so each
// run uses its own group and deletes the CRD when it ends.
const crdFixture = (group: string) => `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.${group}
spec:
  group: ${group}
  scope: Namespaced
  names: {plural: widgets, singular: widget, kind: Widget}
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            x-kubernetes-preserve-unknown-fields: true
`;

// defaultStorageClass reads the cluster's default StorageClass, which differs between clusters
// (local-path on rancher-desktop, standard on kind).
function defaultStorageClass(): { name: string; provisioner: string } {
  type SC = { metadata: { name: string; annotations?: Record<string, string> }; provisioner: string };
  const items = (JSON.parse(kubectl(["get", "storageclass", "-o", "json"])) as { items: SC[] }).items;
  const sc = items.find((s) => s.metadata.annotations?.["storageclass.kubernetes.io/is-default-class"] === "true");
  if (!sc) throw new Error("the test cluster has no default StorageClass");
  return { name: sc.metadata.name, provisioner: sc.provisioner };
}

function scratch(name: string): string {
  return fs.mkdtempSync(path.join(os.tmpdir(), `luns-${name}-`));
}

let devServer: ViteDevServer | null = null;
test.afterAll(async () => {
  await devServer?.close();
  devServer = null;
});

async function devURL(): Promise<string> {
  if (!devServer) {
    const { createServer } = await import("vite");
    devServer = await createServer({ root: guiDir, configFile: path.join(guiDir, "vite.config.mts"), server: { port: 5197 }, logLevel: "warn" });
    await devServer.listen();
  }
  return devServer.resolvedUrls!.local[0];
}

async function launch(env: Record<string, string>): Promise<{ app: ElectronApplication; page: Page }> {
  // LUNS_E2E_APP runs a packaged build instead, for example release/mac-arm64/luns.app/Contents/MacOS/luns.
  const packaged = process.env.LUNS_E2E_APP;
  const dev: Record<string, string> = process.env.LUNS_E2E_DEV ? { LUNS_DEV_URL: await devURL() } : {};
  const app = await electron.launch({
    ...(packaged ? { executablePath: packaged, args: [] } : { args: [guiDir] }),
    cwd: guiDir,
    env: { ...(process.env as Record<string, string>), LUNS_SKIP_SHELL_ENV: "1", LUNS_QUIET: "1", ...dev, ...env },
  });
  const page = await app.firstWindow();
  await page.setViewportSize({ width: 1500, height: 920 }).catch(() => {});
  return { app, page };
}

// close fails the test if main logged an uncaught renderer error or unhandled rejection.
async function close(app: ElectronApplication, userData: string): Promise<void> {
  await app.close();
  const log = fs.readFileSync(path.join(userData, "logs", "main.log"), "utf8");
  expect(log.split("\n").filter((l) => l.includes(" RENDERER-ERROR ")), "renderer errors in main.log").toEqual([]);
}

// contrastOf returns the WCAG contrast ratio of an element's text colour against the first opaque
// background of it or its ancestors.
async function contrastOf(loc: Locator): Promise<number> {
  return loc.evaluate((el) => {
    const rgb = (c: string) => (c.match(/[\d.]+/g) ?? []).slice(0, 4).map(Number);
    const lum = (c: number[]) => {
      const f = (v: number) => {
        v /= 255;
        return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4;
      };
      return 0.2126 * f(c[0]) + 0.7152 * f(c[1]) + 0.0722 * f(c[2]);
    };
    let bg = [0, 0, 0];
    for (let e: Element | null = el; e; e = e.parentElement) {
      const c = rgb(getComputedStyle(e).backgroundColor);
      if (c.length === 3 || (c.length === 4 && c[3] === 1)) {
        bg = c;
        break;
      }
    }
    const a = lum(rgb(getComputedStyle(el).color));
    const b = lum(bg);
    return (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
  });
}

// shot saves a screenshot for review. Screenshots are diagnostics: a capture failure,
// as seen under xvfb right after launch, is retried once and then only logged.
async function shot(page: Page, name: string): Promise<void> {
  fs.mkdirSync(shots, { recursive: true });
  const file = path.join(shots, `${name}.png`);
  try {
    await page.screenshot({ path: file });
  } catch {
    await page.waitForTimeout(500);
    await page.screenshot({ path: file }).catch((e) => console.warn(`screenshot ${name} failed: ${(e as Error).message}`));
  }
}

// pasteInto replaces the content of the Monaco editor inside a container by a synthetic paste.
async function pasteInto(page: Page, container: string, text: string): Promise<void> {
  const editor = page.locator(`${container} .monaco-editor`).first();
  await editor.waitFor();
  await editor.click();
  await page.keyboard.press("ControlOrMeta+A");
  await page.evaluate(
    ([sel, t]) => {
      const el = document.querySelector(`${sel} .monaco-editor .native-edit-context, ${sel} .monaco-editor textarea`) as HTMLElement;
      const dt = new DataTransfer();
      dt.setData("text/plain", t);
      el.dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }));
    },
    [container, text],
  );
}

async function createFromYaml(page: Page, manifest: string): Promise<void> {
  await page.getByRole("button", { name: "+ Create" }).click();
  await pasteInto(page, '[data-testid="create-dialog"]', manifest);
  await expect(page.locator('[data-testid="create-dialog"] .view-lines')).toContainText(manifest.split("\n")[1]);
  await page.getByTestId("create-submit").click();
  await expect(page.getByTestId("create-dialog")).toHaveCount(0);
}

test.describe("cluster", () => {
  test.skip(!kubeconfig, "set LUNS_E2E_KUBECONFIG to run against a cluster");
  test("contexts, pods, logs, and exec", async () => {
    const ns = `luns-e2e-${Date.now().toString(36)}`;
    const crdGroup = `${ns}.luns.dev`;
    const userData = scratch("userdata");
    const env = { KUBECONFIG: kubeconfig, LUNS_CONFIG: path.join(userData, "config.yaml"), LUNS_USER_DATA_DIR: userData };
    let { app, page } = await launch(env);
    try {
      kubectl(["apply", "-f", "-"], crdFixture(crdGroup));
      kubectl(["wait", "--for", "condition=established", "--timeout=60s", `crd/widgets.${crdGroup}`]);
      const storageClass = defaultStorageClass();
      const ctxName = execFileSync("kubectl", ["--kubeconfig", kubeconfig, "config", "current-context"]).toString().trim();
      const ctx = page.getByTestId(`ctx-${ctxName}`);
      await expect(ctx).toBeVisible();
      await shot(page, "01-start");

      // The hotbar shows the context's short name, with the full name on hover.
      const short = (await ctx.locator(".hb-name").innerText()).trim();
      expect(short.length).toBeLessThan(ctxName.length);
      await expect(ctx).toHaveAttribute("title", ctxName);

      // Opening a context opens Pods, which shows rows only once Synced.
      await ctx.click();
      await expect(page.getByTestId("resbody")).toHaveAttribute("data-state", "Synced", { timeout: 60_000 });
      await expect(page.locator(".tr[data-key]").first()).toBeVisible();
      await expect(ctx).toHaveAttribute("data-state", "Ready");
      await shot(page, "02-pods");

      // The cluster serves metrics.k8s.io, so Pods have CPU and MEM columns, listed in the column menu.
      // Sorting by CPU descending orders by the value, not the text; the first sample can take a while.
      const cpuHeader = page.locator('.th[data-col="CPU"]');
      await expect(cpuHeader).toBeVisible();
      await expect(page.locator('.th[data-col="MEM"]')).toBeVisible();
      await page.getByTestId("thead").click({ button: "right" });
      for (const name of ["CPU", "MEM"]) await expect(page.getByTestId("column-menu").getByRole("menuitemcheckbox", { name, exact: true })).toBeChecked();
      await page.keyboard.press("Escape");
      await cpuHeader.click();
      await cpuHeader.click();
      await expect(cpuHeader.getByTestId("sort-marker")).toHaveText("▼");
      const cpuIdx = await page.locator(".th").evaluateAll((els) => els.findIndex((e) => (e as HTMLElement).dataset.col === "CPU"));
      const cpuValues = () =>
        page.locator(".tr[data-key]").evaluateAll(
          (rows, i) =>
            rows.map((r) => {
              const t = (r.children[i] as HTMLElement | undefined)?.innerText.trim() ?? "";
              return t === "" ? -1 : t.endsWith("m") ? parseFloat(t) : parseFloat(t) * 1000;
            }),
          cpuIdx,
        );
      await expect.poll(async () => (await cpuValues())[0] ?? -1, { timeout: 90_000 }).toBeGreaterThan(0);
      await expect
        .poll(async () => {
          const cpus = await cpuValues();
          return cpus.every((v, i) => i === 0 || cpus[i - 1] >= v) ? "descending" : cpus.join(", ");
        })
        .toBe("descending");
      await cpuHeader.click();
      await expect(page.locator('.th[data-col="Age"]').getByTestId("sort-marker")).toHaveClass(/th-arrow-default/);

      // Ungrouped sidebar kinds use the same text style as grouped ones, so they read as clickable.
      const textStyle = (id: string) =>
        page.getByTestId(id).evaluate((el) => {
          const cs = getComputedStyle(el);
          return [cs.fontWeight, cs.fontSize, cs.fontFamily, cs.color].join(" ");
        });
      for (const id of ["sb-nodes", "sb-namespaces", "sb-events"]) expect(await textStyle(id), id).toBe(await textStyle("sb-deployments"));

      // The namespace filter lists every namespace with its checkbox and name in aligned columns.
      await page.getByTestId("ns-filter").click();
      const nsItems = page.locator(".nspop-item");
      await expect(nsItems.filter({ hasText: "kube-system" })).toBeVisible();
      const nsPos = await nsItems.evaluateAll((els) =>
        els.map((el) => {
          const box = el.querySelector("input")!.getBoundingClientRect();
          const text = el.querySelector(".mono")!.getBoundingClientRect();
          return `${Math.round(box.left)} ${Math.round(text.left)} ${Math.round(text.height)}`;
        }),
      );
      expect(nsPos.length).toBeGreaterThanOrEqual(4);
      expect(new Set(nsPos).size, nsPos.join(", ")).toBe(1);
      await shot(page, "02b-ns-filter");
      await page.getByTestId("ns-filter").click();

      // Pods sort newest first by default, marked on Age. A header cycles ascending, descending, default.
      const header = (col: string) => page.locator(`.th[data-col="${col}"]`);
      const marker = page.getByTestId("sort-marker");
      const headerOrder = () => page.locator(".th").evaluateAll((els) => els.map((e) => (e as HTMLElement).dataset.col));
      await expect(header("Age").getByTestId("sort-marker")).toHaveClass(/th-arrow-default/);
      await header("Restarts").click();
      await expect(header("Restarts").getByTestId("sort-marker")).toHaveText("▲");
      await header("Restarts").click();
      await expect(header("Restarts").getByTestId("sort-marker")).toHaveText("▼");
      await header("Restarts").click();
      await expect(header("Age").getByTestId("sort-marker")).toHaveClass(/th-arrow-default/);
      await expect(marker).toHaveCount(1);
      await header("Restarts").click();
      await expect(header("Restarts").getByTestId("sort-marker")).toHaveText("▲");

      // Wide columns show by default. The header menu hides columns, except Name; dragging a header moves it.
      await expect(header("IP")).toBeVisible();
      await page.getByTestId("thead").click({ button: "right" });
      const colMenu = page.getByTestId("column-menu");
      await expect(colMenu.getByRole("menuitemcheckbox", { name: "IP (wide)" })).toBeChecked();
      await expect(colMenu.getByRole("menuitemcheckbox", { name: "Name", exact: true }).locator("input")).toBeDisabled();
      await colMenu.getByRole("menuitemcheckbox", { name: "QoS" }).click();
      await expect(header("QoS")).toHaveCount(0);
      await shot(page, "02c-column-menu");
      await page.keyboard.press("Escape");
      await expect(colMenu).toHaveCount(0);
      const from = (await header("Status").boundingBox())!;
      const to = (await header("Containers").boundingBox())!;
      await page.mouse.move(from.x + from.width / 2, from.y + from.height / 2);
      await page.mouse.down();
      await page.mouse.move(to.x + 6, to.y + to.height / 2, { steps: 8 });
      await page.mouse.up();
      expect((await headerOrder()).slice(0, 4)).toEqual(["Name", "Namespace", "Status", "Containers"]);
      await expect(header("Restarts").getByTestId("sort-marker")).toHaveText("▲");

      // A double-click on a header's right edge fits the column to its widest rendered cell, wider or narrower.
      const nameFit = () =>
        page.locator(".tr[data-key]").evaluateAll((trs) => {
          const tds = trs.map((tr) => tr.children[0] as HTMLElement);
          const natural = (td: HTMLElement) => {
            const r = document.createRange();
            r.selectNodeContents(td);
            return r.getBoundingClientRect().width + 16;
          };
          return { width: tds[0].getBoundingClientRect().width, widest: Math.max(...tds.map(natural)), clipped: tds.filter((td) => td.scrollWidth > td.clientWidth).length };
        });
      for (const start of [60, 900]) {
        // Drag the grip until the column is start pixels wide.
        const grip = header("Name").getByTestId("col-resize");
        const box = (await grip.boundingBox())!;
        const cur = (await header("Name").boundingBox())!.width;
        await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
        await page.mouse.down();
        await page.mouse.move(box.x + box.width / 2 + start - cur, box.y + box.height / 2, { steps: 4 });
        await page.mouse.up();
        await expect.poll(async () => Math.round((await header("Name").boundingBox())!.width)).toBe(start);
        await grip.dblclick();
        await expect.poll(async () => { const f = await nameFit(); return f.clipped === 0 && f.width - f.widest <= 3; }).toBe(true);
      }

      // Zoom from the View menu applies at once.
      const menuClick = (top: string, label: string) =>
        app.evaluate(({ Menu }, [t, l]) => {
          const m = Menu.getApplicationMenu()!.items.find((i) => i.label === t)!;
          m.submenu!.items.find((i) => i.label === l && i.visible)!.click();
        }, [top, label]);
      const zoomOf = () => app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0].webContents.getZoomFactor());
      const dpr0 = await page.evaluate(() => window.devicePixelRatio);
      await menuClick("View", "Zoom In");
      await expect.poll(zoomOf).toBeCloseTo(1.1);
      await expect.poll(() => page.evaluate(() => window.devicePixelRatio)).toBeCloseTo(dpr0 * 1.1);

      // Layout, sort, and zoom are saved and restored by the next launch.
      const stateFile = path.join(userData, "state.json");
      await expect
        .poll(() => {
          if (!fs.existsSync(stateFile)) return null;
          const st = JSON.parse(fs.readFileSync(stateFile, "utf8"));
          return [st.version, st.zoom, st.tabs[0]?.sort?.column, st.columnLayout["/v1/pods"]?.hidden, st.columnLayout["/v1/pods"]?.order?.[2]];
        })
        .toEqual([2, 1.1, "Restarts", ["QoS"], "Status"]);
      await close(app, userData);
      ({ app, page } = await launch(env));
      await expect(page.getByTestId("resbody")).toHaveAttribute("data-state", "Synced", { timeout: 60_000 });
      expect(await zoomOf()).toBeCloseTo(1.1);
      expect((await headerOrder()).slice(0, 4)).toEqual(["Name", "Namespace", "Status", "Containers"]);
      await expect(header("QoS")).toHaveCount(0);
      await expect(header("Restarts").getByTestId("sort-marker")).toHaveText("▲");
      await expect(page.getByTestId("tab").locator(".tab-ctx")).toHaveText(short);
      await expect(page.getByTestId("tab").locator(".tab-ctx")).toHaveAttribute("title", ctxName);
      await page.getByTestId("settings-button").click();
      await expect(page.getByTestId("zoom-select")).toHaveValue("1.1");
      // An alias from Settings replaces the short name in the hotbar and the tab.
      await expect(page.getByTestId(`alias-${ctxName}`)).toHaveAttribute("placeholder", short);
      await page.getByTestId(`alias-${ctxName}`).fill("e2e");
      await page.getByTestId("settings-save").click();
      await expect(page.getByTestId(`ctx-${ctxName}`).locator(".hb-name")).toHaveText("e2e");
      await expect(page.getByTestId("tab").locator(".tab-ctx")).toHaveText("e2e");
      await shot(page, "02d-settings");
      // Full context names replace the alias until they are turned off again.
      await page.getByTestId("full-context-names").check();
      await expect(page.getByTestId(`alias-${ctxName}`)).toBeDisabled();
      await page.getByTestId("settings-save").click();
      await expect(page.getByTestId(`ctx-${ctxName}`).locator(".hb-name")).toHaveText(ctxName);
      await expect(page.getByTestId("tab").locator(".tab-ctx")).toHaveText(ctxName);
      await page.getByTestId("full-context-names").uncheck();
      await page.getByTestId("settings-save").click();
      await expect(page.getByTestId("tab").locator(".tab-ctx")).toHaveText("e2e");
      await page.getByTestId("zoom-select").selectOption("1.25");
      await expect.poll(zoomOf).toBeCloseTo(1.25);
      await menuClick("View", "Actual Size");
      await expect.poll(zoomOf).toBe(1);
      await expect(page.getByTestId("zoom-select")).toHaveValue("1");
      await page.getByTestId("settings-button").click();
      await expect(page.getByTestId("thead")).toBeVisible({ timeout: 60_000 });

      // Reset restores the default columns; the menu also returns to the default sort.
      await page.getByTestId("thead").click({ button: "right" });
      await page.getByTestId("default-sort").click();
      await expect(header("Age").getByTestId("sort-marker")).toHaveClass(/th-arrow-default/);
      await page.getByTestId("thead").click({ button: "right" });
      await page.getByTestId("reset-columns").click();
      expect((await headerOrder()).slice(0, 4)).toEqual(["Name", "Namespace", "Containers", "Restarts"]);
      await expect(header("QoS")).toBeVisible();

      // Create a namespace and a pod that logs 3000 lines through the Create dialog.
      await createFromYaml(page, `apiVersion: v1\nkind: Namespace\nmetadata:\n  name: ${ns}\n`);

      // The YAML worker validates against the cluster's schema: a non-list containers field is marked.
      await page.getByRole("button", { name: "+ Create" }).click();
      await pasteInto(page, '[data-testid="create-dialog"]', "apiVersion: v1\nkind: Pod\nmetadata:\n  name: bad\nspec:\n  containers: 5\n");
      await expect(page.locator('[data-testid="create-dialog"] .squiggly-warning').first()).toBeVisible();
      // Monaco opens the hover after a delay and can drop it when the layout shifts, so hover again until it shows.
      const badToken = page.locator('[data-testid="create-dialog"] .view-line', { hasText: "containers" }).locator("span span", { hasText: /^5$/ });
      await expect(async () => {
        await page.mouse.move(0, 0);
        await badToken.hover();
        await expect(page.locator(".monaco-resizable-hover > .monaco-hover")).toContainText(/Incorrect type\. Expected "array"/, { timeout: 3000 });
      }).toPass({ timeout: 30_000 });
      await page.getByTestId("create-dialog").getByRole("button", { name: "Cancel" }).click();
      await createFromYaml(
        page,
        [
          "apiVersion: v1",
          "kind: Pod",
          "metadata:",
          "  name: luns-e2e-pod",
          `  namespace: ${ns}`,
          "spec:",
          "  terminationGracePeriodSeconds: 1",
          "  containers:",
          "  - name: main",
          "    image: busybox:1.36",
          "    imagePullPolicy: IfNotPresent",
          '    command: ["sh", "-c", "i=1; while [ $i -le 3000 ]; do echo line-$i; i=$((i+1)); done; sleep 3600"]',
          "",
        ].join("\n"),
      );

      // The search box filters server-side; the row turns Running.
      await page.getByTestId("search").fill(ns);
      const row = page.locator('.tr[data-name="luns-e2e-pod"]', { hasText: ns });
      await expect(row).toContainText("Running", { timeout: 90_000 });
      await shot(page, "03-filtered");

      // Detail panel streams the YAML.
      await row.click();
      await page.getByTestId("pane-yaml").click();
      await expect(page.locator('[data-testid="detail-yaml"] .view-lines')).toContainText("kind: Pod");
      await shot(page, "04-detail");

      // Logs: the tail shows the last line; scrolling to the top loads the full log.
      await page.getByTestId("action-logs").click();
      const logs = page.getByTestId("log-lines");
      await expect(logs).toContainText("line-3000");
      await shot(page, "05-logs-tail");
      await logs.evaluate((el) => (el.scrollTop = 0));
      await logs.hover();
      await page.mouse.wheel(0, -300);
      await expect(logs.locator(".log-head")).toContainText(/Start of the available log|rotated/i, { timeout: 30_000 });
      await logs.evaluate((el) => (el.scrollTop = 0));
      await expect(logs.locator(".linetext", { hasText: /^line-1$/ })).toBeVisible();
      await page.getByTestId("log-search").fill("line-2500");
      await page.getByTestId("log-search").press("Enter");
      await expect(page.getByTestId("log-matches")).toHaveText("1/1");
      await expect(logs.locator(".linetext", { hasText: /^line-2500$/ })).toBeVisible();
      await shot(page, "06-logs-full");
      // The line numbers of the current match and of the other matches stay readable on their highlights.
      await page.getByTestId("log-search").fill("");
      await page.getByTestId("log-search").fill("line-25");
      await page.getByTestId("log-search").press("Enter");
      await expect(page.getByTestId("log-matches")).toHaveText("1/111");
      await page.getByTestId("log-search").press("Enter");
      await expect(page.getByTestId("log-matches")).toHaveText("2/111");
      const cur = logs.locator(".logline-cur .lineno");
      await expect(cur).toHaveText("250");
      const other = logs.locator(".logline-match:not(.logline-cur) .lineno", { hasText: /^251$/ });
      await expect(other).toBeVisible();
      expect(await contrastOf(cur)).toBeGreaterThanOrEqual(4.5);
      expect(await contrastOf(other)).toBeGreaterThanOrEqual(4.5);
      expect(await contrastOf(logs.locator(".logline-cur .linetext"))).toBeGreaterThanOrEqual(4.5);
      await shot(page, "06b-logs-search-highlight");
      // Back to the end of the log, where the steps below expect it.
      await page.getByTestId("log-follow").check();
      await expect(logs.locator(".linetext", { hasText: /^line-3000$/ })).toBeVisible();

      // Exec: the terminal echoes a command's output.
      await page.getByTestId("action-shell").click();
      await expect(page.locator(".term-tab .phase").last()).toHaveText("running", { timeout: 30_000 });
      await page.getByTestId("terminal").last().click();
      // Wait for the prompt so typed input is not interleaved with shell startup.
      await expect.poll(() => page.evaluate(() => {
        const w = window as unknown as { __lunsTerms?: Record<string, { buffer: { active: { getLine(i: number): { translateToString(t: boolean): string } | undefined; length: number } } }> };
        const t = Object.values(w.__lunsTerms ?? {}).pop();
        if (!t) return "";
        const b = t.buffer.active;
        let out = "";
        for (let i = 0; i < b.length; i++) out += b.getLine(i)?.translateToString(true) ?? "";
        return out;
      })).toMatch(/[#$]\s*$/);
      await page.keyboard.type("echo luns-$((40+2))\n");
      await expect
        .poll(
          () =>
            page.evaluate(() => {
              type Buf = { length: number; getLine(i: number): { translateToString(trim: boolean): string } | undefined };
              const w = window as unknown as { __lunsTerms?: Record<string, { buffer: { active: Buf } }> };
              const terms = Object.values(w.__lunsTerms ?? {});
              return terms
                .map((t) => {
                  const b = t.buffer.active;
                  const out: string[] = [];
                  for (let i = 0; i < b.length; i++) out.push(b.getLine(i)?.translateToString(true) ?? "");
                  return out.join("\n");
                })
                .join("\n");
            }),
          { timeout: 20_000 },
        )
        .toMatch(/^luns-42$/m);
      // Ctrl+Shift+C copies the terminal selection to the clipboard.
      await app.evaluate(({ clipboard }) => clipboard.writeText(""));
      await page.evaluate(() => {
        type Term = { selectLines(start: number, end: number): void; buffer: { active: { length: number; getLine(i: number): { translateToString(trim: boolean): string } | undefined } } };
        const w = window as unknown as { __lunsTerms?: Record<string, Term> };
        const t = Object.values(w.__lunsTerms ?? {}).pop()!;
        const b = t.buffer.active;
        for (let i = 0; i < b.length; i++) if (b.getLine(i)?.translateToString(true) === "luns-42") t.selectLines(i, i);
      });
      await page.keyboard.press("Control+Shift+C");
      await expect.poll(() => app.evaluate(({ clipboard }) => clipboard.readText())).toBe("luns-42");
      await shot(page, "07-exec");

      // Killing the sidecar: main restarts it, the renderer reconnects and reopens its views,
      // and the dead exec session says so.
      const sidecarPid = execFileSync("ps", ["-A", "-o", "pid=,ppid=,comm="])
        .toString()
        .split("\n")
        .map((l) => l.trim().split(/\s+/))
        .find((f) => Number(f[1]) === app.process().pid && f[2]?.endsWith("luns-sidecar"))?.[0];
      expect(sidecarPid).toBeTruthy();
      process.kill(Number(sidecarPid), "SIGKILL");
      await expect(page.getByTestId("toast").filter({ hasText: "Backend restarted" })).toBeVisible({ timeout: 30_000 });
      await expect(page.locator(".term-tab .phase").last()).toHaveText("lost");
      await expect(page.getByTestId("resbody")).toHaveAttribute("data-state", "Synced", { timeout: 60_000 });
      await expect(row).toContainText("Running");
      await expect(page.locator('[data-testid="detail-yaml"] .view-lines')).toContainText("kind: Pod");
      await page.getByTestId("dock-tab").filter({ hasText: "Logs" }).click();
      await expect(logs).toContainText("line-3000");
      await shot(page, "08-after-restart");

      // Cmd+T from the menu opens a second tab on Pods.
      await app.evaluate(({ Menu }) => {
        const file = Menu.getApplicationMenu()!.items.find((i) => i.label === "File")!;
        file.submenu!.items.find((i) => i.label === "New Tab")!.click();
      });
      await expect(page.getByTestId("tab")).toHaveCount(2);
      await page.getByTestId("tab").first().click();

      // Evict asks for a plain confirmation; cancelling it does nothing.
      await page.getByRole("button", { name: "Evict" }).click();
      await expect(page.getByTestId("confirm-dialog")).toContainText("Evict pod");
      await expect(page.getByTestId("confirm-name")).toHaveCount(0);
      await page.getByTestId("confirm-dialog").getByRole("button", { name: "Cancel" }).click();
      await expect(page.getByTestId("confirm-dialog")).toHaveCount(0);

      // Deleting a pod asks for a plain confirmation naming the context, then removes the pod.
      await page.getByTestId("action-delete").click();
      await expect(page.getByTestId("confirm-name")).toHaveCount(0);
      await expect(page.getByTestId("confirm-dialog")).toContainText(ctxName);
      // The target summary values (context, namespace, name) start at the same x and share a font size.
      const cells = await page.locator('[data-testid="confirm-dialog"] .target td').evaluateAll((tds) =>
        tds.map((td) => {
          const r = document.createRange();
          r.selectNodeContents(td);
          return `${Math.round(r.getBoundingClientRect().left)} ${getComputedStyle(td).fontSize}`;
        }),
      );
      expect(new Set(cells).size, cells.join(", ")).toBe(1);
      await shot(page, "10-delete-confirm");
      await page.getByTestId("confirm-dialog").getByRole("button", { name: "Delete" }).click();
      await expect(page.getByTestId("toast").filter({ hasText: "Deleted" })).toBeVisible();

      // Deleting any other kind requires typing the object's name.
      await createFromYaml(page, `apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: luns-e2e-doomed\n  namespace: ${ns}\ndata:\n  a: b\n`);
      await page.getByTestId("sb-configmaps").click();
      await page.locator('.tr[data-name="luns-e2e-doomed"]').click();
      await page.getByTestId("action-delete").click();
      const doomed = page.getByTestId("confirm-dialog");
      await expect(doomed).toContainText(ns);
      await expect(doomed.getByRole("button", { name: "Delete" })).toBeDisabled();
      await page.getByTestId("confirm-name").fill("luns-e2e-doome");
      await expect(doomed.getByRole("button", { name: "Delete" })).toBeDisabled();
      await page.getByTestId("confirm-name").fill("luns-e2e-doomed");
      await shot(page, "11-delete-typed");
      await doomed.getByRole("button", { name: "Delete" }).click();
      await expect(page.getByTestId("toast").filter({ hasText: "Deleted configmaps" })).toBeVisible();
      await expect(page.locator('.tr[data-name="luns-e2e-doomed"]')).toHaveCount(0);

      // A Deployment whose pod waits on an init container, reads env from a ConfigMap and a Secret,
      // and logs a line with ANSI colours; a Secret with a binary key; and a suspended-capable CronJob.
      kubectl(["apply", "-n", ns, "-f", "-"], fixtures + "---\n" + m8Fixtures(storageClass.name, crdGroup));
      await page.getByTestId("sb-pods").click();
      await page.getByTestId("search").fill("luns-e2e-web");
      const webRow = page.locator('.tr[data-name^="luns-e2e-web-"]');
      // The Deployment and ReplicaSet controllers create the pod; a loaded CI runner can take longer than the click timeout.
      await expect(webRow).toBeVisible({ timeout: 120_000 });
      await webRow.click();
      await page.getByTestId("action-logs").click();
      const webLog = page.getByTestId("log-lines").last();
      await expect(page.getByTestId("log-state").last()).toHaveText("waiting");
      await expect(webLog.getByTestId("log-head")).toContainText("Waiting for the container to start");
      await shot(page, "12-log-waiting");
      // Once the container runs, its output replaces the waiting state, with SGR colours rendered.
      const ansiLine = webLog.locator(".linetext", { hasText: "red-alert plain bold-green" });
      await expect(ansiLine).toBeVisible({ timeout: 120_000 });
      await expect(ansiLine).not.toContainText("[31m");
      expect(await ansiLine.locator("span", { hasText: "red-alert" }).evaluate((e) => getComputedStyle(e).color)).toBe("rgb(255, 107, 107)");
      expect(await ansiLine.locator("span", { hasText: "bold-green" }).evaluate((e) => getComputedStyle(e).fontWeight)).toBe("700");
      await expect(page.getByTestId("log-state").last()).not.toHaveText("waiting");
      // Search matches the text without escape sequences and highlights the line.
      await page.getByTestId("log-search").last().fill("red-alert plain");
      await page.getByTestId("log-search").last().press("Enter");
      await expect(page.getByTestId("log-matches").last()).toHaveText("1/1");
      await expect(webLog.locator(".logline-cur")).toContainText("red-alert plain");
      await shot(page, "13-log-ansi");

      // Pod overview: owner chain, container states, resources with usage or the reason it is
      // unavailable, env, and events, all core sections.
      const detail = page.getByTestId("detail");
      await page.getByTestId("pane-overview").click();
      const podName = (await webRow.getAttribute("data-name"))!;
      await expect(detail.getByTestId("owner-link")).toHaveText(/^luns-e2e-web-[a-z0-9]+$/);
      await expect(detail.getByTestId("owner-chain-link")).toHaveText("luns-e2e-web");
      await expect(detail.locator('[data-section="Containers"] tr[data-row="main"]')).toContainText("running");
      const mainRes = detail.locator('[data-section="Resources"] tr[data-container="main"]');
      for (const q of ["10m", "100m", "16Mi", "64Mi"]) await expect(mainRes).toContainText(q);
      await expect(detail.getByTestId("metrics-note")).toContainText(/Usage (sampled|unavailable)/);
      const mainEnv = detail.getByTestId("env-main");
      const envRow = (name: string) => mainEnv.locator(`tr[data-env="${name}"]`);
      await expect(envRow("LITERAL")).toContainText("hello");
      await expect(envRow("FROM_CM")).toContainText("blue");
      await expect(envRow("CM_mode")).toContainText("fast");
      await expect(envRow("POD_NAME")).toContainText(podName);
      await expect(mainEnv).toContainText("envFrom ConfigMap luns-e2e-config prefix CM_");
      await expect(envRow("FROM_SECRET")).toContainText("••••");
      await expect(envRow("FROM_SECRET")).not.toContainText("s3cret-value");
      await envRow("FROM_SECRET").getByTestId("env-reveal").click();
      await expect(envRow("FROM_SECRET")).toContainText("s3cret-value");
      // Names are coloured by their prefix before the first "_"; names without one keep the text colour.
      const nameColor = (n: string) => envRow(n).locator("td").first().evaluate((el) => getComputedStyle(el).color);
      const rgbOf = (hex: string) => `rgb(${hexToRgb(hex).map((v) => Math.round(v * 255)).join(", ")})`;
      expect(await nameColor("CM_color")).toBe(rgbOf(colorFor("CM")));
      expect(await nameColor("CM_mode")).toBe(rgbOf(colorFor("CM")));
      expect(await nameColor("FROM_CM")).toBe(rgbOf(colorFor("FROM")));
      expect(await nameColor("LITERAL")).not.toBe(await nameColor("CM_color"));
      // Env rows are key and value only; the source description is the name's title.
      await expect(envRow("FROM_CM")).not.toContainText("configMapKeyRef");
      await expect(envRow("FROM_CM").locator("td").first()).toHaveAttribute("title", /configMapKeyRef luns-e2e-config/);
      await expect(detail.locator('[data-section="Events"] [data-testid="related"]')).toContainText("Started");
      await shot(page, "14-pod-overview");
      await detail.locator(".detail-overview").evaluate((e) => (e.scrollTop = 0));
      await shot(page, "14-pod-overview-top");
      // An envFrom line links to its ConfigMap; Back returns to the pod.
      await mainEnv.getByTestId("envfrom-link").filter({ hasText: "luns-e2e-config" }).click();
      await expect(detail.locator(".detail-kind")).toHaveText("ConfigMap");
      await detail.getByTestId("detail-back").click();
      await expect(detail.getByTestId("env-main")).toBeVisible();

      // The owner chain: pod to ReplicaSet to Deployment, and Back.
      await detail.getByTestId("owner-link").click();
      await expect(detail.locator(".detail-kind")).toHaveText("ReplicaSet");
      await expect(detail.locator('[data-section="Pods"] [data-testid="related"]')).toContainText(podName);
      await detail.getByTestId("owner-link").click();
      await expect(detail.locator(".detail-kind")).toHaveText("Deployment");
      const counts = detail.locator('[data-section="Replicas"]');
      for (const l of ["Desired", "Updated", "Ready", "Available"]) await expect(counts.locator(`[data-field="${l}"] .ov-v`)).toHaveText("1");
      await expect(detail.locator('[data-section="Conditions"] tr[data-row="Progressing"]')).toContainText("NewReplicaSetAvailable");
      const rsRow = detail.locator('[data-section="Replica sets"] [data-testid="related"] tbody tr');
      await expect(rsRow).toHaveCount(1);
      await expect(rsRow.locator("td").nth(0)).toHaveText("1");
      await shot(page, "15-deployment-overview");
      await rsRow.click();
      await expect(detail.locator(".detail-kind")).toHaveText("ReplicaSet");
      await page.getByTestId("detail-back").click();
      await expect(detail.locator(".detail-kind")).toHaveText("Deployment");

      // Secret overview: values masked until revealed, per key or all at once, and copied per key.
      await page.getByTestId("sb-secrets").click();
      await page.getByTestId("search").fill("luns-e2e-secret");
      await page.locator('.tr[data-name="luns-e2e-secret"]').click();
      const secretRow = (key: string) => detail.locator(`[data-testid="secret-data"] tr[data-key="${key}"]`);
      await expect(secretRow("password")).toContainText("••••");
      await expect(secretRow("blob")).toContainText("binary, 1 bytes");
      await secretRow("password").getByTestId("secret-reveal").click();
      await expect(secretRow("password")).toContainText("s3cret-value");
      await expect(secretRow("token")).not.toContainText("token-123");
      await detail.getByTestId("secret-reveal-all").click();
      await expect(secretRow("token")).toContainText("token-123");
      await expect(secretRow("blob")).toContainText("/w==");
      await shot(page, "16-secret-overview");
      await app.evaluate(({ clipboard }) => clipboard.writeText(""));
      await secretRow("token").getByTestId("secret-copy").click();
      await expect.poll(() => app.evaluate(({ clipboard }) => clipboard.readText())).toBe("token-123");

      // CronJob overview: suspend and resume in one click each, trigger a job, and follow it.
      await page.getByTestId("sb-cronjobs").click();
      await page.getByTestId("search").fill("luns-e2e-cron");
      await page.locator('.tr[data-name="luns-e2e-cron"]').click();
      const cronState = detail.locator('[data-section="Cron job"] [data-field="State"] .ov-v');
      const action = (id: string) => detail.locator(`[data-testid="ov-action"][data-action="${id}"]`);
      await expect(cronState).toHaveText("Active");
      await action("suspend").click();
      await expect(cronState).toHaveText("Suspended");
      await expect(action("resume")).toHaveText("Resume");
      await expect(page.locator('.tr[data-name="luns-e2e-cron"]')).toContainText("True");
      await action("resume").click();
      await expect(cronState).toHaveText("Active");
      await action("trigger").click();
      await expect(page.getByTestId("toast").filter({ hasText: /Created job [^/]+\/luns-e2e-cron-/ })).toBeVisible();
      const jobRow = detail.locator('[data-section="Jobs"] tr.ov-mark');
      await expect(jobRow).toHaveAttribute("data-name", /^luns-e2e-cron-/);
      await shot(page, "17-cronjob-overview");
      await jobRow.click();
      await expect(detail.locator(".detail-kind")).toHaveText("Job");
      await expect(detail.getByTestId("owner-link")).toHaveText("luns-e2e-cron");
      await expect(detail.locator('[data-section="Job"] [data-field="Succeeded"] .ov-v')).toHaveText("1/1", { timeout: 120_000 });
      await expect(detail.locator('[data-section="Job"] [data-field="Duration"] .ov-v')).toHaveText(/^\d+s$/);
      await expect(detail.locator('[data-section="Pods"] [data-testid="related"]')).toContainText("luns-e2e-cron-");
      await shot(page, "18-job-overview");

      // M8 overviews built by core. open selects a kind in the sidebar and opens one object.
      const openObj = async (sb: string, name: string, kind: string) => {
        await page.getByTestId(sb).click();
        await page.getByTestId("search").fill(name);
        // The Name cell: the middle of a row can be the Namespace link, which filters instead.
        await page.locator(`.tr[data-name="${name}"] .td`).first().click();
        await expect(detail.locator(".detail-name")).toHaveText(name);
        await expect(detail.locator(".detail-kind")).toHaveText(kind);
        await expect(detail.getByTestId("overview")).toBeVisible();
      };
      const sec = (title: string) => detail.locator(`[data-section="${title}"]`);
      const field = (title: string, label: string) => sec(title).locator(`[data-field="${label}"]`);
      const back = async (kind: string) => {
        await detail.getByTestId("detail-back").click();
        await expect(detail.locator(".detail-kind")).toHaveText(kind);
      };

      // ConfigMap: one block per key with copy, and Used by lists the Deployment and its pod with each usage.
      await openObj("sb-configmaps", "luns-e2e-config", "ConfigMap");
      await expect(sec("Data").locator('[data-text="color"] [data-testid="text-value"]')).toHaveText("blue");
      await expect(sec("Data").locator('[data-text="mode"] [data-testid="text-value"]')).toHaveText("fast");
      await app.evaluate(({ clipboard }) => clipboard.writeText(""));
      await sec("Data").locator('[data-text="color"]').getByTestId("text-copy").click();
      await expect.poll(() => app.evaluate(({ clipboard }) => clipboard.readText())).toBe("blue");
      const usedBy = sec("Used by").getByTestId("used-by");
      await usedBy.scrollIntoViewIfNeeded();
      await expect(usedBy).toHaveAttribute("data-state", "loaded", { timeout: 30_000 });
      const deployUse = usedBy.locator('tr[data-kind="Deployment"][data-name="luns-e2e-web"]');
      const podUse = usedBy.locator(`tr[data-kind="Pod"][data-name="${podName}"]`);
      await expect(deployUse).toContainText("env FROM_CM from key color in container main");
      await expect(deployUse).toContainText("envFrom in container main");
      await expect(podUse).toContainText("env FROM_CM from key color in container main");
      await expect(podUse).toContainText(/controlled by ReplicaSet luns-e2e-web-[a-z0-9]+/);
      await expect(usedBy.getByTestId("used-by-error")).toHaveCount(0);
      await shot(page, "20-configmap-overview");
      // A Used by link opens the pod; Back returns.
      await podUse.getByTestId("used-by-link").click();
      await expect(detail.locator(".detail-name")).toHaveText(podName);
      await back("ConfigMap");

      // A long value starts folded to a few lines; binary keys show their size; a volume counts as usage.
      await openObj("sb-configmaps", "luns-e2e-files", "ConfigMap");
      const conf = sec("Data").locator('[data-text="app.conf"]');
      await expect(conf.getByTestId("text-value")).toContainText("line 6 = value-6");
      await expect(conf.getByTestId("text-value")).not.toContainText("line 10 = value-10");
      await conf.getByTestId("text-expand").click();
      await expect(conf.getByTestId("text-value")).toContainText("line 10 = value-10");
      await expect(sec("Data").locator('[data-text="logo.bin"]')).toContainText("binary, 5 bytes");
      await expect(sec("Data").locator('[data-text="logo.bin"]').getByTestId("text-copy")).toHaveCount(0);
      await sec("Used by").scrollIntoViewIfNeeded();
      await expect(sec("Used by").locator('tr[data-kind="Deployment"]')).toContainText("volume files in container main");

      // Service: fields, ports, selector chips, and live EndpointSlices and pods lists.
      await openObj("sb-services", "luns-e2e-svc", "Service");
      await expect(field("Service", "Type")).toContainText("ClusterIP");
      await expect(field("Service", "Cluster IPs")).toContainText(/\d+\.\d+\.\d+\.\d+/);
      const port = sec("Ports").locator('tr[data-row="http"]');
      for (const t of ["80", "8080", "TCP"]) await expect(port).toContainText(t);
      await expect(sec("Selector").locator('.kv-chip[data-key="app"]')).toHaveText("app=luns-e2e-web");
      await expect(sec("Endpoint slices").locator("tbody tr")).toHaveCount(1);
      await expect(sec("Endpoint slices").locator("tbody tr")).toHaveAttribute("data-name", /^luns-e2e-svc-/);
      await expect(sec("Pods").locator(`tr[data-name="${podName}"]`)).toContainText("Running");
      await shot(page, "21-service-overview");
      await sec("Pods").locator(`tr[data-name="${podName}"]`).click();
      await expect(detail.locator(".detail-kind")).toHaveText("Pod");
      await back("Service");

      // Ingress: the rule's backend links to the Service, and the TLS host to its Secret.
      await openObj("sb-ingresses", "luns-e2e-ing", "Ingress");
      const rule = sec("Rules").locator('tr[data-row="web.luns-e2e.test"]');
      await expect(rule).toContainText("Prefix");
      await expect(sec("TLS").getByTestId("ov-link")).toHaveText("luns-e2e-tls");
      await expect(field("Ingress", "Class")).toHaveText(/luns-e2e-none/);
      await shot(page, "22-ingress-overview");
      await rule.getByTestId("ov-link").filter({ hasText: "luns-e2e-svc:http" }).click();
      await expect(detail.locator(".detail-kind")).toHaveText("Service");
      await expect(detail.locator(".detail-name")).toHaveText("luns-e2e-svc");
      await back("Ingress");

      // NetworkPolicy: policy types, rules with peers and ports, and the pods it selects.
      await openObj("sb-networkpolicies", "luns-e2e-np", "NetworkPolicy");
      await expect(field("Network policy", "Policy types")).toContainText("Ingress");
      await expect(sec("Pod selector").locator(".kv-chip")).toHaveText("app=luns-e2e-web");
      await expect(sec("Ingress rules").locator('tr[data-row="1"]')).toContainText("pods: role=frontend");
      await expect(sec("Ingress rules").locator('tr[data-row="1"]')).toContainText("TCP/8080");
      await expect(sec("Selected pods").locator(`tr[data-name="${podName}"]`)).toBeVisible();
      await shot(page, "23-networkpolicy-overview");

      // PVC: phase (Pending until a pod mounts it, or Bound) and a link to the default StorageClass.
      await openObj("sb-persistentvolumeclaims", "luns-e2e-pvc", "PersistentVolumeClaim");
      await expect(field("Claim", "Phase")).toHaveText(/Phase\s*(Pending|Bound)/);
      await expect(field("Claim", "Requested")).toContainText("1Mi");
      await expect(field("Claim", "Storage class").getByTestId("ov-link")).toHaveText(storageClass.name);
      await field("Claim", "Storage class").getByTestId("ov-link").click();
      await expect(detail.locator(".detail-kind")).toHaveText("StorageClass");
      await expect(detail.locator(".detail-name")).toHaveText(storageClass.name);
      await expect(field("Storage class", "Provisioner")).toContainText(storageClass.provisioner);
      await back("PersistentVolumeClaim");
      await sec("Used by").scrollIntoViewIfNeeded();
      await expect(sec("Used by").getByTestId("used-by")).toHaveAttribute("data-state", "loaded", { timeout: 30_000 });
      await shot(page, "24-pvc-overview");

      // A custom resource gets the generic sections: labels, and annotations collapsed until clicked.
      await page.locator(".sb-title", { hasText: `${crdGroup} (` }).click();
      await openObj("sb-widgets", "luns-e2e-widget", "Widget");
      await expect(sec("Labels").locator(".kv-chip")).toHaveText("tier=edge");
      const ann = sec("Annotations");
      await expect(ann).toHaveAttribute("data-open", "false");
      await expect(ann.locator(".kv-chip")).toHaveCount(0);
      await ann.getByTestId("section-toggle").click();
      await expect(ann).toHaveAttribute("data-open", "true");
      const lastApplied = ann.locator('.kv-chip[data-key="kubectl.kubernetes.io/last-applied-configuration"]');
      await expect(lastApplied).toContainText(/\+[\d,]+ chars/);
      await lastApplied.click();
      await expect(lastApplied).toContainText("X-Luns");
      await shot(page, "25-custom-resource-overview");

      // Workload logs: a Deployment's merged log, opened from its table row and from its detail.
      // Each pod prints 1500 lines at once, then a paced tick, and a second container a paced line.
      kubectl(["apply", "-n", ns, "-f", "-"], multiFixture);
      const multiPods = () =>
        kubectl(["get", "pods", "-n", ns, "-l", "app=luns-e2e-multi", "--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}"])
          .split(" ")
          .filter(Boolean)
          .sort();
      await expect.poll(() => multiPods().length, { timeout: 120_000 }).toBe(2);
      const [podA, podB] = multiPods();
      const shortOf = (pod: string) => pod.split("-").pop()!;
      await page.getByTestId("sb-deployments").click();
      await page.getByTestId("search").fill("luns-e2e-multi");
      const multiRow = page.locator('.tr[data-name="luns-e2e-multi"]');
      await multiRow.locator(".td").first().click();
      await expect(detail.locator(".detail-kind")).toHaveText("Deployment");
      await detail.getByTestId("action-logs").click();
      const multiTab = page.getByTestId("dock-tab").last();
      await expect(multiTab).toContainText("Logs");
      await expect(multiTab).toContainText("deploy/luns-e2e-multi");
      // The newest log tab; locators resolve again after the first one closes.
      const mtab = page.locator(".log-tab").last();
      const mlog = mtab.getByTestId("log-lines");
      const lineOf = (text: string) => mlog.locator(".logline", { hasText: text });
      await expect(lineOf(`tick-`).filter({ hasText: podA }).first()).toBeVisible({ timeout: 30_000 });
      await multiTab.locator(".tab-x").click();
      // The row's context menu opens the same log.
      await multiRow.locator(".td").first().click({ button: "right" });
      await page.getByTestId("row-logs").click();
      await expect(page.getByTestId("dock-tab").last()).toContainText("deploy/luns-e2e-multi");
      // The pods strip lists both pods as following, with both containers.
      const podStrip = mtab.getByTestId("log-pods");
      const podChip = (pod: string) => podStrip.locator(`[data-testid="log-pod"][data-pod="${pod}"]`);
      await expect(podChip(podA)).toHaveAttribute("data-state", "Following");
      await expect(podChip(podB)).toHaveAttribute("data-state", "Following");
      await expect(podChip(podA)).toContainText(`${shortOf(podA)}following`);
      await expect(podStrip.getByTestId("log-container")).toHaveText(["app", "side"]);
      // Lines of both pods carry a prefix with the pod's short name and container, in the pod's colour.
      for (const pod of [podA, podB]) {
        const src = lineOf("tick-").filter({ hasText: pod }).last().getByTestId("log-src");
        await expect(src).toHaveText(`${shortOf(pod)}/app`, { timeout: 30_000 });
        expect(await src.evaluate((e) => getComputedStyle(e).color)).toBe(rgbOf(colorFor(pod)));
      }
      await expect(lineOf("side ").first().getByTestId("log-src")).toHaveText(/\/side$/);
      // Messages start at the same x on every line, whatever the prefix.
      const textLefts = await mlog.locator(".logline .linetext").evaluateAll((els) => [...new Set(els.map((e) => Math.round(e.getBoundingClientRect().left)))]);
      expect(textLefts).toHaveLength(1);
      await shot(page, "27-workload-log");
      // Picking one pod hides the other's lines; search keeps working on the narrowed log.
      await podChip(podA).click();
      await expect(mtab.getByTestId("log-count")).toContainText(" of ");
      await expect(lineOf("tick-").filter({ hasText: podA }).first()).toBeVisible();
      await expect(mlog.getByTestId("log-src").filter({ hasText: shortOf(podB) })).toHaveCount(0);
      const msearch = mtab.getByTestId("log-search");
      await msearch.fill(`burst-1400 ${podB}`);
      await msearch.press("Enter");
      await expect(mtab.getByTestId("log-matches")).toHaveText("no matches");
      await msearch.fill(`burst-1400 ${podA}`);
      await msearch.press("Enter");
      await expect(mtab.getByTestId("log-matches")).toHaveText("1/1");
      await expect(mlog.locator(".logline-cur")).toContainText(`burst-1400 ${podA}`);
      await shot(page, "28-workload-log-one-pod");
      await msearch.fill("");
      await expect(mtab.getByTestId("log-matches")).toHaveCount(0);
      await mtab.getByTestId("log-sources-clear").click();
      await expect(mtab.getByTestId("log-count")).not.toContainText(" of ");
      await mtab.getByTestId("log-follow").check();
      // Scaling up adds a pod that joins the log with its whole output.
      kubectl(["scale", "-n", ns, "deployment/luns-e2e-multi", "--replicas=3"]);
      await expect.poll(() => multiPods().length, { timeout: 120_000 }).toBe(3);
      const podC = multiPods().find((p) => p !== podA && p !== podB)!;
      await expect(podChip(podC)).toHaveAttribute("data-state", "Following", { timeout: 30_000 });
      await expect(lineOf("tick-").filter({ hasText: podC }).last().getByTestId("log-src")).toHaveText(`${shortOf(podC)}/app`, { timeout: 30_000 });
      // A deleted pod is marked gone, and its lines stay.
      kubectl(["delete", "pod", "-n", ns, podB, "--wait=false"]);
      await expect(podChip(podB)).toHaveAttribute("data-state", "Gone", { timeout: 60_000 });
      await expect(podChip(podB)).toContainText("gone");
      await podChip(podB).click();
      await expect(lineOf(`tick-`).filter({ hasText: podB }).first()).toBeVisible();
      await shot(page, "29-workload-log-gone");
      await podChip(podB).click();
      await expect(mtab.getByTestId("log-count")).not.toContainText(" of ");
      // Scrolling to the top loads every pod's full log, merged by time with the lines of the gone pod,
      // so the first line of a pod that was open from the start appears. Follow goes off first: with it on,
      // a line that arrives before the scroll event pins the view to the bottom again.
      await mtab.getByTestId("log-follow").uncheck();
      await mlog.evaluate((el) => (el.scrollTop = 0));
      await mlog.hover();
      await page.mouse.wheel(0, -300);
      await expect(mlog.getByTestId("log-head")).toContainText(/Start of the available logs|rotated/i, { timeout: 30_000 });
      await mlog.evaluate((el) => (el.scrollTop = 0));
      await expect(mlog.locator(".logline").first().locator(".linetext")).toHaveText(/^burst-\d+ luns-e2e-multi-/);
      await msearch.fill(`burst-1 ${podA}`);
      await msearch.press("Enter");
      await expect(mtab.getByTestId("log-matches")).toHaveText("1/1");
      await expect(mlog.locator(".logline-cur .linetext")).toHaveText(`burst-1 ${podA}`);
      await shot(page, "30-workload-log-history");
      // Download writes the prefixed lines of the current pods; the toast says deleted pods are left out.
      const dl = path.join(userData, "multi.log");
      await app.evaluate(({ dialog }, file) => {
        dialog.showSaveDialog = (async () => ({ canceled: false, filePath: file })) as typeof dialog.showSaveDialog;
      }, dl);
      await mtab.getByRole("button", { name: "Download" }).click();
      await expect(page.getByTestId("toast").filter({ hasText: "Deleted pods are not included" })).toBeVisible({ timeout: 60_000 });
      const saved = fs.readFileSync(dl, "utf8");
      expect(saved).toContain(`[${shortOf(podA)}/app] burst-1 ${podA}\n`);
      expect(saved).toContain(`[${shortOf(podC)}/side] side ${podC}\n`);
      expect(saved).not.toContain(podB);

      // Node: fields, conditions with ages and local times, capacity, and its pods. Annotations stay
      // expanded, as chosen on the custom resource.
      await page.getByTestId("sb-nodes").click();
      await page.locator(".tr[data-key] .td").first().click();
      await expect(detail.locator(".detail-kind")).toHaveText("Node");
      await expect(field("Node", "Schedulable")).toContainText("Yes");
      await expect(field("System info", "Kubelet")).toContainText(/v1\./);
      const ready = sec("Conditions").locator('tr[data-row="Ready"]');
      await expect(ready.locator(".st-ok")).toHaveText("True");
      await expect(ready.locator(".ov-time")).toHaveText(/^\S+ ago \d{2}[-:]\d{2}/);
      await expect(sec("Conditions").locator('tr[data-row="MemoryPressure"] .st-ok')).toHaveText("False");
      await expect(sec("Capacity").locator('tr[data-row="cpu"] td')).toHaveCount(3);
      await expect(sec("Annotations")).toHaveAttribute("data-open", "true");
      await expect(sec("Pods").getByTestId("related").locator("tbody tr").first()).toBeVisible({ timeout: 30_000 });
      await sec("Conditions").scrollIntoViewIfNeeded();
      await shot(page, "26-node-overview");

      // A short window with the detail panel open and the dock dragged to the top keeps the list,
      // its toolbar, the dock tab strip, and the dock apart, each at a usable size.
      await page.setViewportSize({ width: 1100, height: 520 });
      const split = (await page.locator(".splitter-h").boundingBox())!;
      await page.mouse.move(split.x + 200, split.y + 2);
      await page.mouse.down();
      await page.mouse.move(split.x + 200, 5, { steps: 10 });
      await page.mouse.up();
      const rect = (sel: string) =>
        page.locator(sel).first().evaluate((e) => {
          const r = e.getBoundingClientRect();
          return { top: r.top, bottom: r.bottom, left: r.left, right: r.right, width: r.width, height: r.height, client: (e as HTMLElement).clientHeight };
        });
      const [resmain, toolbar, resbody, dockBox, strip, status] = await Promise.all([".resmain", ".toolbar", ".resbody", ".dock", ".dock-tabs-scroll", ".statusbar"].map(rect));
      expect(resmain.width).toBeGreaterThanOrEqual(320);
      expect(resbody.height).toBeGreaterThanOrEqual(60);
      expect(toolbar.bottom).toBeLessThanOrEqual(dockBox.top + 1);
      expect(resmain.bottom).toBeLessThanOrEqual(dockBox.top + 1);
      expect(dockBox.bottom).toBeLessThanOrEqual(status.top + 1);
      expect(strip.client).toBe(Math.round(strip.height));
      const tabBoxes = await page.getByTestId("dock-tab").evaluateAll((els) => els.map((e) => e.getBoundingClientRect()).map((r) => [r.top, r.height]));
      expect(tabBoxes.length).toBeGreaterThanOrEqual(3);
      for (const [top, height] of tabBoxes) {
        expect(top).toBeCloseTo(strip.top, 0);
        expect(height).toBeCloseTo(strip.height, 0);
      }
      await shot(page, "19-short-window-dock");
      await page.setViewportSize({ width: 1500, height: 920 });
    } catch (e) {
      // CI captures no page snapshot for Electron, so save a screenshot and the page text before closing.
      await page.screenshot({ path: test.info().outputPath("failure.png") }).catch(() => {});
      const text = await page.evaluate(() => document.body.innerText).catch(() => "");
      fs.writeFileSync(test.info().outputPath("failure-text.txt"), text);
      throw e;
    } finally {
      // The namespace is deleted even when close fails the test on renderer errors.
      try {
        await close(app, userData);
      } finally {
        for (const obj of [["namespace", ns], ["crd", `widgets.${crdGroup}`]]) {
          try {
            execFileSync("kubectl", ["--kubeconfig", kubeconfig, "delete", ...obj, "--wait=false", "--ignore-not-found"], { stdio: "ignore" });
          } catch {
            // Best effort cleanup.
          }
        }
      }
    }
  });

  // A detail opened from a table row shows the row's fields while the detail data, delayed on the
  // socket to the sidecar, is on its way. A workload log, whose history the sidecar holds back for
  // six seconds, streams live lines first; the history then merges in above them, which keeps the
  // view at the bottom while it follows and keeps the visible lines in place after a scroll up.
  test("a detail shows its row at once, and a workload log follows before its history", async () => {
    const ns = `luns-fast-${Date.now().toString(36)}`;
    const userData = scratch("userdata");
    kubectl(["create", "namespace", ns]);
    const env = {
      KUBECONFIG: kubeconfig,
      LUNS_CONFIG: path.join(userData, "config.yaml"),
      LUNS_USER_DATA_DIR: userData,
      LUNS_TEST_LOG_HISTORY_DELAY: "6s",
    };
    const { app, page } = await launch(env);
    try {
      kubectl(["apply", "-n", ns, "-f", "-"], fastFixture);
      const running = () =>
        kubectl(["get", "pods", "-n", ns, "-l", "app=luns-fast", "--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}"])
          .split(" ")
          .filter(Boolean);
      await expect.poll(() => running().length, { timeout: 120_000 }).toBe(2);
      // Hold detail events and get results for three seconds while slow is set.
      let slow = true;
      await page.routeWebSocket(/\/ws$/, (ws) => {
        const server = ws.connectToServer();
        const gets = new Set<number>();
        ws.onMessage((m) => {
          if (typeof m === "string") {
            try {
              const j = JSON.parse(m) as { id?: number; method?: string };
              if (j.method === "get" && j.id !== undefined) gets.add(j.id);
            } catch {
              // Not JSON; pass it on.
            }
          }
          server.send(m);
        });
        server.onMessage((m) => {
          let hold = false;
          if (slow && typeof m === "string") {
            try {
              const j = JSON.parse(m) as { id?: number; event?: { type?: string } };
              hold = j.event?.type === "detail" || (j.id !== undefined && gets.has(j.id));
            } catch {
              // Not JSON; pass it on.
            }
          }
          if (hold) setTimeout(() => ws.send(m), 3000);
          else ws.send(m);
        });
      });
      await page.reload();
      const ctxName = execFileSync("kubectl", ["--kubeconfig", kubeconfig, "config", "current-context"]).toString().trim();
      await page.getByTestId(`ctx-${ctxName}`).click();
      await expect(page.getByTestId("resbody")).toHaveAttribute("data-state", "Synced", { timeout: 60_000 });
      await page.getByTestId("sb-deployments").click();
      await page.getByTestId("search").fill("luns-fast");
      const row = page.locator('.tr[data-name="luns-fast"]');
      await expect(row).toContainText("2/2", { timeout: 60_000 });
      const detail = page.getByTestId("detail");
      const clicked = Date.now();
      await row.locator(".td").first().click();
      const known = detail.getByTestId("detail-placeholder");
      await expect(known.locator('[data-field="Namespace"]')).toContainText(ns, { timeout: 1500 });
      await expect(known.locator('[data-field="Ready"]')).toContainText("2/2", { timeout: 1500 });
      expect(Date.now() - clicked).toBeLessThan(2000);
      await expect(detail.locator(".detail-kind")).toHaveText("Deployment");
      await shot(page, "31-detail-placeholder");
      await expect(detail.getByTestId("overview")).toBeVisible({ timeout: 15_000 });
      await expect(known).toHaveCount(0);
      slow = false;

      // Live lines while the history waits; following stays at the bottom when it merges.
      const tab = page.locator(".log-tab").last();
      const logEl = tab.getByTestId("log-lines");
      const head = logEl.getByTestId("log-head");
      const atBottom = () => logEl.evaluate((el) => el.scrollTop + el.clientHeight >= el.scrollHeight - 32);
      await detail.getByTestId("action-logs").click();
      await expect(head).toContainText("Loading the recent lines of each container: 0 of 2", { timeout: 10_000 });
      await expect(logEl.locator(".logline", { hasText: "tick-" }).first()).toBeVisible({ timeout: 10_000 });
      await expect(logEl.locator(".logline", { hasText: "burst-" })).toHaveCount(0);
      await shot(page, "32-log-before-history");
      await expect(head).toContainText(/Start of the available logs|rotated/, { timeout: 20_000 });
      await expect(tab.getByTestId("log-follow")).toBeChecked();
      expect(await atBottom()).toBe(true);
      await page.getByTestId("dock-tab").last().locator(".tab-x").click();

      // After a scroll up, the lines on screen stay when the history merges above them.
      await detail.getByTestId("action-logs").click();
      await expect(head).toContainText("Loading the recent lines of each container: 0 of 2", { timeout: 10_000 });
      await expect.poll(() => tab.getByTestId("log-count").innerText(), { timeout: 10_000 }).toMatch(/^([6-9]\d|\d{3,}) lines/);
      await logEl.evaluate((el) => (el.scrollTop = 48));
      await expect(tab.getByTestId("log-follow")).not.toBeChecked();
      // firstVisible is the text of the first line whose top is inside the list, and its offset.
      const firstVisible = () =>
        logEl.evaluate((el) => {
          const top = el.getBoundingClientRect().top + 22;
          for (const l of el.querySelectorAll(".logline")) {
            const r = l.getBoundingClientRect();
            const text = (l.querySelector(".linetext") as HTMLElement | null)?.innerText ?? "";
            if (r.top >= top - 1 && text) return { text, at: Math.round(r.top - top) };
          }
          return null;
        });
      const before = await firstVisible();
      expect(before?.text).toMatch(/^tick-\d+ luns-fast-/);
      await expect(head).toContainText(/Start of the available logs|rotated/, { timeout: 20_000 });
      await expect.poll(firstVisible, { timeout: 5_000 }).toEqual(before);
      await shot(page, "33-log-after-history");
    } catch (e) {
      await page.screenshot({ path: test.info().outputPath("failure.png") }).catch(() => {});
      throw e;
    } finally {
      try {
        await close(app, userData);
      } finally {
        try {
          execFileSync("kubectl", ["--kubeconfig", kubeconfig, "delete", "namespace", ns, "--wait=false", "--ignore-not-found"], { stdio: "ignore" });
        } catch {
          // Best effort cleanup.
        }
      }
    }
  });
});

test("corrupt saved state is discarded, and repeated failed startups enter safe mode", async () => {
  const userData = scratch("state");
  const kc = path.join(userData, "empty-kubeconfig");
  fs.writeFileSync(kc, "apiVersion: v1\nkind: Config\nclusters: []\ncontexts: []\nusers: []\n");
  const env = { KUBECONFIG: kc, LUNS_CONFIG: path.join(userData, "config.yaml"), LUNS_USER_DATA_DIR: userData };

  fs.writeFileSync(path.join(userData, "state.json"), "{not json");
  let { app, page } = await launch(env);
  await expect(page.getByTestId("banner-state-notice")).toContainText("Saved UI state was discarded");
  await expect(page.getByTestId("banner-safe-mode")).toHaveCount(0);
  await close(app, userData);

  // A version 1 file from before column layouts still loads; an unknown version is discarded.
  // Each short launch counts as a failed startup, so the counter is reset to stay out of safe mode.
  const healthy = () => fs.writeFileSync(path.join(userData, "startup.json"), JSON.stringify({ consecutiveFailures: 0 }));
  const v1 = { version: 1, tabs: [{ context: "gone", gvr: { group: "", version: "v1", resource: "pods" }, namespaces: [], search: { query: "", caseSensitive: false, regex: false }, sort: { column: "", desc: false }, showWide: true }], activeTab: 0, columnWidths: { "/v1/pods": { Name: 300 } } };
  fs.writeFileSync(path.join(userData, "state.json"), JSON.stringify(v1));
  healthy();
  ({ app, page } = await launch(env));
  await expect(page.getByTestId("tab")).toHaveCount(1);
  await expect(page.getByTestId("banner-state-notice")).toHaveCount(0);
  await close(app, userData);
  fs.writeFileSync(path.join(userData, "state.json"), JSON.stringify({ ...v1, version: 99 }));
  healthy();
  ({ app, page } = await launch(env));
  await expect(page.getByTestId("banner-state-notice")).toContainText("unknown version 99");
  await expect(page.getByTestId("tab")).toHaveCount(0);
  await close(app, userData);

  // Two startups that never reported healthy: the third starts in safe mode.
  fs.writeFileSync(path.join(userData, "startup.json"), JSON.stringify({ consecutiveFailures: 2 }));
  ({ app, page } = await launch(env));
  await expect(page.getByTestId("banner-safe-mode")).toBeVisible();
  await expect(page.locator(".statusbar")).toContainText("SAFE MODE");
  await expect(page.locator(".statusbar")).toContainText("backend connected");
  // The context column stays narrow: "connect all" sits below the heading and fits inside it.
  const hb = await page.getByTestId("hotbar").evaluate((el) => {
    const head = el.querySelector(".hotbar-head > span")!.getBoundingClientRect();
    const btn = el.querySelector(".hotbar-head button")!.getBoundingClientRect();
    const box = el.getBoundingClientRect();
    return { width: box.width, below: btn.top >= head.bottom, inside: btn.left >= box.left && btn.right <= box.right };
  });
  expect(hb).toEqual({ width: expect.any(Number), below: true, inside: true });
  expect(hb.width).toBeLessThanOrEqual(120);
  await shot(page, "09-safe-mode");

  // Help > Copy Diagnostics puts sidecar diagnostics and app versions on the clipboard.
  await app.evaluate(({ Menu, clipboard }) => {
    clipboard.writeText("");
    const help = Menu.getApplicationMenu()!.items.find((i) => i.label === "Help")!;
    help.submenu!.items.find((i) => i.label === "Copy Diagnostics")!.click();
  });
  // A packaged sidecar carries the version of gui/package.json; one built by make build reports dev.
  const sidecarVersion = process.env.LUNS_E2E_APP ? JSON.parse(fs.readFileSync(path.join(guiDir, "package.json"), "utf8")).version : "dev";
  await expect.poll(() => app.evaluate(({ clipboard }) => clipboard.readText())).toContain(`== sidecar diagnostics ==\nluns sidecar ${sidecarVersion},`);
  expect(await app.evaluate(({ clipboard }) => clipboard.readText())).toMatch(/^luns [0-9.]+\n/);
  await close(app, userData);
});

test("an overflowing tab bar keeps its tabs whole and scrolls with the wheel", async () => {
  const userData = scratch("tabbar");
  const kc = path.join(userData, "empty-kubeconfig");
  fs.writeFileSync(kc, "apiVersion: v1\nkind: Config\nclusters: []\ncontexts: []\nusers: []\n");
  const env = { KUBECONFIG: kc, LUNS_CONFIG: path.join(userData, "config.yaml"), LUNS_USER_DATA_DIR: userData };
  // Enough tabs to overflow the bar several times over, with the last one active.
  const tabs = Array.from({ length: 30 }, (_, i) => ({
    context: `context-${i}`,
    gvr: { group: "apps", version: "v1", resource: "deployments" },
    namespaces: [`namespace-${i}`],
    search: { query: "", caseSensitive: false, regex: false },
    sort: { column: "", desc: false },
  }));
  fs.writeFileSync(path.join(userData, "state.json"), JSON.stringify({ version: 2, tabs, activeTab: tabs.length - 1, columnWidths: {}, columnLayout: {} }));
  const { app, page } = await launch(env);
  try {
    await expect(page.getByTestId("tab")).toHaveCount(tabs.length);
    const bar = page.getByTestId("tabbar");
    // geometry reports whether the bar overflows, whether a scrollbar takes any of its height,
    // which tabs or labels poke out of it vertically, and whether the active tab is fully visible.
    const geometry = () =>
      bar.evaluate((el: HTMLElement) => {
        const box = el.getBoundingClientRect();
        const top = box.top + el.clientTop;
        const bottom = top + el.clientHeight;
        const clipped = [...el.querySelectorAll(".tab, .tab > *")].filter((c) => {
          const r = c.getBoundingClientRect();
          return r.height === 0 || r.top < top - 0.5 || r.bottom > bottom + 0.5;
        }).length;
        const tab = el.querySelector(".tab")!.getBoundingClientRect();
        const active = el.querySelector(".tab-active")!.getBoundingClientRect();
        return {
          overflows: el.scrollWidth > el.clientWidth,
          scrollbar: el.offsetHeight - el.clientHeight - parseFloat(getComputedStyle(el).borderTopWidth) - parseFloat(getComputedStyle(el).borderBottomWidth) > 0.5,
          tabFillsBar: Math.abs(tab.height - el.clientHeight) < 0.5,
          clipped,
          activeVisible: active.left >= box.left - 0.5 && active.right <= box.left + el.clientWidth + 0.5,
          scrollLeft: el.scrollLeft,
        };
      });
    await expect.poll(async () => (await geometry()).activeVisible).toBe(true);
    const g = await geometry();
    expect(g).toEqual({ overflows: true, scrollbar: false, tabFillsBar: true, clipped: 0, activeVisible: true, scrollLeft: expect.any(Number) });
    expect(g.scrollLeft).toBeGreaterThan(0);
    // Tabs keep their width instead of shrinking to fit.
    expect(await page.getByTestId("tab").first().evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
    await shot(page, "10-tabbar-overflow");

    // A vertical wheel over the bar scrolls it sideways.
    // The event is dispatched: a real wheel waits for the window to paint, which a hidden test window may never do.
    await bar.dispatchEvent("wheel", { deltaY: -400, bubbles: true, cancelable: true });
    await expect.poll(async () => (await geometry()).scrollLeft).toBeLessThan(g.scrollLeft);

    // Activating the first tab scrolls it back into view.
    await page.evaluate(() => (document.querySelector(".tabbar")!.scrollLeft = 1e6));
    await page.getByTestId("tab").first().dispatchEvent("mousedown", { button: 0 });
    await expect(page.getByTestId("tab").first()).toHaveClass(/tab-active/);
    await expect.poll(async () => (await geometry()).activeVisible).toBe(true);
  } finally {
    await close(app, userData);
  }
});

test("pinned tabs come first, stay open, and are restored with their view on an unreachable cluster", async () => {
  const userData = scratch("pinned");
  // Both contexts point at a closed local port, so every connection fails at once.
  const kc = path.join(userData, "kubeconfig");
  fs.writeFileSync(
    kc,
    [
      "apiVersion: v1",
      "kind: Config",
      "clusters: [{name: down, cluster: {server: 'https://127.0.0.1:1'}}]",
      "users: [{name: u, user: {token: t}}]",
      "contexts: [{name: pinned-ctx, context: {cluster: down, user: u}}, {name: other-ctx, context: {cluster: down, user: u}}]",
      "current-context: pinned-ctx",
      "",
    ].join("\n"),
  );
  const env = { KUBECONFIG: kc, LUNS_CONFIG: path.join(userData, "config.yaml"), LUNS_USER_DATA_DIR: userData };
  const stateFile = path.join(userData, "state.json");
  const deploy = { group: "apps", version: "v1", resource: "deployments" };
  const pods = { group: "", version: "v1", resource: "pods" };
  const search = (query: string) => ({ query, caseSensitive: false, regex: false });
  const ref = { context: "pinned-ctx", gvr: deploy, namespace: "prod", name: "web" };
  // The pinned tab is second in the file and still opens first.
  fs.writeFileSync(
    stateFile,
    JSON.stringify({
      version: 2,
      activeTab: 1,
      columnWidths: {},
      tabs: [
        { context: "other-ctx", gvr: pods, namespaces: [], search: search(""), sort: { column: "", desc: false } },
        { context: "pinned-ctx", gvr: deploy, namespaces: ["prod"], search: search("web"), sort: { column: "Name", desc: true }, pinned: true, selected: 0, selectedKey: "prod/web", detail: ref },
      ],
    }),
  );
  let { app, page } = await launch(env);
  const tabs = page.getByTestId("tab");
  await expect(tabs).toHaveCount(2);
  await expect(tabs.nth(0)).toHaveAttribute("data-pinned", "true");
  await expect(tabs.nth(0)).toHaveClass(/tab-active/);
  await expect(tabs.nth(0).locator(".tab-ctx")).toHaveAttribute("title", "pinned-ctx");
  await expect(tabs.nth(0).getByTestId("tab-pin")).toBeVisible();
  await expect(tabs.nth(0).locator(".tab-x")).toHaveCount(0);
  await expect(tabs.nth(1).locator(".tab-x")).toHaveCount(1);
  // The view comes back as it was saved, and shows the cluster's failure.
  await expect(page.getByTestId("search")).toHaveValue("web");
  await expect(page.locator(".nsfilter")).toContainText("prod");
  await expect(page.getByTestId("detail").locator(".detail-name")).toHaveText("web");
  await expect(page.getByTestId("resbody").getByTestId("failed")).toContainText("127.0.0.1:1", { timeout: 60_000 });
  await shot(page, "10-pinned-unreachable");

  // Middle click and File > Close Tab leave a pinned tab open.
  await tabs.nth(0).click({ button: "middle" });
  await app.evaluate(({ Menu }) => {
    const file = Menu.getApplicationMenu()!.items.find((i) => i.label === "File")!;
    file.submenu!.items.find((i) => i.label === "Close Tab")!.click();
  });
  await expect(page.getByTestId("toast").filter({ hasText: "Pinned tabs stay open" })).toBeVisible();
  await expect(tabs).toHaveCount(2);
  await tabs.nth(0).click({ button: "right" });
  await expect(page.getByTestId("tab-close")).toBeDisabled();
  await page.keyboard.press("Escape");

  // Pinning the second tab puts it after the first pinned one.
  await tabs.nth(1).click({ button: "right" });
  await page.getByTestId("tab-pin-toggle").click();
  await expect(page.locator('[data-testid="tab"][data-pinned="true"]')).toHaveCount(2);
  await expect(tabs.nth(1).locator(".tab-ctx")).toHaveAttribute("title", "other-ctx");
  // Unpinning the first moves it to the start of the unpinned tabs, after other-ctx.
  await tabs.nth(0).click({ button: "right" });
  await expect(page.getByTestId("tab-pin-toggle")).toHaveText("Unpin tab");
  await page.getByTestId("tab-pin-toggle").click();
  await expect(tabs.nth(0).locator(".tab-ctx")).toHaveAttribute("title", "other-ctx");
  await expect(tabs.nth(1)).not.toHaveAttribute("data-pinned", "true");
  await expect(tabs.nth(1).locator(".tab-x")).toHaveCount(1);
  await expect
    .poll(() => JSON.parse(fs.readFileSync(stateFile, "utf8")).tabs.map((t: { context: string; pinned?: boolean; detail?: unknown }) => [t.context, t.pinned === true, !!t.detail]))
    .toEqual([
      ["other-ctx", true, false],
      ["pinned-ctx", false, false],
    ]);
  await close(app, userData);

  ({ app, page } = await launch(env));
  await expect(page.getByTestId("tab")).toHaveCount(2);
  await expect(page.getByTestId("tab").nth(0)).toHaveAttribute("data-pinned", "true");
  await expect(page.getByTestId("tab").nth(0).locator(".tab-ctx")).toHaveAttribute("title", "other-ctx");
  await close(app, userData);
});
