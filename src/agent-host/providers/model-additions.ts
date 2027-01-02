// Refuses to add a model whose id the provider already has, which would replace that model.

import {
  PROVIDER_MAX_MODELS,
  PROVIDER_MAX_NAME_CHARS,
  withProviderModels,
  type ProviderModel,
  type ProviderUpdatePatch,
} from '@shared/providers'
import { HostError } from '../errors'
import { existingModelSupportsProtocol } from './backup'
import { storedModel } from './model-facts'
import type { StoredProvider } from './stored-file'
import { validateModel } from './validate'

const MODEL_NAME_LONE_SURROGATE_RE =
  /[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?<![\uD800-\uDBFF])[\uDC00-\uDFFF]/g

function stripControlChars(raw: string): string {
  let out = ''
  for (let i = 0; i < raw.length; i++) {
    const code = raw.charCodeAt(i)
    out += code <= 0x1f || (code >= 0x7f && code <= 0x9f) ? ' ' : raw[i]!
  }
  return out
}

export function sanitizeImportedModelName(raw: string | undefined, fallbackId: string): string {
  const cleaned = stripControlChars(raw ?? '')
    .replace(MODEL_NAME_LONE_SURROGATE_RE, '')
    .trim()
  const chosen = cleaned || fallbackId.trim()
  let sliced = chosen.slice(0, PROVIDER_MAX_NAME_CHARS)
  if (sliced.length > 0) {
    const lastCode = sliced.charCodeAt(sliced.length - 1)
    if (lastCode >= 0xd800 && lastCode <= 0xdbff) {
      sliced = sliced.slice(0, -1)
    }
  }
  return sliced
}

/** `patch` against the models as they are now, since the client's list may be an older one. */
export function refuseTakenModelIds(
  patch: Pick<ProviderUpdatePatch, 'models' | 'addedModelIds'>,
  current: readonly ProviderModel[],
): void {
  if (!patch.models) return
  const added = new Set(patch.addedModelIds)
  const currentById = new Map(current.map((model) => [model.id, model]))
  for (const model of patch.models) {
    const last = currentById.get(model.id)
    if (!last) continue
    // Clients up to 0.1.99 do not name what they add. Only their Add form turns a model of the
    // provider or the preset into the user's own: editing one keeps its source.
    const addedOver = model.source === 'custom' && model.userModified && last.source !== 'custom'
    if (added.has(model.id) || addedOver) {
      throw new HostError(
        'invalid_params',
        `"${last.name || last.id}" already has the model ID "${last.id}". Edit that model instead.`,
      )
    }
  }
}

/**
 * Appends sanitized, validated incoming models not yet present on `current` while enforcing
 * `PROVIDER_MAX_MODELS`. Returns `null` when all requested models already exist, and throws
 * `HostError('invalid_params')` if adding the missing models would exceed `PROVIDER_MAX_MODELS`.
 */
export function appendMissingModels(
  current: readonly ProviderModel[],
  incoming: readonly ProviderModel[],
): ProviderModel[] | null {
  const existingById = new Map(current.map((model) => [model.id, model]))
  const seen = new Set(existingById.keys())
  const added: ProviderModel[] = []
  for (const item of incoming) {
    const trimmedId = typeof item.id === 'string' ? item.id.trim() : ''
    if (!trimmedId) continue
    if (seen.has(trimmedId)) {
      const existing = existingById.get(trimmedId)
      if (
        existing &&
        item.protocols &&
        item.protocols.length > 0 &&
        item.protocols.some((p) => !existingModelSupportsProtocol(existing, p))
      ) {
        throw new HostError(
          'invalid_params',
          `Model "${trimmedId}" already exists with an incompatible protocol route.`,
        )
      }
      continue
    }
    const sanitizedName =
      item.name !== undefined ? sanitizeImportedModelName(item.name, trimmedId) : undefined
    const validated = validateModel({
      ...item,
      id: trimmedId,
      ...(sanitizedName ? { name: sanitizedName } : { name: undefined }),
    })
    seen.add(validated.id)
    added.push(validated)
  }
  if (added.length === 0) return null
  if (current.length + added.length > PROVIDER_MAX_MODELS) {
    throw new HostError(
      'invalid_params',
      `Provider cannot exceed ${PROVIDER_MAX_MODELS} models (currently has ${current.length}, adding ${added.length}).`,
    )
  }
  return [...current, ...added]
}

/**
 * Merges missing validated models into an existing provider entry and persists the snapshot,
 * refusing plugin-managed providers and treating all-existing incoming models as a no-op.
 */
export async function applyMergedProviderModels(
  entries: Map<string, StoredProvider>,
  providerId: string,
  incoming: readonly ProviderModel[],
  now: () => number,
  writeSnapshot: (providerId: string, next: StoredProvider) => Promise<void>,
): Promise<{ entry: StoredProvider; changed: boolean }> {
  const current = entries.get(providerId)
  if (!current) throw new HostError('not_found', `Provider "${providerId}" was not found.`)
  if (current.kind === 'plugin') {
    throw new HostError('invalid_params', `Plugin provider "${current.id}" cannot merge models.`)
  }
  const merged = appendMissingModels(current.models, incoming)
  if (!merged) return { entry: current, changed: false }
  const updated = withProviderModels(structuredClone(current), merged)
  const next: StoredProvider = {
    ...updated,
    models: updated.models.map(storedModel),
    updatedAt: now(),
  }
  await writeSnapshot(providerId, next)
  entries.set(providerId, next)
  return { entry: next, changed: true }
}
