import { memo } from "react";
import type { Cell, ContainerState, ObjectRef } from "../api/types";
import { humanDuration, num, useNow } from "../lib/format";

export function Age({ ts }: { ts?: string }) {
  const now = useNow();
  if (!ts) return <span className="muted">-</span>;
  return <>{humanDuration(now - Date.parse(ts))}</>;
}

export function ContainerSquares({ cs }: { cs: ContainerState[] }) {
  return (
    <span className="squares">
      {cs.map((c, i) => (
        <span key={i} className={`sq sq-${c.class || "neutral"} ${c.init ? "sq-init" : ""}`} />
      ))}
    </span>
  );
}

export const CellView = memo(function CellView({ cell, name, onLink }: { cell: Cell; name?: boolean; onLink: (ref: ObjectRef) => void }) {
  switch (cell.k) {
    case "Age":
      return <Age ts={cell.ts} />;
    case "Number":
      return <span className="num">{cell.n === undefined ? "" : num(cell.n)}</span>;
    case "Quantity":
      return <span className="num">{cell.t}</span>;
    case "Status":
      return <span className={`st-${cell.c || "neutral"}`}>{cell.t}</span>;
    case "Link":
      if (!cell.l || !cell.t) return <span>{cell.t}</span>;
      return (
        <a
          className="link mono"
          onClick={(e) => {
            e.stopPropagation();
            onLink(cell.l!);
          }}
        >
          {cell.t}
        </a>
      );
    case "Containers":
      return <ContainerSquares cs={cell.cs ?? []} />;
    default:
      return <span className={name ? "mono" : undefined}>{cell.t}</span>;
  }
});
