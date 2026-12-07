import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";

// ContextMenu is a small menu at a window position. It closes on an outside click or Escape.
export function ContextMenu({ x, y, onClose, children, testId }: { x: number; y: number; onClose: () => void; children: ReactNode; testId?: string }) {
  const box = useRef<HTMLDivElement>(null);
  const [pos, setPos] = useState({ left: x, top: y });
  useLayoutEffect(() => {
    const r = box.current?.getBoundingClientRect();
    if (!r) return;
    setPos({ left: Math.max(4, Math.min(x, window.innerWidth - r.width - 4)), top: Math.max(4, Math.min(y, window.innerHeight - r.height - 4)) });
  }, [x, y]);
  useEffect(() => {
    const down = (e: MouseEvent) => {
      if (box.current && !box.current.contains(e.target as Node)) onClose();
    };
    // Capture phase, so Escape closes the menu without also closing the detail panel.
    const key = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.stopPropagation();
      onClose();
    };
    window.addEventListener("mousedown", down);
    window.addEventListener("keydown", key, true);
    return () => {
      window.removeEventListener("mousedown", down);
      window.removeEventListener("keydown", key, true);
    };
  }, [onClose]);
  return (
    <div className="popover ctxmenu" ref={box} style={pos} data-testid={testId} role="menu">
      {children}
    </div>
  );
}

export function MenuItem({ children, onClick, disabled, testId }: { children: ReactNode; onClick: () => void; disabled?: boolean; testId?: string }) {
  return (
    <button className="menu-item" disabled={disabled} onClick={onClick} data-testid={testId} role="menuitem">
      {children}
    </button>
  );
}

export function MenuCheck({ label, checked, disabled, onChange }: { label: string; checked: boolean; disabled?: boolean; onChange: (v: boolean) => void }) {
  return (
    <label className={`menu-check ${disabled ? "menu-disabled" : ""}`} role="menuitemcheckbox" aria-checked={checked}>
      <input type="checkbox" checked={checked} disabled={disabled} onChange={(e) => onChange(e.target.checked)} />
      <span>{label}</span>
    </label>
  );
}

export function MenuSep() {
  return <div className="menu-sep" />;
}
