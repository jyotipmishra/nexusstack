const KB = 1024;
const MB = KB * 1024;
const GB = MB * 1024;

const oneDecimal = (n: number) => String(Number(n.toFixed(1)));

export function formatBytes(bytes: number): string {
  if (bytes < KB) return `${bytes} B`;
  if (bytes < MB) return `${Math.round(bytes / KB)} KB`;
  if (bytes < GB) return `${oneDecimal(bytes / MB)} MB`;
  return `${oneDecimal(bytes / GB)} GB`;
}

export function formatCount(n: number): string {
  return n.toLocaleString("en-US");
}

const hourMinute = new Intl.DateTimeFormat("en-US", { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
const clock = new Intl.DateTimeFormat("en-US", { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });
const monthDay = new Intl.DateTimeFormat("en-US", { month: "short", day: "numeric" });

function startOfDay(d: Date): number {
  return new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
}

function isRecent(when: Date, now: Date): boolean {
  return now.getTime() - when.getTime() < 60_000;
}

/** "Just now", "Today, 13:42", "Yesterday, 16:55" or "Oct 31, 18:03". */
export function formatWhen(iso: string, now: Date): string {
  const when = new Date(iso);
  if (isRecent(when, now)) return "Just now";
  const days = Math.round((startOfDay(now) - startOfDay(when)) / 86_400_000);
  const time = hourMinute.format(when);
  if (days === 0) return `Today, ${time}`;
  if (days === 1) return `Yesterday, ${time}`;
  return `${monthDay.format(when)}, ${time}`;
}

/** "Just now" or a time of day with seconds, such as "14:02:11". */
export function formatClock(iso: string, now: Date): string {
  const when = new Date(iso);
  return isRecent(when, now) ? "Just now" : clock.format(when);
}

export function plural(n: number, one: string, many: string): string {
  return `${formatCount(n)} ${n === 1 ? one : many}`;
}
