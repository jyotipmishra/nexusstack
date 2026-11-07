/** Keeps the rows where any of the given fields contains the filter text, ignoring case. */
export function filterRows<T>(rows: readonly T[], text: string, fields: (row: T) => readonly string[]): T[] {
  const needle = text.trim().toLowerCase();
  if (!needle) return [...rows];
  return rows.filter((row) => fields(row).some((field) => field.toLowerCase().includes(needle)));
}
