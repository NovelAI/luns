import { useEffect, useRef, useState } from "react";
import type * as Monaco from "monaco-editor";
import type { GVR } from "../api/types";
import { fetchSchema, loadMonaco, setModelSchema } from "../lib/monaco";

let modelSeq = 0;

const baseOptions: Monaco.editor.IStandaloneEditorConstructionOptions = {
  theme: "luns",
  fontFamily: "var(--mono)",
  fontSize: 12,
  lineHeight: 17,
  minimap: { enabled: false },
  scrollBeyondLastLine: false,
  automaticLayout: true,
  tabSize: 2,
  renderWhitespace: "none",
  wordWrap: "off",
  folding: true,
  stickyScroll: { enabled: false },
};

export interface YamlEditorProps {
  value: string;
  readOnly: boolean;
  onChange?: (v: string) => void;
  // When set, validation uses this kind's schema from the cluster.
  schemaFor?: { context: string; gvr: GVR };
  testId?: string;
}

// YamlEditor is a Monaco editor for YAML. External value changes replace the
// content while keeping the scroll position.
export function YamlEditor({ value, readOnly, onChange, schemaFor, testId }: YamlEditorProps) {
  const host = useRef<HTMLDivElement>(null);
  const ed = useRef<Monaco.editor.IStandaloneCodeEditor | null>(null);
  const changeRef = useRef(onChange);
  changeRef.current = onChange;
  const [ready, setReady] = useState(false);
  const [schemaNote, setSchemaNote] = useState("");

  useEffect(() => {
    let disposed = false;
    let uri = "";
    let editor: Monaco.editor.IStandaloneCodeEditor | null = null;
    void loadMonaco().then((monaco) => {
      if (disposed || !host.current) return;
      uri = `file:///luns/${++modelSeq}.yaml`;
      const model = monaco.editor.createModel(value, "yaml", monaco.Uri.parse(uri));
      editor = monaco.editor.create(host.current, { ...baseOptions, model, readOnly });
      editor.onDidChangeModelContent(() => changeRef.current?.(editor!.getValue()));
      ed.current = editor;
      setReady(true);
    });
    return () => {
      disposed = true;
      if (uri) void setModelSchema(uri, null);
      const m = editor?.getModel();
      editor?.dispose();
      m?.dispose();
      ed.current = null;
    };
    // The editor is created once; value and readOnly are applied by the effects below.
  }, []);

  useEffect(() => {
    const e = ed.current;
    if (!e || e.getValue() === value) return;
    const top = e.getScrollTop();
    e.setValue(value);
    e.setScrollTop(top);
  }, [value, ready]);

  useEffect(() => {
    ed.current?.updateOptions({ readOnly });
  }, [readOnly, ready]);

  const schemaKey = schemaFor ? `${schemaFor.context}|${schemaFor.gvr.group}/${schemaFor.gvr.version}/${schemaFor.gvr.resource}` : "";
  useEffect(() => {
    const e = ed.current;
    const uri = e?.getModel()?.uri.toString();
    if (!e || !uri) return;
    if (!schemaFor) {
      void setModelSchema(uri, null);
      return;
    }
    let cancelled = false;
    setSchemaNote("loading schema");
    fetchSchema(schemaFor.context, schemaFor.gvr)
      .then((s) => {
        if (cancelled) return;
        void setModelSchema(uri, s);
        setSchemaNote("schema validation on");
      })
      .catch((err) => !cancelled && setSchemaNote(`no schema: ${(err as Error).message}`));
    return () => {
      cancelled = true;
    };
  }, [schemaKey, ready]);

  return (
    <div className="editor-wrap" data-testid={testId}>
      <div ref={host} className="editor-host" />
      {!ready && <div className="editor-loading">Loading editor…</div>}
      {schemaFor && schemaNote && <div className="editor-note">{schemaNote}</div>}
    </div>
  );
}

export interface DiffEditorProps {
  original: string;
  modified: string;
  onModifiedChange: (v: string) => void;
}

// DiffEditor shows the server object on the left and the user's edit, still editable, on the right.
export function DiffEditor({ original, modified, onModifiedChange }: DiffEditorProps) {
  const host = useRef<HTMLDivElement>(null);
  const changeRef = useRef(onModifiedChange);
  changeRef.current = onModifiedChange;
  const ed = useRef<Monaco.editor.IStandaloneDiffEditor | null>(null);
  useEffect(() => {
    let disposed = false;
    let diff: Monaco.editor.IStandaloneDiffEditor | null = null;
    let models: Monaco.editor.ITextModel[] = [];
    void loadMonaco().then((monaco) => {
      if (disposed || !host.current) return;
      const o = monaco.editor.createModel(original, "yaml");
      const m = monaco.editor.createModel(modified, "yaml");
      models = [o, m];
      diff = monaco.editor.createDiffEditor(host.current, {
        ...baseOptions,
        renderSideBySide: true,
        originalEditable: false,
        readOnly: false,
      } as Monaco.editor.IStandaloneDiffEditorConstructionOptions);
      diff.setModel({ original: o, modified: m });
      m.onDidChangeContent(() => changeRef.current(m.getValue()));
      ed.current = diff;
    });
    return () => {
      disposed = true;
      diff?.dispose();
      for (const m of models) m.dispose();
    };
  }, []);
  useEffect(() => {
    const m = ed.current?.getModel();
    if (m && m.original.getValue() !== original) m.original.setValue(original);
  }, [original]);
  return (
    <div className="editor-wrap">
      <div ref={host} className="editor-host" />
    </div>
  );
}
