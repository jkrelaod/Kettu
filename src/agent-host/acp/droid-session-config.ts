// Per-connection Factory Droid live ACP session config reconciler shared across ACP v1 and ACP v2.
// Restricts models to `customModels` only when `hasDroidPlan()` is explicitly `false`, enriches
// custom model labels without removing official models when `true`, reconciles already-open
// sessions on settings or plan transitions, and isolates `providerLaunch` sessions.

import { isKettuManagedModelChoice } from '@shared/agent-providers'
import type { ConfigOption } from '@shared/thread'
import type { SessionOptions, SessionTarget } from '../connection'
import {
  buildDroidCustomModelsOptions,
  extractDroidFactoryModelLevels,
  mergeDroidCustomModelsIntoConfig,
  readDroidSettings,
  reconcileDroidNoPlanSessionConfig,
  type DroidSessionHooks,
  type ParsedDroidSettings,
} from './droid-config'

const TARGET_RECONCILE_DELAYS_MS = [0, 5, 15, 50, 150, 500] as const
const PROMPT_END_RETRY_DELAYS_MS = [0, 5, 15, 50] as const

type DroidSetModelFn = (
  optionId: string,
  model: string,
  currentConfig?: ConfigOption[],
) => Promise<ConfigOption[]>

interface TrackedDroidSession {
  hidden: SessionOptions['hidden']
  getTarget?: () => SessionTarget | undefined
  isBusy?: () => boolean
  setModel: DroidSetModelFn
  deferredSwitchPending?: boolean
  promptEndAttempts?: number
  needsTargetReconcile?: boolean
  targetReconcileAttempts?: number
}

function findSelectModelOption(config: readonly ConfigOption[]): ConfigOption | undefined {
  return config.find(
    (opt) => opt.type === 'select' && (opt.category === 'model' || opt.id === 'model'),
  )
}

function isModelSelectOption(opt: ConfigOption): boolean {
  return opt.type === 'select' && (opt.category === 'model' || opt.id === 'model')
}

function isReasoningOption(opt: ConfigOption): boolean {
  return opt.category === 'thought_level' || opt.id === 'reasoning_effort'
}

/**
 * Applies only the confirmed model and reasoning options from `updated` onto `latestLive` so
 * unrelated concurrent session edits (such as ACP v2 `mode` / autonomy updates completed while
 * `setModel` was awaiting) are never overwritten by an older RPC snapshot.
 */
function applyUpdatedModelAndReasoning(
  latestLive: readonly ConfigOption[],
  updated: readonly ConfigOption[],
): ConfigOption[] {
  if (updated.length === 0) return latestLive.filter((opt) => !isReasoningOption(opt))
  const updatedModel = updated.find(isModelSelectOption)
  const updatedReasoning = updated.filter(isReasoningOption)
  const out: ConfigOption[] = []
  let insertedModel = false
  let insertedReasoning = false
  for (const opt of latestLive) {
    if (isModelSelectOption(opt)) {
      out.push(updatedModel ?? opt)
      insertedModel = true
      continue
    }
    if (isReasoningOption(opt)) {
      if (!insertedReasoning && updatedReasoning.length > 0) {
        out.push(...updatedReasoning)
        insertedReasoning = true
      }
      continue
    }
    out.push(opt)
  }
  if (!insertedModel && updatedModel) out.push(updatedModel)
  if (!insertedReasoning && updatedReasoning.length > 0) out.push(...updatedReasoning)
  return out
}

function hasOfficialDroidChoices(
  config: readonly ConfigOption[],
  settings: ParsedDroidSettings,
  previousCustomIds: ReadonlySet<string>,
): boolean {
  const modelOpt = findSelectModelOption(config)
  if (!modelOpt?.choices?.length) return false
  const customIds = new Set<string>([
    ...previousCustomIds,
    ...settings.customModels.map((m) => m.id),
  ])
  return modelOpt.choices.some(
    (c) =>
      !isKettuManagedModelChoice(c) &&
      !c.value.trim().toLowerCase().startsWith('custom:') &&
      !customIds.has(c.value),
  )
}

function restoreRawOfficialChoices(
  liveConfig: readonly ConfigOption[],
  rawModel: ConfigOption | undefined,
  knownCustomIds: ReadonlySet<string>,
): ConfigOption[] {
  if (!rawModel?.choices?.length) return [...liveConfig]
  const liveModel = findSelectModelOption(liveConfig)
  if (!liveModel) return [...liveConfig]
  const seen = new Set<string>()
  const choices = [...rawModel.choices].filter((c) => {
    if (c.value.trim().toLowerCase().startsWith('custom:') || knownCustomIds.has(c.value)) {
      return false
    }
    if (seen.has(c.value)) return false
    seen.add(c.value)
    return true
  })
  for (const choice of liveModel.choices ?? []) {
    if (seen.has(choice.value)) continue
    seen.add(choice.value)
    choices.push(choice)
  }
  return liveConfig.map((opt) => (opt === liveModel ? { ...liveModel, choices } : opt))
}

/**
 * Per-connection Droid config reconciler shared across ACP v1 and ACP v2 connections.
 * Restricts models to `customModels` only when `hasDroidPlan()` is explicitly `false` (confirmed
 * no-plan), enriches custom model labels without removing official models when `true`, reconciles
 * already-open sessions on settings or plan transitions, and isolates `providerLaunch` sessions.
 */
export class DroidSessionConfig {
  private cachedSettings: ParsedDroidSettings | null = null
  private readonly knownCustomIds = new Set<string>()
  private readonly providerSessionIds = new Set<string>()
  private readonly liveSessions = new Map<string, TrackedDroidSession>()
  private readonly rawModelOptions = new Map<string, ConfigOption>()
  private readonly configQueues = new Map<string, Promise<void>>()
  private readonly promptEndTimers = new Map<string, ReturnType<typeof setTimeout>>()
  private readonly targetReconcileTimers = new Map<string, ReturnType<typeof setTimeout>>()
  private unregisterReconciler: (() => void) | null = null
  private disposed = false
  private reconcileGeneration = 0
  private reconcileQueued = false
  private reconcileRun: Promise<void> | null = null

  constructor(private readonly getHooks: () => DroidSessionHooks) {}

  private get noPlanActive(): boolean {
    return this.getHooks().hasDroidPlan?.() === false
  }

  private activeSettings(): ParsedDroidSettings | null {
    return this.getHooks().droidSettings?.() ?? this.cachedSettings
  }

  private ensureReconcilerRegistered(): void {
    if (this.disposed || this.unregisterReconciler) return
    const register = this.getHooks().registerDroidReconciler
    if (!register) return
    this.unregisterReconciler = register(() => this.reconcileOpenSessions())
  }

  private recordRawModelOption(
    sessionId: string | undefined,
    config: readonly ConfigOption[],
    overwrite: boolean,
  ): void {
    if (!sessionId || this.providerSessionIds.has(sessionId)) return
    if (!overwrite && this.rawModelOptions.has(sessionId)) return
    const modelOpt = findSelectModelOption(config)
    if (!modelOpt?.choices?.length) return
    this.rawModelOptions.set(sessionId, {
      ...modelOpt,
      choices: modelOpt.choices.map((c) => ({ ...c })),
    })
  }

  private rememberKnownCustomModels(settings: ParsedDroidSettings): void {
    for (const model of settings.customModels) {
      this.knownCustomIds.add(model.id)
    }
  }

  private cancelSessionTimers(sessionId: string): void {
    const promptTimer = this.promptEndTimers.get(sessionId)
    if (promptTimer) {
      clearTimeout(promptTimer)
      this.promptEndTimers.delete(sessionId)
    }
    const targetTimer = this.targetReconcileTimers.get(sessionId)
    if (targetTimer) {
      clearTimeout(targetTimer)
      this.targetReconcileTimers.delete(sessionId)
    }
  }

  private scheduleTargetReconcile(sessionId: string): void {
    if (this.disposed) return
    const tracked = this.liveSessions.get(sessionId)
    if (!tracked?.needsTargetReconcile || this.targetReconcileTimers.has(sessionId)) return
    const attempt = tracked.targetReconcileAttempts ?? 0
    if (attempt >= TARGET_RECONCILE_DELAYS_MS.length) return
    tracked.targetReconcileAttempts = attempt + 1
    const timer = setTimeout(() => {
      this.targetReconcileTimers.delete(sessionId)
      if (this.liveSessions.get(sessionId)?.needsTargetReconcile) {
        void this.reconcileOpenSessions()
      }
    }, TARGET_RECONCILE_DELAYS_MS[attempt])
    timer.unref?.()
    this.targetReconcileTimers.set(sessionId, timer)
  }

  private isSessionBusy(tracked: TrackedDroidSession, target: SessionTarget): boolean {
    return tracked.isBusy?.() === true || target.context().thread.session.status === 'running'
  }

  noteSessionOptions(sessionId: string, options?: SessionOptions): void {
    if (options?.providerLaunch) {
      this.providerSessionIds.add(sessionId)
      this.liveSessions.delete(sessionId)
      this.rawModelOptions.delete(sessionId)
      this.cancelSessionTimers(sessionId)
    } else {
      this.providerSessionIds.delete(sessionId)
    }
  }

  /** Runs Droid config mutations for a session strictly one at a time so prompts wait for switches. */
  serializeConfig<T>(sessionId: string, run: () => Promise<T>): Promise<T> {
    const previous = this.configQueues.get(sessionId)
    const result = previous ? previous.then(run) : run()
    const tail = result.then(
      () => {},
      () => {},
    )
    this.configQueues.set(sessionId, tail)
    void tail.finally(() => {
      if (this.configQueues.get(sessionId) === tail) this.configQueues.delete(sessionId)
    })
    return result
  }

  hasPendingConfig(sessionId: string): boolean {
    return this.configQueues.has(sessionId)
  }

  async waitForPendingConfig(sessionId: string): Promise<void> {
    for (;;) {
      const queued = this.configQueues.get(sessionId)
      if (!queued) return
      await queued
      if (this.configQueues.get(sessionId) === queued) return
    }
  }

  forgetSession(sessionId: string): void {
    this.providerSessionIds.delete(sessionId)
    this.liveSessions.delete(sessionId)
    this.rawModelOptions.delete(sessionId)
    this.configQueues.delete(sessionId)
    this.cancelSessionTimers(sessionId)
  }

  onTargetRegistered(sessionId: string): void {
    if (this.disposed) return
    const tracked = this.liveSessions.get(sessionId)
    if (!tracked?.needsTargetReconcile) return
    tracked.targetReconcileAttempts = 0
    const target = tracked.getTarget?.()
    if (target && target.context().thread.session.config.length > 0) {
      void this.reconcileOpenSessions()
      return
    }
    this.scheduleTargetReconcile(sessionId)
  }

  private schedulePromptEndReconcile(sessionId: string): void {
    if (this.disposed) return
    const tracked = this.liveSessions.get(sessionId)
    if (!tracked?.deferredSwitchPending || this.promptEndTimers.has(sessionId)) return
    const attempt = tracked.promptEndAttempts ?? 0
    if (attempt >= PROMPT_END_RETRY_DELAYS_MS.length) return
    tracked.promptEndAttempts = attempt + 1
    const timer = setTimeout(() => {
      this.promptEndTimers.delete(sessionId)
      const current = this.liveSessions.get(sessionId)
      if (!current?.deferredSwitchPending) return
      const target = current.getTarget?.()
      if (target && this.isSessionBusy(current, target)) {
        this.schedulePromptEndReconcile(sessionId)
        return
      }
      void this.reconcileOpenSessions()
    }, PROMPT_END_RETRY_DELAYS_MS[attempt])
    timer.unref?.()
    this.promptEndTimers.set(sessionId, timer)
  }

  onPromptEnd(sessionId: string): void {
    if (this.disposed) return
    const tracked = this.liveSessions.get(sessionId)
    if (!tracked?.deferredSwitchPending) return
    const prev = this.promptEndTimers.get(sessionId)
    if (prev) {
      clearTimeout(prev)
      this.promptEndTimers.delete(sessionId)
    }
    tracked.promptEndAttempts = 0
    this.schedulePromptEndReconcile(sessionId)
  }

  clear(): void {
    this.disposed = true
    for (const timer of this.promptEndTimers.values()) clearTimeout(timer)
    this.promptEndTimers.clear()
    for (const timer of this.targetReconcileTimers.values()) clearTimeout(timer)
    this.targetReconcileTimers.clear()
    this.providerSessionIds.clear()
    this.liveSessions.clear()
    this.rawModelOptions.clear()
    this.configQueues.clear()
    this.cachedSettings = null
    this.knownCustomIds.clear()
    this.reconcileQueued = false
    this.reconcileGeneration++
    this.unregisterReconciler?.()
    this.unregisterReconciler = null
  }

  filter(mapped: ConfigOption[], sessionId?: string, options?: SessionOptions): ConfigOption[] {
    if (sessionId && options) this.noteSessionOptions(sessionId, options)
    if (sessionId && this.providerSessionIds.has(sessionId)) return mapped
    if (sessionId) {
      const tracked = this.liveSessions.get(sessionId)
      if (
        tracked?.needsTargetReconcile &&
        (tracked.getTarget?.()?.context().thread.session.config.length ?? 0) > 0
      ) {
        this.scheduleTargetReconcile(sessionId)
      }
    }
    this.recordRawModelOption(sessionId, mapped, true)
    const settings = this.activeSettings()
    if (!settings) return mapped
    this.rememberKnownCustomModels(settings)
    if (this.noPlanActive) {
      if (settings.customModels.length === 0) return mapped
      return reconcileDroidNoPlanSessionConfig(mapped, settings, {
        preserveUnmatchedValue: true,
        synthesizeMissing: false,
      }).config
    }
    const planFlag = this.getHooks().hasDroidPlan?.()
    if (planFlag === true) {
      return mergeDroidCustomModelsIntoConfig(mapped, settings, {
        preserveUnmatchedValue: true,
        previousCustomIds: this.knownCustomIds,
      })
    }
    return mapped
  }

  modelLevels(
    rawConfigOptions: unknown,
    sessionId?: string,
  ): { modelLevels?: Record<string, ConfigOption | null> } {
    if (sessionId && this.providerSessionIds.has(sessionId)) return {}
    const settings = this.activeSettings()
    const allowed =
      this.noPlanActive && settings && settings.customModels.length > 0
        ? new Set(settings.customModels.map((m) => m.id))
        : undefined
    let extracted = extractDroidFactoryModelLevels(rawConfigOptions, allowed)
    if (settings && settings.customModels.length > 0) {
      const built = buildDroidCustomModelsOptions(settings)
      if (built) {
        extracted = { ...built.modelLevels, ...(extracted ?? {}) }
      }
    }
    return extracted ? { modelLevels: extracted } : {}
  }

  levelsFor(
    active: boolean,
    rawConfigOptions: unknown,
    sessionId?: string,
  ): { modelLevels?: Record<string, ConfigOption | null> } {
    return active ? this.modelLevels(rawConfigOptions, sessionId) : {}
  }

  private async reconcileNoPlanLiveConfig(
    sessionId: string,
    config: ConfigOption[],
    settings: ParsedDroidSettings,
    hidden: SessionOptions['hidden'],
    setModel: DroidSetModelFn,
    readLatestLiveConfig?: () => ConfigOption[] | null,
  ): Promise<ConfigOption[] | null> {
    if (hidden === 'options' || hidden === 'limits') {
      return reconcileDroidNoPlanSessionConfig(config, settings, {
        synthesizeMissing: false,
      }).config
    }

    const {
      config: preserved,
      switchToModel,
      modelOptionId,
    } = reconcileDroidNoPlanSessionConfig(config, settings, {
      preserveUnmatchedValue: true,
      synthesizeMissing: false,
    })
    if (!switchToModel) return preserved

    const preSwitchModel = findSelectModelOption(config)?.value
    const hooks = this.getHooks()
    try {
      const updated = await setModel(modelOptionId, switchToModel, preserved)
      const latestLive = readLatestLiveConfig ? readLatestLiveConfig() : preserved
      if (!latestLive) return null
      const latestModel = findSelectModelOption(latestLive)?.value
      const merged =
        latestModel !== undefined && latestModel !== preSwitchModel && latestModel !== switchToModel
          ? latestLive
          : applyUpdatedModelAndReasoning(latestLive, updated)
      const afterSwitch = reconcileDroidNoPlanSessionConfig(merged, settings, {
        preserveUnmatchedValue: true,
        synthesizeMissing: false,
      })
      if (afterSwitch.switchToModel !== null) {
        hooks.log(
          'warn',
          `Droid session ${sessionId} did not accept custom model ${switchToModel}; keeping remote selection`,
        )
      }
      return afterSwitch.config
    } catch (error) {
      const detail = error instanceof Error ? error.message : String(error)
      hooks.log(
        'warn',
        `Droid session ${sessionId} could not switch default model to ${switchToModel}: ${detail}`,
      )
      const latestLive = readLatestLiveConfig ? readLatestLiveConfig() : preserved
      if (!latestLive) return null
      return reconcileDroidNoPlanSessionConfig(latestLive, settings, {
        preserveUnmatchedValue: true,
        synthesizeMissing: false,
      }).config
    }
  }

  reconcileOpenSessions(): Promise<void> {
    if (this.disposed) return Promise.resolve()
    this.reconcileGeneration++
    this.reconcileQueued = true
    this.reconcileRun ??= this.drainReconcileQueue().finally(() => {
      this.reconcileRun = null
    })
    return this.reconcileRun
  }

  private async drainReconcileQueue(): Promise<void> {
    while (this.reconcileQueued) {
      this.reconcileQueued = false
      const gen = this.reconcileGeneration
      await this.reconcileOpenSessionsPass(gen)
    }
  }

  private async reconcileOpenSessionsPass(gen: number): Promise<void> {
    const hooks = this.getHooks()
    const planFlag = hooks.hasDroidPlan?.()
    if (planFlag === undefined || planFlag === null) return
    const settings = hooks.droidSettings?.() ?? this.cachedSettings
    if (!settings) return
    this.cachedSettings = settings
    this.rememberKnownCustomModels(settings)

    for (const [sessionId, tracked] of [...this.liveSessions.entries()]) {
      if (this.reconcileGeneration !== gen) return
      if (this.providerSessionIds.has(sessionId) || this.liveSessions.get(sessionId) !== tracked) {
        continue
      }
      const target = tracked.getTarget?.()
      if (!target) {
        tracked.needsTargetReconcile = true
        tracked.targetReconcileAttempts = 0
        continue
      }
      const current = [...target.context().thread.session.config]
      if (current.length === 0) {
        if (!tracked.needsTargetReconcile) {
          tracked.needsTargetReconcile = true
          tracked.targetReconcileAttempts = 0
        }
        this.scheduleTargetReconcile(sessionId)
        continue
      }
      tracked.needsTargetReconcile = false
      tracked.targetReconcileAttempts = 0

      let next: ConfigOption[] | null
      if (planFlag === true) {
        tracked.deferredSwitchPending = false
        const restored = restoreRawOfficialChoices(
          current,
          this.rawModelOptions.get(sessionId),
          this.knownCustomIds,
        )
        next = mergeDroidCustomModelsIntoConfig(restored, settings, {
          preserveUnmatchedValue: true,
          previousCustomIds: this.knownCustomIds,
        })
      } else {
        if (settings.customModels.length === 0) {
          // Drop stale deleted custom choices from open no-plan sessions instead of leaving them selectable.
          tracked.deferredSwitchPending = false
          next = mergeDroidCustomModelsIntoConfig(current, settings, {
            preserveUnmatchedValue: true,
            previousCustomIds: this.knownCustomIds,
          })
        } else if (this.isSessionBusy(tracked, target)) {
          const preview = reconcileDroidNoPlanSessionConfig(current, settings, {
            preserveUnmatchedValue: true,
            synthesizeMissing: false,
          })
          if (preview.switchToModel !== null) tracked.deferredSwitchPending = true
          next = preview.config
        } else {
          tracked.deferredSwitchPending = false
          next = await this.reconcileNoPlanLiveConfig(
            sessionId,
            current,
            settings,
            tracked.hidden,
            tracked.setModel,
            () => {
              if (
                this.providerSessionIds.has(sessionId) ||
                this.liveSessions.get(sessionId) !== tracked ||
                tracked.getTarget?.() !== target
              ) {
                return null
              }
              return [...target.context().thread.session.config]
            },
          )
        }
      }

      if (!next) continue
      if (
        this.providerSessionIds.has(sessionId) ||
        this.liveSessions.get(sessionId) !== tracked ||
        tracked.getTarget?.() !== target
      ) {
        continue
      }
      if (this.reconcileGeneration !== gen) {
        // Sync only the confirmed remote model/thought_level value onto live config so the queued
        // latest-generation pass reconciles against the true remote model without flashing stale choices.
        const switchedModel = findSelectModelOption(next)
        const liveNow = target.context().thread.session.config
        const liveModel = findSelectModelOption(liveNow)
        if (switchedModel && liveModel && switchedModel.value !== liveModel.value) {
          const nextThought = next.find(isReasoningOption)
          let synced = liveNow.map((opt) =>
            opt === liveModel ? { ...liveModel, value: switchedModel.value } : opt,
          )
          if (nextThought) {
            synced = [...synced.filter((opt) => !isReasoningOption(opt)), nextThought]
          } else {
            synced = synced.filter((opt) => !isReasoningOption(opt))
          }
          target.apply({
            patches: [{ op: 'session.update', changes: { config: synced } }],
            effects: [],
          })
        }
        return
      }
      if (JSON.stringify(next) !== JSON.stringify(target.context().thread.session.config)) {
        target.apply({
          patches: [{ op: 'session.update', changes: { config: next } }],
          effects: [],
        })
      }
    }
  }

  async onSessionOpened(
    sessionId: string,
    config: ConfigOption[],
    options: SessionOptions,
    setModel: DroidSetModelFn,
    getTarget?: () => SessionTarget | undefined,
    isBusy?: () => boolean,
  ): Promise<ConfigOption[]> {
    if (this.disposed) return config
    this.noteSessionOptions(sessionId, options)
    if (options.providerLaunch) return config

    const openGen = this.reconcileGeneration
    this.recordRawModelOption(sessionId, config, false)
    this.ensureReconcilerRegistered()
    const tracked: TrackedDroidSession | null = !options.hidden
      ? { hidden: options.hidden, getTarget, isBusy, setModel }
      : null
    if (tracked) this.liveSessions.set(sessionId, tracked)

    const hooks = this.getHooks()
    const readToken = hooks.beginDroidSettingsRead?.()
    const locate = hooks.droidConfigOptions?.() ?? {
      env: hooks.env,
      home: hooks.home,
      platform: hooks.platform,
    }
    const read = await readDroidSettings(locate)
    if (this.disposed) return config
    const supersededByReconcile = this.reconcileGeneration !== openGen
    let settings: ParsedDroidSettings
    if (supersededByReconcile) {
      settings = hooks.droidSettings?.() ?? this.activeSettings() ?? read.settings
    } else {
      const candidate = read.error ? (this.activeSettings() ?? read.settings) : read.settings
      const accepted =
        hooks.noteDroidSettings?.(candidate, read.fingerprint, {
          ...(read.error ? { error: true } : {}),
          ...(readToken !== undefined ? { token: readToken } : {}),
        }) !== false
      if (accepted) {
        settings = candidate
        if (!read.error) this.cachedSettings = read.settings
      } else {
        settings = hooks.droidSettings?.() ?? this.activeSettings() ?? candidate
      }
    }
    this.rememberKnownCustomModels(settings)

    const markIfChangedDuringOpen = (res: ConfigOption[]): ConfigOption[] => {
      if (this.disposed) return res
      if (tracked && this.reconcileGeneration !== openGen) {
        tracked.needsTargetReconcile = true
        tracked.targetReconcileAttempts = 0
        if (tracked.getTarget?.()) this.onTargetRegistered(sessionId)
      }
      return res
    }

    const planFlag = hooks.hasDroidPlan?.()
    if (planFlag === undefined) return markIfChangedDuringOpen(config)

    if (
      planFlag === true ||
      (planFlag === null &&
        options.hidden === 'options' &&
        hasOfficialDroidChoices(config, settings, this.knownCustomIds))
    ) {
      return markIfChangedDuringOpen(
        mergeDroidCustomModelsIntoConfig(config, settings, {
          preserveUnmatchedValue: true,
          previousCustomIds: this.knownCustomIds,
        }),
      )
    }

    if (planFlag === null || settings.customModels.length === 0) {
      return markIfChangedDuringOpen(config)
    }

    return markIfChangedDuringOpen(
      (await this.reconcileNoPlanLiveConfig(
        sessionId,
        config,
        settings,
        options.hidden,
        setModel,
      )) ?? config,
    )
  }
}
