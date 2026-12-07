import { useEffect, useState } from "react";
import * as P from "../api/protocol";
import type { Config, HighlightRule } from "../api/types";
import { ZOOM_STEPS } from "../lib/bridge";
import { client, errText } from "../lib/rpc";
import { bridge } from "../lib/session";
import { setState, toast, useStore } from "../lib/store";

const splitList = (s: string) =>
  s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);

interface AccessRow {
  context: string;
  namespaces: string;
}

export function Settings() {
  const status = useStore((s) => s.config);
  const info = useStore((s) => s.init);
  const zoom = useStore((s) => s.zoom);
  const contexts = useStore((s) => s.contexts);
  const [draft, setDraft] = useState<Config | null>(null);
  const [access, setAccess] = useState<AccessRow[]>([]);
  const [saving, setSaving] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const reset = () => {
    const c: Config = structuredClone(status?.config ?? {});
    setDraft(c);
    setAccess(Object.entries(c.accessibleNamespaces ?? {}).map(([context, ns]) => ({ context, namespaces: ns.join(", ") })));
    setErr(null);
  };
  useEffect(() => {
    if (!draft && status) reset();
    // Initialise once when the config arrives.
  }, [status]);

  if (!draft) return <div className="settings">Waiting for config…</div>;
  const rules = draft.highlight ?? [];
  const setRules = (r: HighlightRule[]) => setDraft({ ...draft, highlight: r });
  const setRule = (i: number, patch: Partial<HighlightRule>) => setRules(rules.map((r, j) => (j === i ? { ...r, ...patch } : r)));

  const save = async () => {
    setSaving(true);
    setErr(null);
    const an: Record<string, string[]> = {};
    for (const a of access) if (a.context.trim()) an[a.context.trim()] = splitList(a.namespaces);
    const aliases: Record<string, string> = {};
    for (const [c, a] of Object.entries(draft.aliases ?? {})) if (a.trim()) aliases[c] = a.trim();
    const cfg: Config = { ...draft, accessibleNamespaces: Object.keys(an).length ? an : undefined, aliases: Object.keys(aliases).length ? aliases : undefined };
    try {
      await client.call(P.MSetConfig, { config: cfg });
      toast("info", "Config saved");
    } catch (e) {
      setErr(errText(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="settings" data-testid="settings">
      <div className="settings-head">
        <h2>Settings</h2>
        <span className="muted mono">{status?.path}</span>
        <span className="spacer" />
        <button onClick={reset}>Revert</button>
        <button className="btn-primary" disabled={saving} onClick={() => void save()} data-testid="settings-save">
          {saving ? "Saving…" : "Save"}
        </button>
        <button onClick={() => setState({ page: "main" })}>Close</button>
      </div>
      {status?.error && (
        <div className="banner banner-error">
          The config file does not parse; luns uses the last valid config. Saving here overwrites the file. Error: {status.error.message}
        </div>
      )}
      {err && <div className="banner banner-error">{err}</div>}

      <section>
        <h3>Appearance</h3>
        <label className="field field-inline">
          Zoom
          <select value={String(zoom)} onChange={(e) => bridge.setZoom(Number(e.target.value))} data-testid="zoom-select">
            {(ZOOM_STEPS.includes(zoom) ? ZOOM_STEPS : [...ZOOM_STEPS, zoom].sort((a, b) => a - b)).map((z) => (
              <option key={z} value={String(z)}>
                {Math.round(z * 100)}%
              </option>
            ))}
          </select>
          <span className="muted">Applies at once and is saved with the window layout. Cmd+= zooms in, Cmd+- out, Cmd+0 resets.</span>
        </label>
      </section>

      <section>
        <h3>Highlight rules</h3>
        <p className="muted">
          Rows, tabs, and namespace entries matching a rule are tinted. Context is a glob; "*" matches every context. Empty namespaces means the whole cluster.
          Protected targets require typing the namespace (or context) name before destructive actions.
        </p>
        <table className="form-table">
          <thead>
            <tr>
              <th>Context glob</th>
              <th>Namespaces</th>
              <th>Colour</th>
              <th>Protected</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {rules.map((r, i) => (
              <tr key={i} style={{ boxShadow: `inset 3px 0 0 ${r.color}` }}>
                <td>
                  <input className="mono" value={r.context} onChange={(e) => setRule(i, { context: e.target.value })} />
                </td>
                <td>
                  <input
                    className="mono wide-input"
                    value={(r.namespaces ?? []).join(", ")}
                    placeholder="whole cluster"
                    onChange={(e) => setRule(i, { namespaces: splitList(e.target.value) })}
                  />
                </td>
                <td className="color-cell">
                  <input type="color" value={/^#[0-9a-f]{6}$/i.test(r.color) ? r.color : "#ff3b30"} onChange={(e) => setRule(i, { color: e.target.value })} />
                  <input className="mono color-text" value={r.color} onChange={(e) => setRule(i, { color: e.target.value })} />
                </td>
                <td>
                  <input type="checkbox" checked={r.protected} onChange={(e) => setRule(i, { protected: e.target.checked })} />
                </td>
                <td>
                  <button className="btn-small" onClick={() => setRules(rules.filter((_, j) => j !== i))}>
                    remove
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        <button onClick={() => setRules([...rules, { context: "*", namespaces: [], color: "#ff3b30", protected: true }])}>Add rule</button>
      </section>

      <section>
        <h3>Context short names</h3>
        <p className="muted">The hotbar and tabs show short names. An alias replaces the derived name; aliases must be unique.</p>
        <label className="check">
          <input
            type="checkbox"
            data-testid="full-context-names"
            checked={draft.fullContextNames ?? false}
            onChange={(e) => setDraft({ ...draft, fullContextNames: e.target.checked || undefined })}
          />
          Show full context names instead of short names (aliases are ignored while this is on)
        </label>
        <table className="form-table alias-table">
          <thead>
            <tr>
              <th>Context</th>
              <th>Alias</th>
            </tr>
          </thead>
          <tbody>
            {[...new Set([...contexts.map((c) => c.name), ...Object.keys(draft.aliases ?? {})])].map((name) => {
              // With full names saved, the context list carries no derived short names.
              const derived = status?.config.fullContextNames ? "" : contexts.find((c) => c.name === name)?.short;
              return (
                <tr key={name}>
                  <td className="mono">{name}</td>
                  <td>
                    <input
                      className="mono"
                      data-testid={`alias-${name}`}
                      disabled={draft.fullContextNames ?? false}
                      value={draft.aliases?.[name] ?? ""}
                      placeholder={draft.aliases?.[name] ? "" : derived}
                      onChange={(e) => setDraft({ ...draft, aliases: { ...draft.aliases, [name]: e.target.value } })}
                    />
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </section>

      <section>
        <h3>Accessible namespaces</h3>
        <p className="muted">For contexts where listing cluster-wide is forbidden, luns lists these namespaces one by one.</p>
        <table className="form-table">
          <thead>
            <tr>
              <th>Context</th>
              <th>Namespaces</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {access.map((a, i) => (
              <tr key={i}>
                <td>
                  <input className="mono" value={a.context} onChange={(e) => setAccess(access.map((x, j) => (j === i ? { ...x, context: e.target.value } : x)))} />
                </td>
                <td>
                  <input className="mono wide-input" value={a.namespaces} onChange={(e) => setAccess(access.map((x, j) => (j === i ? { ...x, namespaces: e.target.value } : x)))} />
                </td>
                <td>
                  <button className="btn-small" onClick={() => setAccess(access.filter((_, j) => j !== i))}>
                    remove
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        <button onClick={() => setAccess([...access, { context: "", namespaces: "" }])}>Add context</button>
      </section>

      <section>
        <h3>Environment for exec plugins</h3>
        <label className="check">
          <input
            type="checkbox"
            checked={draft.env?.loadLoginShell ?? true}
            onChange={(e) => setDraft({ ...draft, env: { ...draft.env, loadLoginShell: e.target.checked } })}
          />
          Load the login shell environment at startup (takes effect after restart)
        </label>
        <label className="field">
          PATH prefix (env.path)
          <input className="mono wide-input" value={draft.env?.path ?? ""} onChange={(e) => setDraft({ ...draft, env: { ...draft.env, path: e.target.value } })} />
        </label>
      </section>

      <section>
        <h3>Extra kubeconfig files</h3>
        <textarea
          className="mono wide-input"
          rows={3}
          value={(draft.kubeconfigs ?? []).join("\n")}
          onChange={(e) => setDraft({ ...draft, kubeconfigs: e.target.value.split("\n").map((x) => x.trim()).filter(Boolean) })}
        />
      </section>

      <section>
        <h3>About</h3>
        <div className="mono about">
          luns {info?.appVersion} · Electron {info?.electronVersion} · Chrome {info?.chromeVersion} · {info?.platform}/{info?.arch}
          <br />
          Logs: {info?.logDir}
        </div>
      </section>
    </div>
  );
}
