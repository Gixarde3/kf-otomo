import { ApiError, isReplaceableTokenError } from '@/api/errors'

/**
 * The one place the SPA talks HTTP.
 *
 * Everything above it (the auth, Config and Dashboard clients) is a thin wrapper
 * over `request` or `stream`, so that four behaviours exist once rather than per
 * module: the COM-5 error shape, the bearer token, the single-flight refresh
 * after an expiry, and the one retry that follows it.
 *
 * The state here is module-level rather than a store on purpose. The transport
 * has to be reachable from a test with no Pinia installed, and the session store
 * is a USER of this module rather than its owner: it pushes the token in through
 * `setAccessToken` and registers its refresh through `setRefreshHandler`. That
 * direction is what keeps the two from needing each other, which would be a
 * cycle, since the store's own refresh call has to travel through here.
 */

/**
 * Establishes a new session for one environment, or throws. The store supplies this; see
 * session.ts. It is told which environment's session the refusal was about, because the
 * page may be looking at another one by the time a late answer comes back.
 */
export type RefreshHandler = (environmentKey: string) => Promise<void>

/**
 * Which environment a call is for. The local environment is the gateway that served this
 * page and has no prefix; any other is reached through that gateway's relay, whose paths
 * start with `/env/<name>` (services/gateway_dev, internal/envrelay).
 */
export interface EnvironmentScope {
  /** A stable key for the token slot: `local`, or the environment's registry name. */
  key: string
  /** `''` for the local environment, `/env/<name>` for a remote one. */
  prefix: string
}

export const LOCAL_SCOPE: EnvironmentScope = { key: 'local', prefix: '' }

export function scopeFor(name: string): EnvironmentScope {
  return { key: name, prefix: `/env/${encodeURIComponent(name)}` }
}

/** What a mutating call is about to do, as the gate sees it. */
export interface MutationInfo {
  environment: EnvironmentScope
  method: string
  /** The path without the environment prefix. */
  path: string
}

/**
 * Asked before every call that changes something. It resolves to let the call go and
 * rejects to stop it. The shell installs one that makes a production environment ask for
 * the word `production`; with none installed every call goes through.
 */
export type MutationGate = (info: MutationInfo) => Promise<void>

/**
 * Told how every call to an environment ended: null when it got an answer of any kind, the
 * error when the relay could not reach the environment (`env_unreachable`, `env_timeout`).
 * The environment store uses it to show "unreachable since 09:12" without any page having to
 * look for those codes itself.
 */
export type OutcomeObserver = (scope: EnvironmentScope, unreachable: ApiError | null) => void

export interface RequestOptions {
  method?: string
  /** Serialised as JSON. `undefined` sends no body at all. */
  body?: unknown
  signal?: AbortSignal
  headers?: Record<string, string>
  /** The environment this call is for; the page's active one when omitted. */
  environment?: EnvironmentScope
  /**
   * Whether the call changes anything. Defaults to "any method but GET, HEAD and OPTIONS".
   * A POST that only asks a question (a preview, a validation) says `false`, so it does not
   * ask the mutation gate for permission.
   */
  mutates?: boolean
  /** Never send a bearer token, and never refresh. The auth calls use this. */
  auth?: boolean
  /** Internal: set on the retry, so a refusal cannot loop. */
  retried?: boolean
}

/** The bytes the browser has sent so far, and the size of the body when known. */
export interface UploadProgress {
  loaded: number
  /** `0` when the browser cannot say: `lengthComputable` was false. */
  total: number
}

export interface UploadOptions {
  /** The environment this upload is for; the page's active one when omitted. */
  environment?: EnvironmentScope
  onProgress?: (progress: UploadProgress) => void
  signal?: AbortSignal
  /** Defaults to the Blob's own type, or `application/octet-stream` when it has none. */
  contentType?: string
  /** POST unless set: a chunk of an upload session is a PUT. */
  method?: string
  /** Extra request headers, such as a chunk's `Content-Range`. */
  headers?: Record<string, string>
  /** Internal: set on the retry, so a refusal cannot loop. */
  retried?: boolean
}

/** A completed upload: XHR exposes the status, which is what tells 201 from 200. */
export interface UploadResult<T> {
  status: number
  data: T
}

/** Empty is the production value: the SPA and its API are the same origin. */
let baseUrl = ''

/**
 * One slot per environment. A page works in one environment at a time, but the shell also
 * reads the environment list from the local gateway while another is showing, so the tokens
 * cannot share a variable: a staging token must never be sent to production's route, nor
 * the other way round.
 *
 * `generation` counts the tokens issued to the slot. A request records it when it starts
 * and compares it after a 401. That comparison is what makes "five parallel refusals
 * produce exactly one refresh" true by construction rather than by timing: a request that
 * was refused before a refresh completed retries with the new token instead of starting a
 * refresh of its own.
 */
interface Slot {
  token: string | null
  generation: number
  refreshInFlight: Promise<void> | null
}

const slots = new Map<string, Slot>()
let activeScope: EnvironmentScope = LOCAL_SCOPE
let mutationGate: MutationGate | null = null
let outcomeObserver: OutcomeObserver | null = null

function slotFor(scope: EnvironmentScope): Slot {
  let slot = slots.get(scope.key)
  if (slot === undefined) {
    slot = { token: null, generation: 0, refreshInFlight: null }
    slots.set(scope.key, slot)
  }
  return slot
}

let refreshHandler: RefreshHandler | null = null

export function configureClient(options: { baseUrl: string }): void {
  // A trailing slash would double the one every path already starts with.
  baseUrl = options.baseUrl.replace(/\/+$/, '')
}

/** Points the page at one environment. Called once at start-up, from the URL. */
export function setActiveEnvironment(scope: EnvironmentScope): void {
  activeScope = scope
}

export function activeEnvironment(): EnvironmentScope {
  return activeScope
}

/**
 * Stores the bearer for one environment (the active one when none is named).
 *
 * Only a NEW token invalidates a refusal. Clearing the token on sign-out therefore leaves
 * the generation alone, so a request refused before the sign-out is not retried into a
 * second refusal with no credentials at all.
 */
export function setAccessToken(token: string | null, scope: EnvironmentScope = activeScope): void {
  const slot = slotFor(scope)
  slot.token = token
  if (token !== null) slot.generation += 1
}

/** Whether a bearer is held for the environment (the active one when none is named). */
export function hasAccessToken(scope: EnvironmentScope = activeScope): boolean {
  return slotFor(scope).token !== null
}

export function setRefreshHandler(handler: RefreshHandler | null): void {
  refreshHandler = handler
}

export function setMutationGate(gate: MutationGate | null): void {
  mutationGate = gate
}

export function setOutcomeObserver(observer: OutcomeObserver | null): void {
  outcomeObserver = observer
}

const UNREACHABLE_CODES = new Set(['env_unreachable', 'env_timeout'])

export function isEnvironmentDown(error: unknown): error is ApiError {
  return error instanceof ApiError && UNREACHABLE_CODES.has(error.code)
}

/**
 * Back to the state a freshly loaded page is in. The tests call this between
 * cases; nothing in the app does, because a sign-out clears the token through
 * `setAccessToken(null)` and leaves the refresh handler registered.
 */
export function resetClient(): void {
  slots.clear()
  activeScope = LOCAL_SCOPE
  refreshHandler = null
  mutationGate = null
  outcomeObserver = null
}

type Outcome =
  { ok: true; status: number; data: unknown } | { ok: false; status: number; error: ApiError }

/** Either the response, or the transport failure that stopped one arriving. */
type Fetched = { ok: true; response: Response } | { ok: false; error: ApiError }

async function fetchOnce(path: string, options: RequestOptions): Promise<Fetched> {
  const scope = options.environment ?? activeScope
  const headers: Record<string, string> = { Accept: 'application/json', ...options.headers }
  const hasBody = options.body !== undefined
  if (hasBody) headers['Content-Type'] = 'application/json'
  const token = slotFor(scope).token
  if (options.auth !== false && token !== null) {
    headers.Authorization = `Bearer ${token}`
  }

  try {
    return {
      ok: true,
      response: await fetch(`${baseUrl}${scope.prefix}${path}`, {
        method: options.method ?? 'GET',
        headers,
        body: hasBody ? JSON.stringify(options.body) : undefined,
        signal: options.signal,
        // The refresh token is an httpOnly cookie, so it rides along or it does
        // not exist. Everything is same-origin here, which is what makes that
        // work; moving the API to another origin means this line AND the
        // gateway's CORS configuration change together.
        credentials: 'same-origin',
      }),
    }
  } catch (cause) {
    // A thrown fetch is a transport failure and not an HTTP one: offline, DNS,
    // or a dev proxy with nothing behind it. It gets the same shape as an HTTP
    // error so a caller only ever handles ApiError, with a code of our own
    // because no envelope arrived to have one.
    return {
      ok: false,
      error: new ApiError({
        status: 0,
        code: 'network_error',
        message: `Could not reach ${path}.`,
        requestId: null,
        cause,
      }),
    }
  }
}

/** A body can be lost mid-stream, so a failure to read one is not a crash. */
async function readText(response: Response): Promise<string> {
  try {
    return await response.text()
  } catch {
    // The status in hand is still worth reporting, which is why this returns
    // empty rather than throwing.
    return ''
  }
}

async function perform(path: string, options: RequestOptions): Promise<Outcome> {
  const fetched = await fetchOnce(path, options)
  if (!fetched.ok) return { ok: false, status: 0, error: fetched.error }

  const { response } = fetched
  const data = parseJson(await readText(response))
  const scope = options.environment ?? activeScope
  if (response.ok) {
    outcomeObserver?.(scope, null)
    return { ok: true, status: response.status, data }
  }
  const error = toApiError(response.status, data)
  outcomeObserver?.(scope, isEnvironmentDown(error) ? error : null)
  return { ok: false, status: response.status, error }
}

function parseJson(text: string): unknown {
  try {
    return JSON.parse(text)
  } catch {
    // A body that is not JSON is expected here rather than exceptional: a 502
    // from the gateway when an upstream is not deployed yet, or an HTML error
    // page from whatever sits in front of it.
    return null
  }
}

function toApiError(status: number, body: unknown): ApiError {
  const envelope = isRecord(body) && isRecord(body.error) ? body.error : null
  if (envelope !== null && typeof envelope.code === 'string') {
    return new ApiError({
      status,
      code: envelope.code,
      message: typeof envelope.message === 'string' ? envelope.message : `HTTP ${status}`,
      requestId: typeof envelope.request_id === 'string' ? envelope.request_id : null,
      details: envelope.details,
    })
  }

  // No envelope, so the only thing to go on is the status. A 401 or 403 from the
  // gateway itself is still a statement about a token, so it is classified the
  // same way: a 401 is worth one refresh, a 403 is not. Anything else is a
  // failure we cannot name, and says so.
  const code = status === 401 ? 'invalid_token' : status === 403 ? 'insufficient_role' : 'internal'
  return new ApiError({
    status,
    code,
    message: `HTTP ${status} with no COM-5 error body.`,
    requestId: null,
  })
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null
}

/**
 * The session-aware call: bearer token, COM-5 error, and one refresh-and-retry
 * after an expiry.
 */
export async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  // Resolved once, so a retry after a refresh goes to the environment the call began in even
  // if the page has moved on.
  const scope = options.environment ?? activeScope
  const pinned = { ...options, environment: scope }
  if (pinned.retried !== true) {
    const asked = askGate(pinned.method ?? 'GET', path, scope, options.mutates)
    if (asked !== null) await asked
  }

  const generation = slotFor(scope).generation
  const outcome = await perform(path, pinned)
  if (outcome.ok) return outcome.data as T

  if (
    await staleToken(outcome.status, outcome.error.code, generation, pinned.retried === true, scope)
  ) {
    return request<T>(path, { ...pinned, retried: true })
  }

  throw outcome.error
}

/** A call changes something unless it says it does not, or it is a read. */
function isMutation(method: string, mutates: boolean | undefined): boolean {
  if (mutates !== undefined) return mutates
  return !['GET', 'HEAD', 'OPTIONS'].includes(method.toUpperCase())
}

/**
 * The gate's answer when there is something to ask, null when there is not. A call that
 * needs no permission must not wait a tick for one: callers (and tests) rely on a request
 * leaving in the same turn it was made.
 */
function askGate(
  method: string,
  path: string,
  scope: EnvironmentScope,
  mutates: boolean | undefined,
): Promise<void> | null {
  if (mutationGate === null || !isMutation(method, mutates)) return null
  return mutationGate({ environment: scope, method: method.toUpperCase(), path })
}

/**
 * The upload twin of `request`: a POST of a Blob, reporting progress, with the
 * same bearer token, COM-5 mapping and one refresh-and-retry after an expiry.
 *
 * XHR rather than `fetch` because only XHR reports how much of a request body
 * has left the browser (`xhr.upload.onprogress`); the upload of a 512 MiB pack
 * needs a progress bar. The port is deliberately narrow: one method, one body
 * kind, and the status handed back because the packs endpoint answers 201 for a
 * new pack and 200 for bytes it already holds.
 */
export async function uploadWithProgress<T>(
  path: string,
  body: Blob,
  options: UploadOptions = {},
): Promise<UploadResult<T>> {
  const scope = options.environment ?? activeScope
  const pinned = { ...options, environment: scope }
  if (pinned.retried !== true) {
    const asked = askGate(options.method ?? 'POST', path, scope, undefined)
    if (asked !== null) await asked
  }

  const generation = slotFor(scope).generation
  const outcome = await performUpload(path, body, pinned)
  if (outcome.ok) return { status: outcome.status, data: outcome.data as T }

  if (
    await staleToken(outcome.status, outcome.error.code, generation, pinned.retried === true, scope)
  ) {
    // The Blob is re-sent: aborted and already-read bodies are the caller's, not
    // ours, and a Blob is safe to hand to XHR more than once.
    return uploadWithProgress<T>(path, body, { ...pinned, retried: true })
  }

  throw outcome.error
}

async function performUpload(path: string, body: Blob, options: UploadOptions): Promise<Outcome> {
  let response: XhrResponse
  try {
    response = await sendWithXhr(path, body, options)
  } catch (cause) {
    // A cancellation is the caller's own decision, so it must reach them as an
    // AbortError rather than be dressed up as a network failure.
    if (isAbortError(cause)) throw cause
    return {
      ok: false,
      status: 0,
      error: new ApiError({
        status: 0,
        code: 'network_error',
        message: `Could not upload to ${path}.`,
        requestId: null,
        cause,
      }),
    }
  }

  const data = parseJson(response.text)
  if (response.status >= 200 && response.status < 300) {
    return { ok: true, status: response.status, data }
  }
  return { ok: false, status: response.status, error: toApiError(response.status, data) }
}

interface XhrResponse {
  status: number
  text: string
}

function sendWithXhr(path: string, body: Blob, options: UploadOptions): Promise<XhrResponse> {
  return new Promise<XhrResponse>((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    const scope = options.environment ?? activeScope
    xhr.open(options.method ?? 'POST', `${baseUrl}${scope.prefix}${path}`)
    xhr.responseType = 'text'
    xhr.setRequestHeader('Accept', 'application/json')
    xhr.setRequestHeader(
      'Content-Type',
      options.contentType ?? (body.type === '' ? 'application/octet-stream' : body.type),
    )
    for (const [header, value] of Object.entries(options.headers ?? {})) {
      xhr.setRequestHeader(header, value)
    }
    const token = slotFor(scope).token
    if (token !== null) xhr.setRequestHeader('Authorization', `Bearer ${token}`)

    const signal = options.signal
    const onAbort = (): void => {
      xhr.abort()
      cleanup()
      reject(abortError())
    }
    if (signal !== undefined) {
      if (signal.aborted) {
        reject(abortError())
        return
      }
      signal.addEventListener('abort', onAbort, { once: true })
    }

    const cleanup = (): void => signal?.removeEventListener('abort', onAbort)

    xhr.upload.onprogress = (event: ProgressEvent): void => {
      options.onProgress?.({
        loaded: event.loaded,
        total: event.lengthComputable ? event.total : body.size,
      })
    }

    xhr.onload = (): void => {
      cleanup()
      resolve({ status: xhr.status, text: xhr.responseText })
    }
    xhr.onerror = (): void => {
      cleanup()
      reject(new Error('the upload transport failed'))
    }
    xhr.ontimeout = xhr.onerror
    xhr.onabort = (): void => {
      cleanup()
      reject(abortError())
    }

    try {
      xhr.send(body)
    } catch (cause) {
      cleanup()
      reject(cause)
    }
  })
}

function abortError(): DOMException {
  return new DOMException('The upload was aborted.', 'AbortError')
}

function isAbortError(cause: unknown): boolean {
  return cause instanceof DOMException && cause.name === 'AbortError'
}

/**
 * The same session handling, but handing back the response rather than a parsed
 * body, for a caller that has to read it as it arrives: the log tail.
 *
 * A stream cannot be retried the way a request can. The caller owns the read
 * loop, so it owns the decision to reconnect; what happens here is only the same
 * one refresh, on the same terms, before the stream is opened at all. A stream
 * that fails after it has started is the caller's to retry.
 */
export async function stream(path: string, options: RequestOptions = {}): Promise<Response> {
  const scope = options.environment ?? activeScope
  options = { ...options, environment: scope }
  const generation = slotFor(scope).generation
  const fetched = await fetchOnce(path, options)
  if (!fetched.ok) throw fetched.error

  const { response } = fetched
  if (response.ok) return response

  const error = toApiError(response.status, parseJson(await readText(response)))
  if (await staleToken(response.status, error.code, generation, options.retried === true, scope)) {
    return stream(path, { ...options, retried: true })
  }
  throw error
}

/**
 * Whether a refusal is one a refresh would fix, and whether the refresh has
 * already happened. Shared so that `request` and `stream` cannot drift on the
 * rules, which are the whole of WEB-4:
 *
 *  - only a 401, never a 403 (`insufficient_role` is the token working);
 *  - only a code that means the token itself is unusable;
 *  - only once, so a refusal cannot loop;
 *  - and only when no other request has already replaced the token while this
 *    one was in flight, which is what collapses five parallel refusals into one
 *    refresh rather than five.
 */
async function staleToken(
  status: number,
  code: string,
  generation: number,
  retried: boolean,
  scope: EnvironmentScope,
): Promise<boolean> {
  if (status !== 401 || retried || !isReplaceableTokenError(code)) return false
  const slot = slotFor(scope)
  if (generation === slot.generation) await refreshOnce(scope)
  return slot.generation !== generation
}

/**
 * The call the auth endpoints are made of: no bearer, and by construction no
 * refresh. A failed sign-in answers 401 `invalid_credentials`, and refreshing on
 * it would be both pointless and circular, since the refresh call is built from
 * this same function.
 */
export async function requestUnauthenticated<T>(
  path: string,
  options: RequestOptions = {},
): Promise<T> {
  const outcome = await perform(path, { ...options, auth: false })
  if (outcome.ok) return outcome.data as T
  throw outcome.error
}

function refreshOnce(scope: EnvironmentScope): Promise<void> {
  const slot = slotFor(scope)
  if (slot.refreshInFlight !== null) return slot.refreshInFlight

  const handler = refreshHandler
  // Nothing can establish a session, so the caller's 401 stands as it is.
  if (handler === null) return Promise.resolve()

  slot.refreshInFlight = handler(scope.key)
    .catch(() => {
      // A failed refresh is not this layer's error to report. The handler has
      // already cleared the session, and the original refusal is what the caller
      // should see rather than a second-order failure.
    })
    .finally(() => {
      slot.refreshInFlight = null
    })
  return slot.refreshInFlight
}
