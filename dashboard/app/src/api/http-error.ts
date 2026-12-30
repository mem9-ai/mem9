export class HttpError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message);
    this.name = "HttpError";
  }
}

/** Returns why the server refused a request, or null if the error says nothing the user can act on. */
export function refusalReason(err: unknown): string | null {
  if (!(err instanceof HttpError) || !err.message) return null;
  return err.status < 500 || err.status === 503 ? err.message : null;
}
