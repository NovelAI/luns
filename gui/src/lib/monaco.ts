// Lazy Monaco loader with monaco-yaml schema validation.
import type * as Monaco from "monaco-editor";
import type { MonacoYaml, SchemasSettings } from "monaco-yaml";
import * as P from "../api/protocol";
import type { GVR } from "../api/types";
import { gvrKey } from "./format";
import { client } from "./rpc";

type MonacoNS = typeof Monaco;

let loading: Promise<MonacoNS> | null = null;
let yaml: MonacoYaml | null = null;
const schemas = new Map<string, SchemasSettings>();
let schemaSeq = 0;

declare global {
  interface Window {
    MonacoEnvironment?: { getWorker(id: string, label: string): Worker };
  }
}

export function loadMonaco(): Promise<MonacoNS> {
  if (!loading) {
    loading = (async () => {
      const [monaco, my, EditorWorker, YamlWorker] = await Promise.all([
        import("monaco-editor"),
        import("monaco-yaml"),
        import("monaco-editor/esm/vs/editor/editor.worker.js?worker&inline"),
        import("monaco-yaml/yaml.worker.js?worker&inline"),
      ]);
      window.MonacoEnvironment = {
        getWorker(_id, label) {
          return label === "yaml" ? new YamlWorker.default() : new EditorWorker.default();
        },
      };
      monaco.editor.defineTheme("luns", {
        base: "vs-dark",
        inherit: true,
        rules: [
          { token: "type", foreground: "7cc4ff" },
          { token: "string", foreground: "e6d38a" },
          { token: "number", foreground: "b5e08a" },
          { token: "keyword", foreground: "ff9e64" },
        ],
        colors: {
          "editor.background": "#0b0e12",
          "editor.lineHighlightBackground": "#161b22",
          "editorLineNumber.foreground": "#5a6472",
          "editorGutter.background": "#0b0e12",
        },
      });
      // monaco-worker-manager (used by monaco-yaml) still calls createWebWorker with
      // {label, moduleId, createData}; Monaco >= 0.53 wants {worker}. Adapt it the way
      // Monaco's own JSON language does: create the worker, then post "ignore" and createData.
      const editorCompat = {
        ...monaco.editor,
        createWebWorker: (opts: { worker?: Worker; label?: string; createData?: unknown; host?: Record<string, Function>; keepIdleModels?: boolean }) => {
          if (opts.worker) return monaco.editor.createWebWorker(opts as Monaco.editor.IInternalWebWorkerOptions);
          const w = window.MonacoEnvironment!.getWorker("workerMain.js", opts.label ?? "");
          w.postMessage("ignore");
          w.postMessage(opts.createData);
          return monaco.editor.createWebWorker({ worker: w, host: opts.host, keepIdleModels: opts.keepIdleModels });
        },
      };
      yaml = my.configureMonacoYaml({ ...monaco, editor: editorCompat } as unknown as MonacoNS, {
        enableSchemaRequest: false,
        validate: true,
        hover: true,
        completion: true,
        isKubernetes: true,
        schemas: [],
      });
      return monaco;
    })();
  }
  return loading;
}

const schemaCache = new Map<string, Promise<unknown>>();

// fetchSchema returns the JSON schema of a kind from the cluster's OpenAPI document.
export function fetchSchema(context: string, gvr: GVR): Promise<unknown> {
  const key = `${context}|${gvrKey(gvr)}`;
  let p = schemaCache.get(key);
  if (!p) {
    p = client.call<unknown>(P.MSchema, { context, gvr }, 60_000);
    p.catch(() => schemaCache.delete(key));
    schemaCache.set(key, p);
  }
  return p;
}

// setModelSchema attaches a schema to one model URI, or removes it when schema is null.
export async function setModelSchema(modelUri: string, schema: unknown | null): Promise<void> {
  // The schema URI must be a plain URL; the language service normalises encoded URIs and then misses inline schemas.
  if (schema) schemas.set(modelUri, { uri: `https://luns.invalid/schema/${++schemaSeq}.json`, fileMatch: [modelUri], schema: schema as SchemasSettings["schema"] });
  else schemas.delete(modelUri);
  if (yaml) await yaml.update({ ...yaml.getOptions(), schemas: [...schemas.values()] });
}
