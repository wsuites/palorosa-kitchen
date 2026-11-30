export interface ApiError extends Error {
  status: number
}

/** How long a read may wait before the panel gives up and says so. */
const readTimeout = 20000

/** Calls the panel JSON API on the same origin. */
export async function api<T = unknown> (path: string, init: RequestInit = {}): Promise<T> {
  // Reads get a deadline so a hung server shows an error instead of an
  // endless "Actualizando…". Writes (a store sync can take minutes) keep
  // waiting; their own flow reports progress and has its own stop button.
  const method = (init.method ?? 'GET').toUpperCase()
  const options: RequestInit = {
    ...init,
    credentials: 'same-origin',
    headers: {
      ...(init.body ? { 'content-type': 'application/json' } : {}),
      ...(init.headers ?? {}),
    },
  }
  if (method === 'GET' && !options.signal) {
    options.signal = AbortSignal.timeout(readTimeout)
  }
  let response: Response
  try {
    response = await fetch(path, options)
  } catch (error) {
    if (error instanceof DOMException && error.name === 'TimeoutError') {
      throw new Error('La cocina no respondió a tiempo. Revisa que la aplicación siga abierta.')
    }
    throw error
  }
  if (!response.ok) {
    let message = response.statusText
    try {
      const body = (await response.json()) as { error?: string }
      message = body.error ?? message
    } catch {
      // keep the status text
    }
    const error = new Error(message) as ApiError
    error.status = response.status
    throw error
  }
  if (response.status === 204) return undefined as T
  return (await response.json()) as T
}
