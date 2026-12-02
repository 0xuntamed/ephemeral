import type { CreateEnvironmentInput, PreviewEnvironment } from './types'

const API_BASE = import.meta.env.VITE_API_URL ?? '/api/v1'

interface ListResponse {
  items: PreviewEnvironment[]
  total: number
}

interface ErrorResponse {
  error?: { message?: string }
}

const API_KEY_STORAGE = 'ephemeral.apiKey'

export class UnauthorizedError extends Error {
  constructor() {
    super('The control plane requires an API key.')
    this.name = 'UnauthorizedError'
  }
}

export function setApiKey(key: string) {
  if (key === '') sessionStorage.removeItem(API_KEY_STORAGE)
  else sessionStorage.setItem(API_KEY_STORAGE, key)
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const apiKey = sessionStorage.getItem(API_KEY_STORAGE)
  const response = await fetch(`${API_BASE}${path}`, {
    ...init,
    headers: {
      'Content-Type': 'application/json',
      ...(apiKey ? { Authorization: `Bearer ${apiKey}` } : {}),
      ...init?.headers,
    },
  })
  if (response.status === 401) throw new UnauthorizedError()
  if (!response.ok) {
    const body = (await response.json().catch(() => ({}))) as ErrorResponse
    throw new Error(body.error?.message ?? `Request failed with status ${response.status}`)
  }
  return (await response.json()) as T
}

export async function listEnvironments(signal?: AbortSignal): Promise<PreviewEnvironment[]> {
  const response = await request<ListResponse>('/environments', { signal })
  return response.items
}

export function createEnvironment(input: CreateEnvironmentInput): Promise<PreviewEnvironment> {
  return request<PreviewEnvironment>('/environments', {
    method: 'POST',
    body: JSON.stringify(input),
  })
}

export function destroyEnvironment(id: string): Promise<PreviewEnvironment> {
  return request<PreviewEnvironment>(`/environments/${encodeURIComponent(id)}`, {
    method: 'DELETE',
  })
}

export function extendEnvironment(id: string, duration = '1h'): Promise<PreviewEnvironment> {
  return request<PreviewEnvironment>(`/environments/${encodeURIComponent(id)}/extend`, {
    method: 'POST',
    body: JSON.stringify({ duration }),
  })
}

export function retryEnvironment(id: string): Promise<PreviewEnvironment> {
  return request<PreviewEnvironment>(`/environments/${encodeURIComponent(id)}/retry`, {
    method: 'POST',
  })
}
