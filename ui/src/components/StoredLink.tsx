import { safeHttpUrl } from "../lib/safeUrl.ts";

/**
 * A URL from stored data. Only http and https become links. Anything else, such as a
 * javascript: URL, shows as text with a note saying why it isn't clickable.
 */
export function StoredLink({ value }: { value: string }) {
  const href = safeHttpUrl(value);
  if (href === null) {
    return (
      <span className="flex flex-col">
        <span className="font-mono text-sm wrap-anywhere">{value}</span>
        <span className="text-xs text-muted">Not a link: only http and https addresses open.</span>
      </span>
    );
  }
  return (
    <a
      href={href}
      target="_blank"
      rel="noopener noreferrer"
      className="font-mono text-sm text-accent-fg underline underline-offset-2 wrap-anywhere"
    >
      {value}
    </a>
  );
}
