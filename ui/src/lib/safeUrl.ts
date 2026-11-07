/**
 * Returns a link target for a URL taken from stored data, or null if it isn't an absolute
 * http or https URL. Anything else, such as javascript: or data:, must render as text.
 */
export function safeHttpUrl(value: string): string | null {
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    return null;
  }
  return url.protocol === "http:" || url.protocol === "https:" ? url.href : null;
}
