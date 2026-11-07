import { ApiError } from "./types.ts";

/**
 * Retries a failed request at most twice, and only when another try might succeed: the
 * server was unreachable or had an error. A refusal or a malformed response won't change.
 */
export function shouldRetry(failures: number, error: unknown): boolean {
  if (failures >= 2) return false;
  return !(error instanceof ApiError) || error.reason === "unreachable" || error.reason === "failed";
}
