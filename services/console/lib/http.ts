/** Safely parses a JSON response body, returning an empty object on non-JSON gateway pages. */
export async function parseJsonSafe<T>(res: Response): Promise<T> {
  try {
    return (await res.json()) as T;
  } catch {
    return {} as T;
  }
}
