// Factory Droid settings discovery, no-plan customModels option synthesis, and live ACP session
// model reconciliation.
//
// Factory Droid stores user custom models and session defaults in `.factory/settings.json` under
// `%USERPROFILE%\.factory\settings.json` on Windows and `~/.factory/settings.json` on POSIX.
// When no Factory subscription plan is active, reading `settings.json` directly populates Kettu's
// model picker and filters live ACP session model lists down to the user's `customModels`.

import { readFile, stat } from 'node:fs/promises'
import os from 'node:os'
import path from 'node:path'
import { parse as parseJsonc, type ParseError } from 'jsonc-parser'
import { isKettuManagedModelChoice, isKettuManagedModelValue } from '@shared/agent-providers'
import { addLogSecret } from '@shared/log/process-log'
import { DROID_MODE_OPTION_ID } from '@shared/permission-modes'
import type { Platform } from '@shared/platform'
import type { ConfigOption } from '@shared/thread'
import { getEnv, type Env } from '../find-command'
import { modeLabel } from '../started-mode'

const DROID_MODES = ['normal', 'auto-low', 'auto-medium', 'spec', 'auto-high'] as const
const DROID_MODE_SET: ReadonlySet<string> = new Set(DROID_MODES)

const EFFORT_LABELS: Readonly<Record<string, string>> = {
  off: 'Off',
  none: 'None',
  minimal: 'Minimal',
  low: 'Low',
  medium: 'Medium',
  high: 'High',
  xhigh: 'Extra High',
  max: 'Max',
}

const ANTHROPIC_BASE_EFFORTS = ['off', 'low', 'medium', 'high'] as const
const OPENAI_BASE_EFFORTS = ['none', 'low', 'medium', 'high'] as const

const SENSITIVE_AUTH_HEADER_RE =
  /(?:^|[_-])(?:api[_-]?key|apikey|token|secret|password|passwd|passphrase|credential|private[_-]?key|auth|authorization|bearer|cookie|session[_-]?key|gateway[_-]?key|access[_-]?key|client[_-]?secret|pat|jwt)(?:$|[_-])/i

const SENSITIVE_QUERY_PARAM_RE =
  /^(?:api[_-]?key|apikey|x-api-key|key|token|access[_-]?token|auth[_-]?token|auth|authorization|secret|password|passwd|client[_-]?secret|jwt|sig|signature)$/i

/** Maximum `.factory/settings.json` byte size read into memory before rejecting as malformed. */
const MAX_DROID_SETTINGS_BYTES = 2 * 1024 * 1024

const LONE_SURROGATE_RE = /[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?<![\uD800-\uDBFF])[\uDC00-\uDFFF]/

function hasControlOrLoneSurrogate(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i)
    if (code <= 0x1f || (code >= 0x7f && code <= 0x9f)) return true
  }
  return LONE_SURROGATE_RE.test(value)
}

function sanitizeDisplayName(raw: string, fallback: string): string {
  if (!hasControlOrLoneSurrogate(raw)) return raw
  let out = ''
  for (let i = 0; i < raw.length; i++) {
    const code = raw.charCodeAt(i)
    out += code <= 0x1f || (code >= 0x7f && code <= 0x9f) ? ' ' : raw[i]!
  }
  const cleaned = out
    .replace(new RegExp(LONE_SURROGATE_RE.source, 'g'), '')
    .replace(/\s+/g, ' ')
    .trim()
  return cleaned || fallback
}

type ConfigChoice = NonNullable<ConfigOption['choices']>[number]

export interface DroidConfigLocateOptions {
  env?: Env
  getEnv?: (name: string) => string | undefined
  home?: string
  platform?: Platform
  chosen?: string | null
  fs?: {
    stat?: typeof stat
    readFile?: typeof readFile
  }
}

export type DroidCustomProvider = 'anthropic' | 'openai' | 'generic-chat-completion-api'

export interface DroidCustomModel {
  id: string
  model: string
  displayName: string
  provider: DroidCustomProvider
  baseUrl: string | null
  hostLabel: string | null
  maxOutputTokens: number | null
  maxContextLimit: number | null
  noImageSupport: boolean
  reasoningEffort: string | null
  supportedReasoningEfforts: readonly string[] | null
}

export interface DroidDiscoveredModelEntry extends DroidCustomModel {
  /** Zero-based position in `settings.json` `customModels` array before filtering. */
  rawIndex: number
  /** User-declared `index` ordering value (`>= 0`), falling back to `rawIndex`. */
  index: number
  hasUrlCredentials: boolean
  authMode: 'bearer' | 'x-api-key' | null
  apiKey: string | null
  apiKeyEnvVar: string | null
  unresolvedAuthHeaders: readonly {
    authKind: 'bearer' | 'x-api-key'
    envVar: string
    headerName: string
  }[]
  headers: Record<string, string>
}

export interface ParsedDroidSettings {
  customModels: DroidCustomModel[]
  defaultModel: string | null
  defaultReasoningEffort: string | null
  defaultAutonomyMode: string | null
  modelFavorites: string[]
}

export interface DroidSettingsReadResult {
  settings: ParsedDroidSettings
  path: string | null
  fingerprint: string
  exists: boolean
  mtimeMs: number
  error?: boolean
  /** Deterministic content error (corrupt JSON or oversized file) for this stat fingerprint. */
  parseError?: boolean
}

export interface DroidSettingsSecretReadResult extends DroidSettingsReadResult {
  entries: DroidDiscoveredModelEntry[]
}

export interface DroidBuiltOptions {
  config: ConfigOption[]
  modelLevels: Record<string, ConfigOption | null>
  favoriteModels: string[]
}

export interface DroidConnectionOptions {
  /** Whether Factory Droid currently has an active subscription plan (`false` only when confirmed no-plan). */
  hasDroidPlan?: () => boolean | null
  /** Locate options for Factory Droid's `.factory/settings.json` on this slot. */
  droidConfigOptions?: () => DroidConfigLocateOptions
  /** Latest parsed `.factory/settings.json` snapshot cached on the slot for synchronous filtering. */
  droidSettings?: () => ParsedDroidSettings | null
  /** Allocates an ordered read ticket on the slot before reading `.factory/settings.json`. */
  beginDroidSettingsRead?: () => number
  /** Updates the slot's cached `.factory/settings.json` snapshot; returns `false` when rejected as stale. */
  noteDroidSettings?: (
    settings: ParsedDroidSettings,
    fingerprint?: string,
    options?: { error?: boolean; token?: number },
  ) => boolean | void
  /** Subscribes a live connection to `.factory/settings.json` or plan-state changes on the slot. */
  registerDroidReconciler?: (reconcile: () => Promise<void>) => () => void
}

export interface DroidSessionHooks extends DroidConnectionOptions {
  readonly env?: Env
  readonly home?: string
  readonly platform?: Platform
  log: (level: 'info' | 'warn' | 'error', message: string) => void
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function nonEmptyString(value: unknown): string | null {
  if (typeof value !== 'string') return null
  const trimmed = value.trim()
  return trimmed === '' ? null : trimmed
}

function positiveInt(value: unknown): number | null {
  if (typeof value === 'number' && Number.isInteger(value) && value > 0) return value
  if (typeof value === 'string' && /^\d+$/.test(value.trim())) {
    const num = Number(value.trim())
    return Number.isSafeInteger(num) && num > 0 ? num : null
  }
  return null
}

function nonNegativeInt(value: unknown): number | null {
  if (typeof value === 'number' && Number.isInteger(value) && value >= 0) return value
  if (typeof value === 'string' && /^\d+$/.test(value.trim())) {
    const num = Number(value.trim())
    return Number.isSafeInteger(num) && num >= 0 ? num : null
  }
  return null
}

function registerAuthSecret(raw: string): void {
  const trimmed = raw.trim()
  if (trimmed.length < 8) return
  addLogSecret(trimmed)
  const schemeMatch = /^(?:Bearer|Basic|Token)\s+(\S+)$/i.exec(trimmed)
  if (schemeMatch?.[1] && schemeMatch[1].length >= 8) {
    addLogSecret(schemeMatch[1])
  }
}

function lookupEnv(
  options: DroidConfigLocateOptions,
  name: string,
  platform: Platform,
): string | null {
  const hasExplicitEnv = options.getEnv !== undefined || options.env !== undefined
  const raw = options.getEnv
    ? options.getEnv(name)
    : options.env
      ? getEnv(options.env, name, platform)
      : !options.home && !hasExplicitEnv
        ? getEnv(process.env, name, platform)
        : undefined
  return nonEmptyString(raw)
}

function resolveUserPath(
  raw: string,
  home: string,
  pathApi: typeof path.posix | typeof path.win32,
): string {
  const trimmed = raw.trim()
  if (trimmed === '~') return home
  if (trimmed.startsWith('~/') || trimmed.startsWith('~\\')) {
    return pathApi.resolve(home, trimmed.slice(2))
  }
  return pathApi.resolve(home, trimmed)
}

function pushUnique(target: string[], candidate: string): void {
  if (!target.includes(candidate)) target.push(candidate)
}

/**
 * Resolves candidate paths for Factory Droid's `.factory/settings.json` across platforms.
 * Honors `chosen` (if set), else `%USERPROFILE%\.factory\settings.json` on Windows and
 * `$HOME/.factory/settings.json` on POSIX.
 */
export function resolveDroidSettingsPaths(options: DroidConfigLocateOptions = {}): string[] {
  const platform: Platform = options.platform ?? (process.platform as Platform)
  const pathApi = platform === 'win32' ? path.win32 : path.posix
  const home =
    nonEmptyString(options.home) ??
    lookupEnv(options, platform === 'win32' ? 'USERPROFILE' : 'HOME', platform) ??
    os.homedir()

  const candidates: string[] = []
  const chosen = nonEmptyString(options.chosen)
  if (chosen) {
    const resolved = resolveUserPath(chosen, home, pathApi)
    if (/\.jsonc?$/i.test(resolved)) {
      pushUnique(candidates, resolved)
    } else {
      pushUnique(candidates, pathApi.join(resolved, 'settings.json'))
    }
    return candidates
  }

  pushUnique(candidates, pathApi.join(home, '.factory', 'settings.json'))
  return candidates
}

/** Primary `.factory/settings.json` path for the given environment and platform. */
export function resolveDroidSettingsPath(options: DroidConfigLocateOptions = {}): string {
  return resolveDroidSettingsPaths(options)[0]!
}

/** Directory watch targets for external edits to Factory Droid's `.factory/settings.json`. */
export function droidConfigWatchTargets(
  options: DroidConfigLocateOptions = {},
): { dir: string; names: string[] }[] {
  const platform: Platform = options.platform ?? (process.platform as Platform)
  const pathApi = platform === 'win32' ? path.win32 : path.posix
  const grouped = new Map<string, string[]>()
  for (const file of resolveDroidSettingsPaths(options)) {
    const dir = pathApi.dirname(file)
    const name = pathApi.basename(file)
    const names = grouped.get(dir) ?? []
    if (!names.includes(name)) names.push(name)
    grouped.set(dir, names)
  }
  return [...grouped.entries()].map(([dir, names]) => ({ dir, names }))
}

/** True when `rawUrl` points directly at Factory's own official API service. */
export function isOfficialFactoryEndpoint(rawUrl: string): boolean {
  try {
    const host = new URL(rawUrl.trim()).hostname.toLowerCase()
    return host === 'factory.ai' || host.endsWith('.factory.ai')
  } catch {
    return false
  }
}

const TOKEN_LIKE_URL_USER_RE = /^(?:sk-|fk-|gh[pousr]_|github_pat_|eyJ|xox[abprs]-)/i

function isSecretLikeUrlUsername(username: string, password: string): boolean {
  const trimmed = username.trim()
  if (trimmed.length < 8) return false
  if (TOKEN_LIKE_URL_USER_RE.test(trimmed)) return true
  if (password === '' && trimmed.length >= 16) return true
  return trimmed.length >= 24 && /[0-9_-]/.test(trimmed)
}

export function registerDroidUrlSecret(raw: string): void {
  const trimmed = raw.trim()
  if (trimmed.length < 8) return
  addLogSecret(trimmed)
  try {
    const decoded = decodeURIComponent(trimmed)
    if (decoded.length >= 8 && decoded !== trimmed) addLogSecret(decoded)
  } catch {
    // Malformed percent-encoding; raw value is already registered for redaction.
  }
}

function sanitizeBaseUrl(rawUrl: string | null): {
  baseUrl: string | null
  hostLabel: string | null
  hasUrlCredentials: boolean
} {
  if (!rawUrl) return { baseUrl: null, hostLabel: null, hasUrlCredentials: false }
  let parsed: URL
  try {
    parsed = new URL(rawUrl)
  } catch {
    const userinfoMatch = /^[a-z][a-z0-9+.-]*:\/\/([^/@\s]+)@/i.exec(rawUrl.trim())
    if (userinfoMatch?.[1]) {
      const colon = userinfoMatch[1].indexOf(':')
      const user = colon >= 0 ? userinfoMatch[1].slice(0, colon) : userinfoMatch[1]
      const pass = colon >= 0 ? userinfoMatch[1].slice(colon + 1) : ''
      if (pass) registerDroidUrlSecret(pass)
      if (user && isSecretLikeUrlUsername(user, pass)) registerDroidUrlSecret(user)
    }
    return { baseUrl: null, hostLabel: null, hasUrlCredentials: false }
  }

  let hasUrlCredentials = parsed.username !== '' || parsed.password !== ''
  if (parsed.password) registerDroidUrlSecret(parsed.password)
  if (parsed.username && isSecretLikeUrlUsername(parsed.username, parsed.password)) {
    registerDroidUrlSecret(parsed.username)
  }

  const sensitiveParams: string[] = []
  for (const [paramKey, paramVal] of parsed.searchParams.entries()) {
    if (SENSITIVE_QUERY_PARAM_RE.test(paramKey.trim())) {
      hasUrlCredentials = true
      if (paramVal) registerDroidUrlSecret(paramVal)
      if (!sensitiveParams.includes(paramKey)) sensitiveParams.push(paramKey)
    }
  }

  const hostLabel = parsed.host || null
  if (!hasUrlCredentials) return { baseUrl: rawUrl, hostLabel, hasUrlCredentials: false }
  parsed.username = ''
  parsed.password = ''
  for (const paramKey of sensitiveParams) parsed.searchParams.delete(paramKey)
  return { baseUrl: parsed.toString(), hostLabel, hasUrlCredentials: true }
}

function normalizeDroidProvider(raw: unknown): DroidCustomProvider {
  const value = nonEmptyString(raw)?.toLowerCase()
  if (value === 'anthropic') return 'anthropic'
  if (value === 'openai' || value === 'responses') return 'openai'
  return 'generic-chat-completion-api'
}

function normalizeAutonomyMode(raw: unknown): string | null {
  const value = nonEmptyString(raw)?.toLowerCase()
  if (!value) return null
  if (value === 'default') return 'normal'
  return DROID_MODE_SET.has(value) ? value : null
}

function extractConfiguredReasoningEffort(entry: Record<string, unknown>): string | null {
  const direct = nonEmptyString(entry.reasoningEffort) ?? nonEmptyString(entry.reasoning_effort)
  if (direct) return direct.toLowerCase()
  const extraArgs = isRecord(entry.extraArgs) ? entry.extraArgs : null
  if (!extraArgs) return null
  const reasoning = isRecord(extraArgs.reasoning) ? extraArgs.reasoning : null
  const nested =
    nonEmptyString(reasoning?.effort) ??
    nonEmptyString(extraArgs.reasoning_effort) ??
    nonEmptyString(extraArgs.reasoningEffort)
  return nested ? nested.toLowerCase() : null
}

function extractSupportedEfforts(entry: Record<string, unknown>): readonly string[] | null {
  const raw = entry.supportedReasoningEfforts
  if (!Array.isArray(raw)) return null
  const seen = new Set<string>()
  const list: string[] = []
  for (const item of raw) {
    const value = nonEmptyString(item)?.toLowerCase()
    if (value && !seen.has(value)) {
      seen.add(value)
      list.push(value)
    }
  }
  return list
}

function parseEnvReference(raw: string): string | null {
  const braced = /^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$/.exec(raw)
  if (braced?.[1]) return braced[1]
  const plain = /^\$([A-Za-z_][A-Za-z0-9_]*)$/.exec(raw)
  return plain?.[1] ?? null
}

function resolveApiKeyValue(
  rawApiKey: string | null,
  options: DroidConfigLocateOptions,
  platform: Platform,
): { apiKey: string | null; apiKeyEnvVar: string | null } {
  if (!rawApiKey) return { apiKey: null, apiKeyEnvVar: null }
  const envVar = parseEnvReference(rawApiKey)
  if (envVar) {
    const resolved = lookupEnv(options, envVar, platform)
    if (resolved) registerAuthSecret(resolved)
    return { apiKey: resolved, apiKeyEnvVar: envVar }
  }
  registerAuthSecret(rawApiKey)
  return { apiKey: rawApiKey, apiKeyEnvVar: null }
}

function parseBearerEnvReference(raw: string): string | null {
  const match = /^Bearer\s+(?:\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*))$/i.exec(
    raw.trim(),
  )
  return match?.[1] ?? match?.[2] ?? null
}

function containsEnvPlaceholder(raw: string): boolean {
  return /\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$[A-Za-z_][A-Za-z0-9_]*/.test(raw)
}

function deleteHeaderInsensitive(record: Record<string, string>, target: string): void {
  const lower = target.toLowerCase()
  for (const existing of Object.keys(record)) {
    if (existing.toLowerCase() === lower) delete record[existing]
  }
}

const UNSAFE_OBJECT_KEYS = new Set(['__proto__', 'prototype', 'constructor'])

function isUnsafeObjectKey(key: string): boolean {
  return UNSAFE_OBJECT_KEYS.has(key)
}

function readHeadersRecord(
  entry: Record<string, unknown>,
  options: DroidConfigLocateOptions,
  platform: Platform,
): {
  headers: Record<string, string>
  unresolvedAuthHeaders: DroidDiscoveredModelEntry['unresolvedAuthHeaders']
} {
  const out: Record<string, string> = {}
  const unresolvedMap = new Map<
    string,
    DroidDiscoveredModelEntry['unresolvedAuthHeaders'][number]
  >()
  for (const field of [entry.extraHeaders, entry.headers, entry.customHeaders]) {
    if (!isRecord(field)) continue
    for (const [k, v] of Object.entries(field)) {
      const key = k.trim()
      const rawVal = nonEmptyString(v)
      if (!key || !rawVal || isUnsafeObjectKey(key) || isUnsafeObjectKey(key.toLowerCase())) {
        continue
      }
      const lower = key.toLowerCase()
      deleteHeaderInsensitive(out, lower)
      if (lower === 'authorization') {
        unresolvedMap.delete(lower)
        const bearerVar = parseBearerEnvReference(rawVal)
        const directVar = bearerVar ? null : parseEnvReference(rawVal)
        if (bearerVar) {
          const resolved = lookupEnv(options, bearerVar, platform)
          if (resolved) {
            registerAuthSecret(resolved)
            out[key] = `Bearer ${resolved}`
          } else {
            unresolvedMap.set(lower, { authKind: 'bearer', envVar: bearerVar, headerName: key })
          }
          continue
        }
        if (directVar) {
          const resolved = lookupEnv(options, directVar, platform)
          if (resolved) {
            registerAuthSecret(resolved)
            out[key] = resolved
          } else {
            // Keep raw Authorization header so discovery sees a stripped sensitive header and
            // rejects it rather than downgrading to `authKind: 'none'` or misclassifying as Bearer.
            out[key] = rawVal
          }
          continue
        }
        registerAuthSecret(rawVal)
        out[key] = rawVal
        continue
      }
      if (lower === 'x-api-key') {
        unresolvedMap.delete(lower)
        const envVar = parseEnvReference(rawVal)
        if (envVar) {
          const resolved = lookupEnv(options, envVar, platform)
          if (resolved) {
            registerAuthSecret(resolved)
            out[key] = resolved
          } else {
            unresolvedMap.set(lower, { authKind: 'x-api-key', envVar, headerName: key })
          }
          continue
        }
        registerAuthSecret(rawVal)
        out[key] = rawVal
        continue
      }
      // Never expand `${ENV_VAR}` on non-extracted headers so env secrets cannot leak into public
      // `discovered.headers` and non-secret env vars (e.g. HOME/NODE_ENV) never pollute log redaction.
      if (SENSITIVE_AUTH_HEADER_RE.test(key) && !containsEnvPlaceholder(rawVal)) {
        registerAuthSecret(rawVal)
      }
      out[key] = rawVal
    }
  }
  return { headers: out, unresolvedAuthHeaders: [...unresolvedMap.values()] }
}

function emptyParsedDroidSettings(): ParsedDroidSettings {
  return {
    customModels: [],
    defaultModel: null,
    defaultReasoningEffort: null,
    defaultAutonomyMode: null,
    modelFavorites: [],
  }
}

function parseDroidSettingsInternal(
  content: string,
  options: DroidConfigLocateOptions = {},
): {
  settings: ParsedDroidSettings
  entries: DroidDiscoveredModelEntry[]
  parseError?: boolean
} {
  const cleaned = content.replace(/^\uFEFF/, '')
  if (cleaned.trim() === '') {
    return { settings: emptyParsedDroidSettings(), entries: [], parseError: true }
  }

  const errors: ParseError[] = []
  const parsed: unknown = parseJsonc(cleaned, errors, { allowTrailingComma: true })
  if (errors.length > 0 || !isRecord(parsed)) {
    return { settings: emptyParsedDroidSettings(), entries: [], parseError: true }
  }

  const platform: Platform = options.platform ?? (process.platform as Platform)
  const sessionDefaults = isRecord(parsed.sessionDefaultSettings)
    ? parsed.sessionDefaultSettings
    : null

  const rawDefaultModel =
    nonEmptyString(sessionDefaults?.model) ?? nonEmptyString(parsed.model) ?? null
  const defaultModel =
    rawDefaultModel && !isKettuManagedModelValue(rawDefaultModel) ? rawDefaultModel : null

  const defaultReasoningEffort =
    (
      nonEmptyString(sessionDefaults?.reasoningEffort) ??
      nonEmptyString(sessionDefaults?.reasoning_effort) ??
      nonEmptyString(parsed.reasoningEffort)
    )?.toLowerCase() ?? null

  const defaultAutonomyMode =
    normalizeAutonomyMode(sessionDefaults?.autonomyMode) ??
    normalizeAutonomyMode(sessionDefaults?.autonomyLevel) ??
    normalizeAutonomyMode(parsed.autonomyMode) ??
    normalizeAutonomyMode(parsed.autonomyLevel)

  const modelFavorites: string[] = []
  if (Array.isArray(parsed.modelFavorites)) {
    for (const item of parsed.modelFavorites) {
      const fav = nonEmptyString(item)
      if (
        fav &&
        !hasControlOrLoneSurrogate(fav) &&
        !isKettuManagedModelValue(fav) &&
        !modelFavorites.includes(fav)
      ) {
        modelFavorites.push(fav)
      }
    }
  }

  const customModels: DroidCustomModel[] = []
  const entries: DroidDiscoveredModelEntry[] = []
  const seenIds = new Set<string>()
  const usedIds = new Set<string>()
  const rawList = Array.isArray(parsed.customModels) ? parsed.customModels : []

  // Collect explicit IDs first so generated `custom:<slug>-<n>` IDs never collide with them,
  // matching Factory Droid CLI's ID assignment for entries that omit `id`.
  for (const item of rawList) {
    if (!isRecord(item) || item.enabled === false || item.disabled === true) continue
    const candidateId = nonEmptyString(item.id)
    if (
      candidateId &&
      !/^custom:$/i.test(candidateId) &&
      !hasControlOrLoneSurrogate(candidateId) &&
      !isUnsafeObjectKey(candidateId) &&
      !isKettuManagedModelValue(candidateId)
    ) {
      usedIds.add(candidateId)
    }
  }

  for (let i = 0; i < rawList.length; i++) {
    const item = rawList[i]
    if (!isRecord(item)) continue
    if (item.enabled === false || item.disabled === true) continue

    const candidateId = nonEmptyString(item.id)
    const rawId = candidateId && !/^custom:$/i.test(candidateId) ? candidateId : null
    const rawModel = nonEmptyString(item.model)
    if (!rawId && !rawModel) continue

    const model = (rawModel ?? rawId!.replace(/^custom:/i, '')).trim()
    if (!model || hasControlOrLoneSurrogate(model) || isUnsafeObjectKey(model)) continue

    const rawDisplayName =
      nonEmptyString(item.displayName) ??
      nonEmptyString(item.display_name) ??
      nonEmptyString(item.name) ??
      model
    const displayName = sanitizeDisplayName(rawDisplayName, model)

    let id: string
    if (rawId) {
      id = rawId
    } else {
      const displaySlug = displayName.replace(/\s+/g, '-')
      const slugBase =
        displaySlug && !hasControlOrLoneSurrogate(displaySlug) && !isUnsafeObjectKey(displaySlug)
          ? displaySlug
          : model.replace(/\s+/g, '-')
      let suffix = 0
      let generated = `custom:${slugBase}-${suffix}`
      while (usedIds.has(generated)) {
        suffix++
        generated = `custom:${slugBase}-${suffix}`
      }
      usedIds.add(generated)
      id = generated
    }
    if (/^custom:$/i.test(id) || hasControlOrLoneSurrogate(id) || isUnsafeObjectKey(id)) continue
    if (isKettuManagedModelValue(id) || isKettuManagedModelValue(model)) continue
    const provider = normalizeDroidProvider(item.provider)
    const rawBaseUrl = nonEmptyString(item.baseUrl) ?? nonEmptyString(item.base_url)
    const { baseUrl, hostLabel, hasUrlCredentials } = sanitizeBaseUrl(rawBaseUrl)
    const maxOutputTokens = positiveInt(item.maxOutputTokens) ?? positiveInt(item.maxTokens)
    const maxContextLimit =
      positiveInt(item.maxContextLimit) ??
      positiveInt(item.contextWindow) ??
      positiveInt(item.maxInputTokens)
    const noImageSupport = item.noImageSupport === true
    const reasoningEffort = extractConfiguredReasoningEffort(item)
    const supportedReasoningEfforts = extractSupportedEfforts(item)

    const rawAuthMode = nonEmptyString(item.authMode)?.toLowerCase()
    const authMode: 'bearer' | 'x-api-key' | null =
      rawAuthMode === 'bearer' ? 'bearer' : rawAuthMode === 'x-api-key' ? 'x-api-key' : null
    const rawApiKey = nonEmptyString(item.apiKey) ?? nonEmptyString(item.api_key)
    const { apiKey, apiKeyEnvVar } = resolveApiKeyValue(rawApiKey, options, platform)
    const { headers, unresolvedAuthHeaders } = readHeadersRecord(item, options, platform)

    const publicModel: DroidCustomModel = {
      id,
      model,
      displayName,
      provider,
      baseUrl,
      hostLabel,
      maxOutputTokens,
      maxContextLimit,
      noImageSupport,
      reasoningEffort,
      supportedReasoningEfforts,
    }
    if (!seenIds.has(id)) {
      seenIds.add(id)
      customModels.push(publicModel)
    }
    entries.push({
      ...publicModel,
      rawIndex: i,
      index: nonNegativeInt(item.index) ?? i,
      hasUrlCredentials,
      authMode,
      apiKey,
      apiKeyEnvVar,
      unresolvedAuthHeaders,
      headers,
    })
  }

  return {
    settings: {
      customModels,
      defaultModel,
      defaultReasoningEffort,
      defaultAutonomyMode,
      modelFavorites,
    },
    entries,
  }
}

/**
 * Safely parses Factory Droid `.factory/settings.json` text into non-secret model and session
 * default metadata. Registers encountered auth credentials with `addLogSecret` and never throws.
 */
export function parseDroidSettingsContent(
  content: string,
  options: DroidConfigLocateOptions = {},
): ParsedDroidSettings {
  return parseDroidSettingsInternal(content, options).settings
}

function isMissingFsError(error: unknown): boolean {
  const code = (error as NodeJS.ErrnoException | null)?.code
  return code === 'ENOENT' || code === 'ENOTDIR' || code === 'EISDIR'
}

/** Lightweight mtime/size state of Factory Droid's `.factory/settings.json`. */
export async function droidSettingsState(
  options: DroidConfigLocateOptions = {},
): Promise<{ fingerprint: string; mtimeMs: number; exists: boolean; path: string | null }> {
  const statFn = options.fs?.stat ?? stat
  const candidates = resolveDroidSettingsPaths(options)
  for (const candidate of candidates) {
    try {
      const info = await statFn(candidate)
      if (!info.isFile()) continue
      return {
        fingerprint: `droid:${candidate}:${info.mtimeMs}:${info.size}`,
        mtimeMs: info.mtimeMs,
        exists: true,
        path: candidate,
      }
    } catch (error) {
      if (isMissingFsError(error)) continue
      return {
        fingerprint: `droid:error:${candidate}`,
        mtimeMs: 0,
        exists: false,
        path: candidate,
      }
    }
  }
  return {
    fingerprint: `droid:missing:${candidates[0] ?? ''}`,
    mtimeMs: 0,
    exists: false,
    path: null,
  }
}

/** Lightweight mtime/size fingerprint of Factory Droid's `.factory/settings.json`. */
export async function fingerprintDroidSettings(
  options: DroidConfigLocateOptions = {},
): Promise<string> {
  return (await droidSettingsState(options)).fingerprint
}

/** Reads Factory Droid's `.factory/settings.json` from disk without exposing raw credentials. */
export async function readDroidSettings(
  options: DroidConfigLocateOptions = {},
): Promise<DroidSettingsReadResult> {
  const full = await readDroidSettingsWithSecrets(options)
  return {
    settings: full.settings,
    path: full.path,
    fingerprint: full.fingerprint,
    exists: full.exists,
    mtimeMs: full.mtimeMs,
    ...(full.error ? { error: true } : {}),
    ...(full.parseError ? { parseError: true } : {}),
  }
}

/**
 * Reads Factory Droid's `.factory/settings.json` including resolved credentials exclusively for
 * host-side provider discovery and encrypted library import. Never throws on missing/invalid files.
 */
export async function readDroidSettingsWithSecrets(
  options: DroidConfigLocateOptions = {},
): Promise<DroidSettingsSecretReadResult> {
  const statFn = options.fs?.stat ?? stat
  const readFileFn = options.fs?.readFile ?? readFile
  const candidates = resolveDroidSettingsPaths(options)
  for (const candidate of candidates) {
    let info: Awaited<ReturnType<typeof stat>>
    try {
      info = await statFn(candidate)
    } catch (error) {
      if (isMissingFsError(error)) continue
      return {
        settings: emptyParsedDroidSettings(),
        entries: [],
        path: candidate,
        fingerprint: `droid:error:${candidate}`,
        exists: false,
        mtimeMs: 0,
        error: true,
      }
    }
    if (!info.isFile()) continue
    const statFp = `droid:${candidate}:${info.mtimeMs}:${info.size}`
    if (info.size > MAX_DROID_SETTINGS_BYTES) {
      return {
        settings: emptyParsedDroidSettings(),
        entries: [],
        path: candidate,
        fingerprint: statFp,
        exists: true,
        mtimeMs: info.mtimeMs,
        error: true,
        parseError: true,
      }
    }
    let content: string
    try {
      content = await readFileFn(candidate, 'utf8')
    } catch (error) {
      if (isMissingFsError(error)) continue
      return {
        settings: emptyParsedDroidSettings(),
        entries: [],
        path: candidate,
        fingerprint: statFp,
        exists: true,
        mtimeMs: info.mtimeMs,
        error: true,
      }
    }
    // Re-check byte length after read in case the file grew past the limit after `stat`.
    if (Buffer.byteLength(content, 'utf8') > MAX_DROID_SETTINGS_BYTES) {
      return {
        settings: emptyParsedDroidSettings(),
        entries: [],
        path: candidate,
        fingerprint: statFp,
        exists: true,
        mtimeMs: info.mtimeMs,
        error: true,
        parseError: true,
      }
    }
    const { settings, entries, parseError } = parseDroidSettingsInternal(content, options)
    if (parseError) {
      return {
        settings,
        entries: [],
        path: candidate,
        fingerprint: statFp,
        exists: true,
        mtimeMs: info.mtimeMs,
        error: true,
        parseError: true,
      }
    }
    return {
      settings,
      entries,
      path: candidate,
      fingerprint: statFp,
      exists: true,
      mtimeMs: info.mtimeMs,
    }
  }
  return {
    settings: emptyParsedDroidSettings(),
    entries: [],
    path: null,
    fingerprint: `droid:missing:${candidates[0] ?? ''}`,
    exists: false,
    mtimeMs: 0,
  }
}

function effortLabel(effort: string): string {
  return EFFORT_LABELS[effort] ?? effort.charAt(0).toUpperCase() + effort.slice(1)
}

function buildEffortOptionForCustomModel(
  model: DroidCustomModel,
  sessionDefaultEffort: string | null,
): ConfigOption | null {
  if (model.supportedReasoningEfforts) {
    if (model.supportedReasoningEfforts.length === 0) return null
    const levels = [...model.supportedReasoningEfforts]
    const value =
      (model.reasoningEffort && levels.includes(model.reasoningEffort)
        ? model.reasoningEffort
        : null) ??
      (sessionDefaultEffort && levels.includes(sessionDefaultEffort)
        ? sessionDefaultEffort
        : null) ??
      (levels.includes('high') ? 'high' : levels[0]!)
    return {
      id: 'reasoning_effort',
      name: 'Reasoning Effort',
      category: 'thought_level',
      type: 'select',
      value,
      choices: levels.map((level) => ({ value: level, name: effortLabel(level) })),
    }
  }

  // Generic OpenAI-compatible chat models do not expose reasoning effort unless explicitly configured.
  if (model.provider === 'generic-chat-completion-api' && !model.reasoningEffort) {
    return null
  }

  const baseLevels: string[] =
    model.provider === 'anthropic' ? [...ANTHROPIC_BASE_EFFORTS] : [...OPENAI_BASE_EFFORTS]

  for (const extra of [model.reasoningEffort, sessionDefaultEffort]) {
    if (extra && !baseLevels.includes(extra)) baseLevels.push(extra)
  }
  if (baseLevels.length === 0) return null

  const value =
    (model.reasoningEffort && baseLevels.includes(model.reasoningEffort)
      ? model.reasoningEffort
      : null) ??
    (sessionDefaultEffort && baseLevels.includes(sessionDefaultEffort)
      ? sessionDefaultEffort
      : null) ??
    (baseLevels.includes('high') ? 'high' : baseLevels[0]!)

  return {
    id: 'reasoning_effort',
    name: 'Reasoning Effort',
    category: 'thought_level',
    type: 'select',
    value,
    choices: baseLevels.map((level) => ({
      value: level,
      name: effortLabel(level),
    })),
  }
}

function toCustomModelChoice(model: DroidCustomModel): ConfigChoice {
  const description =
    model.hostLabel && model.model !== model.displayName
      ? `${model.model} \u00b7 ${model.hostLabel}`
      : (model.hostLabel ?? (model.model !== model.displayName ? model.model : undefined))
  return {
    value: model.id,
    name: model.displayName,
    modelId: model.model,
    ...(description ? { description } : {}),
  }
}

function resolvePreferredCustomModelId(
  customModels: readonly DroidCustomModel[],
  defaultModel: string | null,
): string {
  if (defaultModel) {
    const exact = customModels.find((m) => m.id === defaultModel)
    if (exact) return exact.id
    const byModel = customModels.find((m) => m.model === defaultModel)
    if (byModel) return byModel.id
  }
  return customModels[0]!.id
}

/**
 * Synthesizes Kettu's `ConfigOption[]` (`autonomy_level`, `model`, and active `reasoning_effort`),
 * per-model `modelLevels`, and `favoriteModels` from Droid's `customModels` when no plan is active.
 */
export function buildDroidCustomModelsOptions(
  settings: ParsedDroidSettings,
): DroidBuiltOptions | null {
  const { customModels } = settings
  if (customModels.length === 0) return null

  const activeModelId = resolvePreferredCustomModelId(customModels, settings.defaultModel)
  const modelLevels: Record<string, ConfigOption | null> = {}
  for (const model of customModels) {
    if (isUnsafeObjectKey(model.id)) continue
    modelLevels[model.id] = buildEffortOptionForCustomModel(model, settings.defaultReasoningEffort)
  }

  const autonomyValue = settings.defaultAutonomyMode ?? 'normal'
  const modeOption: ConfigOption = {
    id: DROID_MODE_OPTION_ID,
    name: 'Autonomy Level',
    category: 'mode',
    type: 'select',
    value: DROID_MODE_SET.has(autonomyValue) ? autonomyValue : 'normal',
    choices: DROID_MODES.map((mode) => {
      const label = modeLabel('droid', mode)
      return {
        value: mode,
        name: label.name,
        ...(label.description ? { description: label.description } : {}),
      }
    }),
  }

  const modelOption: ConfigOption = {
    id: 'model',
    name: 'Model',
    category: 'model',
    type: 'select',
    value: activeModelId,
    choices: customModels.map(toCustomModelChoice),
  }

  const activeEffort = modelLevels[activeModelId] ?? null
  const config: ConfigOption[] = activeEffort
    ? [modeOption, modelOption, activeEffort]
    : [modeOption, modelOption]

  const customIdSet = new Set(customModels.map((m) => m.id))
  const favoriteModels = settings.modelFavorites.filter((id) => customIdSet.has(id))

  return { config, modelLevels, favoriteModels }
}

function enrichCustomModelChoice(choice: ConfigChoice, configured: DroidCustomModel): ConfigChoice {
  const enriched = toCustomModelChoice(configured)
  const next: ConfigChoice = {
    ...choice,
    name: enriched.name,
    modelId: enriched.modelId,
  }
  if (enriched.description) {
    next.description = enriched.description
  } else {
    delete next.description
  }
  return next
}

/**
 * Enriches or appends `customModels` from `.factory/settings.json` into a plan-backed or existing
 * `ConfigOption[]` while keeping all official Factory models and the active selection intact.
 */
export function mergeDroidCustomModelsIntoConfig(
  liveConfig: readonly ConfigOption[],
  settings: ParsedDroidSettings,
  options?: { preserveUnmatchedValue?: boolean; previousCustomIds?: ReadonlySet<string> },
): ConfigOption[] {
  const modelIndex = liveConfig.findIndex(
    (opt) => opt.type === 'select' && (opt.category === 'model' || opt.id === 'model'),
  )
  if (modelIndex < 0) return [...liveConfig]

  const byId = new Map(settings.customModels.map((m) => [m.id, m]))
  const liveModel = liveConfig[modelIndex]!
  const seen = new Set<string>()
  const choices: ConfigChoice[] = []

  for (const choice of liveModel.choices ?? []) {
    if (isKettuManagedModelChoice(choice)) continue
    const configured = byId.get(choice.value)
    if (configured) {
      seen.add(choice.value)
      choices.push(enrichCustomModelChoice(choice, configured))
      continue
    }
    // Drop removed `custom:*` (or previously tracked custom) entries while keeping official models.
    if (
      choice.value.toLowerCase().startsWith('custom:') ||
      options?.previousCustomIds?.has(choice.value) === true
    ) {
      continue
    }
    seen.add(choice.value)
    choices.push(choice)
  }

  for (const model of settings.customModels) {
    if (seen.has(model.id)) continue
    seen.add(model.id)
    choices.push(toCustomModelChoice(model))
  }

  const liveValue = typeof liveModel.value === 'string' ? liveModel.value : ''
  const value =
    choices.some((c) => c.value === liveValue) ||
    (options?.preserveUnmatchedValue === true && liveValue !== '')
      ? liveValue
      : (choices[0]?.value ?? '')

  return liveConfig.map((opt, idx) => (idx === modelIndex ? { ...liveModel, value, choices } : opt))
}

/**
 * Extracts per-model `reasoning_effort` `ConfigOption | null` entries from raw ACP `configOptions`
 * `_meta.factory.supportedReasoningEfforts` metadata when Droid advertises them.
 */
export function extractDroidFactoryModelLevels(
  rawConfigOptions: unknown,
  allowedModelIds?: ReadonlySet<string>,
): Record<string, ConfigOption | null> | undefined {
  if (!Array.isArray(rawConfigOptions)) return undefined
  const levels: Record<string, ConfigOption | null> = {}

  const visitChoice = (item: unknown): void => {
    if (!isRecord(item)) return
    if (Array.isArray(item.options)) {
      for (const nested of item.options) visitChoice(nested)
      return
    }
    const value = nonEmptyString(item.value)
    if (!value || isUnsafeObjectKey(value) || isKettuManagedModelValue(value)) return
    if (allowedModelIds && !allowedModelIds.has(value)) return
    const meta = isRecord(item._meta) ? item._meta : null
    const factory = isRecord(meta?.factory) ? meta.factory : null
    if (!factory || !Array.isArray(factory.supportedReasoningEfforts)) return

    const efforts: string[] = []
    for (const rawEffort of factory.supportedReasoningEfforts) {
      const effort = nonEmptyString(rawEffort)?.toLowerCase()
      if (effort && !efforts.includes(effort)) efforts.push(effort)
    }
    if (efforts.length === 0) {
      levels[value] = null
      return
    }
    const defaultEffort = nonEmptyString(factory.defaultReasoningEffort)?.toLowerCase()
    const selected = defaultEffort && efforts.includes(defaultEffort) ? defaultEffort : efforts[0]!
    levels[value] = {
      id: 'reasoning_effort',
      name: 'Reasoning Effort',
      category: 'thought_level',
      type: 'select',
      value: selected,
      choices: efforts.map((effort) => ({
        value: effort,
        name: effortLabel(effort),
      })),
    }
  }

  for (const rawOption of rawConfigOptions) {
    if (!isRecord(rawOption)) continue
    const id = nonEmptyString(rawOption.id) ?? nonEmptyString(rawOption.configId)
    const category = nonEmptyString(rawOption.category)
    if (category !== 'model' && id !== 'model') continue
    if (Array.isArray(rawOption.options)) {
      for (const item of rawOption.options) visitChoice(item)
    }
  }

  return Object.keys(levels).length > 0 ? levels : undefined
}

/**
 * Filters a live ACP session's `ConfigOption[]` down to the user's configured `customModels` when
 * Factory Droid has confirmed no active subscription plan, returning `switchToModel` when the live
 * session started on an unusable Factory plan-only model.
 */
export function reconcileDroidNoPlanSessionConfig(
  liveConfig: readonly ConfigOption[],
  settings: ParsedDroidSettings,
  options?: { preserveUnmatchedValue?: boolean; synthesizeMissing?: boolean },
): { config: ConfigOption[]; switchToModel: string | null; modelOptionId: string } {
  if (settings.customModels.length === 0) {
    return { config: [...liveConfig], switchToModel: null, modelOptionId: 'model' }
  }

  const synthesizeMissing = options?.synthesizeMissing !== false
  const byId = new Map(settings.customModels.map((m) => [m.id, m]))
  const modelIndex = liveConfig.findIndex(
    (opt) => opt.type === 'select' && (opt.category === 'model' || opt.id === 'model'),
  )

  if (modelIndex < 0) {
    if (!synthesizeMissing) {
      return { config: [...liveConfig], switchToModel: null, modelOptionId: 'model' }
    }
    const built = buildDroidCustomModelsOptions(settings)
    if (!built) return { config: [...liveConfig], switchToModel: null, modelOptionId: 'model' }
    const modelOpt = built.config.find((opt) => opt.category === 'model')!
    const next = [...liveConfig, modelOpt]
    if (!next.some((opt) => opt.category === 'thought_level')) {
      const effort = built.modelLevels[String(modelOpt.value)]
      if (effort) next.push(effort)
    }
    return { config: next, switchToModel: null, modelOptionId: modelOpt.id }
  }

  const liveModel = liveConfig[modelIndex]!
  const seen = new Set<string>()
  const choices: ConfigChoice[] = []

  for (const choice of liveModel.choices ?? []) {
    if (isKettuManagedModelChoice(choice)) continue
    const configured = byId.get(choice.value)
    if (!configured) continue
    seen.add(choice.value)
    choices.push(enrichCustomModelChoice(choice, configured))
  }

  for (const model of settings.customModels) {
    if (seen.has(model.id)) continue
    seen.add(model.id)
    choices.push(toCustomModelChoice(model))
  }

  const liveValue = typeof liveModel.value === 'string' ? liveModel.value : ''
  const keepsLive = choices.some((c) => c.value === liveValue)
  const preferredModel = resolvePreferredCustomModelId(settings.customModels, settings.defaultModel)
  const switchToModel = keepsLive ? null : preferredModel
  const effectiveValue =
    keepsLive || (options?.preserveUnmatchedValue === true && liveValue !== '')
      ? liveValue
      : preferredModel

  const switchedModel = !keepsLive && effectiveValue !== liveValue
  let next = liveConfig.map((opt, idx) =>
    idx === modelIndex ? { ...liveModel, value: effectiveValue, choices } : opt,
  )

  if (switchedModel) {
    // Strip the discarded official model's thought_level and recompute for the replacement custom
    // model (omitting it when unsupported) so hidden probes never leak official effort levels.
    next = next.filter((opt) => opt.category !== 'thought_level' && opt.id !== 'reasoning_effort')
    const targetCustom = byId.get(effectiveValue)
    const effort = targetCustom
      ? buildEffortOptionForCustomModel(targetCustom, settings.defaultReasoningEffort)
      : null
    if (effort) next.push(effort)
  } else if (synthesizeMissing && !next.some((opt) => opt.category === 'thought_level')) {
    const targetCustom = byId.get(keepsLive ? liveValue : preferredModel)
    const effort = targetCustom
      ? buildEffortOptionForCustomModel(targetCustom, settings.defaultReasoningEffort)
      : null
    if (effort) next.push(effort)
  }

  return { config: next, switchToModel, modelOptionId: liveModel.id }
}

export { DroidSessionConfig } from './droid-session-config'
