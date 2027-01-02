// Droid-specific facade wired onto `UsageLimits` for `AgentManager` and `DROID_OPTIONS_FRESHNESS`.

import os from 'node:os'
import type { AgentAccount, AgentAuthMethod } from '@shared/agent-host'
import type { AgentId, ConfigOption } from '@shared/thread'
import type { Env } from '../find-command'
import type { VendorUsage } from '../vendor-usage/common'
import type { AgentRuntime } from './deps'
import {
  appendDroidFallbackAuthMethods,
  captureDroidLimitsRead,
  droidAccountForStatus,
  droidConfigOptions,
  droidConnectionHooks,
  droidKeyChangedSince,
  droidPlanFlag,
  hasCachedOfficialDroidModels,
  hasDroidFactoryEnvKey,
  hasDroidPlan,
  importDroidCustomModels,
  inspectDroidConfig,
  isDroidRuntimeKeyStale,
  noteDroidAuthenticated,
  noteDroidRuntimeAuthState,
  noteDroidRuntimeStarted,
  noteDroidUsageApplied,
  probeDroidRuntimeOptions,
  recordObservedDroidOptions,
  resetDroidCredentials,
  shouldIgnoreDroidRuntimeAccount,
  syncDroidLocalConfig,
  type DroidConfigSyncHost,
  type DroidLimitsReadGuard,
} from './droid-config-sync'
import type { Slot } from './slot'

export interface ApplyVendorUsageOptions {
  skipOptionsRefresh?: boolean
  dropLimits?: boolean
  droidRead?: DroidLimitsReadGuard
}

export function createDroidSyncHost<
  H extends Omit<DroidConfigSyncHost, 'signedOut' | 'computeRuntimeFingerprint'> & {
    stopped(): boolean
    isDisabled(id: AgentId): boolean
    scheduleOptionsRefresh(slot: Slot): void
    readOptions(id: AgentId): Promise<unknown>
  },
>(
  host: H,
  signedOut: DroidConfigSyncHost['signedOut'],
  computeRuntimeFingerprint?: DroidConfigSyncHost['computeRuntimeFingerprint'],
): H & DroidConfigSyncHost {
  return {
    ...host,
    signedOut,
    scheduleOptionsRefresh: (s: Slot) => {
      if (host.stopped() || host.isDisabled(s.id)) return
      if (s.runtime || s.starting) host.scheduleOptionsRefresh(s)
      else if (!s.optionsRun && !s.firstOptionsRun) void host.readOptions(s.id)
    },
    computeRuntimeFingerprint,
  }
}

export function droidStoredSignInContext(
  host: Pick<
    DroidConfigSyncHost,
    'deps' | 'openCodeEnv' | 'openCodeHome' | 'chosenFolder' | 'hooks'
  > & {
    deps: { env: { agentEnv(id: AgentId): Env }; homeDir?: string }
  },
  slot: Slot,
): {
  place: {
    env: Env
    home: string
    hasKnownPlan?: boolean
    chosenConfigDir?: string | null
  }
  droidRead: DroidLimitsReadGuard | undefined
  applyOptions: ApplyVendorUsageOptions | undefined
  keyChanged: () => boolean
} {
  const isDroid = slot.def.id === 'droid'
  const droidRead = captureDroidLimitsRead(host, slot)
  const env = isDroid ? host.openCodeEnv(slot) : host.deps.env.agentEnv(slot.id)
  const home = isDroid ? host.openCodeHome(env) : (host.deps.homeDir ?? os.homedir())
  const place = isDroid
    ? {
        env,
        home,
        hasKnownPlan: hasDroidPlan(slot) || hasCachedOfficialDroidModels(host, slot),
        chosenConfigDir: host.chosenFolder(slot),
      }
    : { env, home }
  return {
    place,
    droidRead,
    applyOptions: droidRead ? { droidRead } : undefined,
    keyChanged: () => droidKeyChangedSince(host, slot, droidRead),
  }
}

export function createDroidLimitsFacade<
  H extends Omit<DroidConfigSyncHost, 'signedOut' | 'computeRuntimeFingerprint'> & {
    stopped(): boolean
    isDisabled(id: AgentId): boolean
    scheduleOptionsRefresh(slot: Slot): void
    readOptions(id: AgentId): Promise<unknown>
    readInHiddenSession(
      slot: Slot,
      runtime: AgentRuntime,
      log: (message: string) => void,
      folder: string | undefined,
      options?: { externalConfigChanged?: boolean },
    ): Promise<ConfigOption[] | null>
  },
>(
  getHost: () => H,
  deps: {
    signedOut: DroidConfigSyncHost['signedOut']
    refreshLimits: (id: AgentId, options?: { force?: boolean }) => Promise<unknown>
  },
) {
  const syncHost = (compute?: DroidConfigSyncHost['computeRuntimeFingerprint']) =>
    createDroidSyncHost(getHost(), deps.signedOut, compute)
  const syncLocalConfig = (
    slot: Slot,
    options?: { stopIdleOnChange?: boolean; resetConfigDir?: boolean },
  ) => syncDroidLocalConfig(syncHost(), slot, options)

  return {
    hasPlan: (slot: Slot): boolean => hasDroidPlan(slot),
    hasFactoryKey: (slot: Slot): boolean => hasDroidFactoryEnvKey(getHost(), slot),
    isRuntimeKeyStale: (slot: Slot): boolean => isDroidRuntimeKeyStale(getHost(), slot),
    shouldIgnoreRuntimeAccount: (slot: Slot): boolean =>
      shouldIgnoreDroidRuntimeAccount(getHost(), slot),
    isStaleRuntime: (slot: Slot, runtime: AgentRuntime): boolean =>
      slot.def.id === 'droid' &&
      (slot.runtime !== runtime || isDroidRuntimeKeyStale(getHost(), slot)),
    noteRuntimeStarted: (slot: Slot, env: Env) => noteDroidRuntimeStarted(getHost(), slot, env),
    noteAuthenticated: (slot: Slot) => noteDroidAuthenticated(syncHost(), slot),
    accountForStatus: (account: AgentAccount | null) => droidAccountForStatus(account),
    appendFallbackAuthMethods: (slot: Slot, authMethods: AgentAuthMethod[], runnable: boolean) =>
      appendDroidFallbackAuthMethods(slot, authMethods, runnable),
    resetCredentials: (slot: Slot, options?: { logout?: boolean }) =>
      resetDroidCredentials(getHost(), slot, options),
    onLogout: (slot: Slot) => syncLocalConfig(slot),
    recordObservedOptions: (
      slot: Slot,
      compute?: DroidConfigSyncHost['computeRuntimeFingerprint'],
    ) => recordObservedDroidOptions(syncHost(compute), slot),
    planFlag: (slot: Slot): boolean | null => droidPlanFlag(getHost(), slot),
    configOptions: (slot: Slot) => droidConfigOptions(getHost(), slot),
    hooks: (slot: Slot) => droidConnectionHooks(getHost(), slot),
    onEnvChanged: async (slot: Slot): Promise<void> => {
      await syncLocalConfig(slot)
      if (hasDroidFactoryEnvKey(getHost(), slot))
        void deps.refreshLimits(slot.id, { force: true }).catch(() => {})
    },
    syncDetected: async (slots: Iterable<Slot>, has: (id: AgentId) => boolean): Promise<void> => {
      for (const slot of slots) {
        if (has(slot.id)) await syncLocalConfig(slot)
      }
    },
    noteAuthState: (slot: Slot, state: Parameters<typeof noteDroidRuntimeAuthState>[2]) =>
      noteDroidRuntimeAuthState(syncHost(), slot, state),
    inspectConfig: (slot: Slot, compute?: DroidConfigSyncHost['computeRuntimeFingerprint']) =>
      inspectDroidConfig(syncHost(compute), slot),
    importCustomModels: (slot: Slot, log: (message: string) => void) =>
      importDroidCustomModels(syncHost(), slot, log),
    syncLocalConfig,
    probeOptions: (
      slot: Slot,
      runtime: AgentRuntime,
      log: (message: string) => void,
      externalChanged: boolean,
      compute?: DroidConfigSyncHost['computeRuntimeFingerprint'],
      options?: { strict?: boolean },
    ) => probeDroidRuntimeOptions(syncHost(compute), slot, runtime, log, externalChanged, options),
    afterVendorUsage: (
      slot: Slot,
      usage: Pick<VendorUsage, 'authoritativeEmpty' | 'billingQueried'>,
      prevFlag: boolean | null,
      droidRead?: DroidLimitsReadGuard,
    ): void => {
      if (slot.def.id !== 'droid') return
      const hasUsage = slot.limits.size > 0 || slot.balances.length > 0
      void noteDroidUsageApplied(syncHost(), slot, usage, hasUsage, droidRead, prevFlag)
    },
  }
}
