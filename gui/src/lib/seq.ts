// Statuses and detail events can reach the renderer out of order: the sidecar resends the current
// status when a view, log, or detail opens, outside the ordered event stream. Core numbers each one
// with an increasing seq, and a gate drops any that is not newer than the last one applied.
export function seqGate(): (seq: number) => boolean {
  let last = 0;
  return (seq) => {
    if (seq <= last) return false;
    last = seq;
    return true;
  };
}

// keepNewest stores an event that arrived before its view's id was known, unless a newer one is stored.
export function keepNewest<T extends { id: string; seq: number }>(early: Map<string, T>, ev: T): void {
  const cur = early.get(ev.id);
  if (!cur || ev.seq > cur.seq) early.set(ev.id, ev);
}
