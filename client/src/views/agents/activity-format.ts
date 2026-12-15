/** Format the conversation list's analytics and timestamps. */
export const money = (v: number): string => (v > 0 ? `$${v.toFixed(4)}` : "—");

export const time = (iso: string | null): string =>
  iso === null
    ? "—"
    : new Date(iso).toLocaleString(undefined, {
        month: "short",
        day: "numeric",
        hour: "numeric",
        minute: "2-digit",
      });
