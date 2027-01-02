// What tools/testing/core.mts puts in place of `HostInboxService` and `HostFileTransferService` in the
// tests written for them. Behind a `RemoteServer` of server-core.ts, the program answers their streams
// and asks these only for what a test gave them.

import type { PairedDevice } from '@shared/remote/device'
import type { InboxOffer, InboxRecentItem } from '@shared/remote/inbox'
import type { DataLaneRouter } from '../data-lane'
import {
  HostFileTransferService as OwnFileTransferService,
  type HostFileTransferServiceOptions,
} from '../file-transfer'
import { HostInboxService as OwnInboxService, type HostInboxServiceOptions } from '../inbox'

export * from '../file-transfer'
export * from '../inbox'

type Options = Partial<HostInboxServiceOptions & HostFileTransferServiceOptions>

/** One of the two, as the program works with it. */
export class ServiceInCore {
  /** Asks the program about it, once a server has it. */
  ask: (<T>(op: string) => T) | null = null
  private readonly questions = new Map<number, AbortController>()

  constructor(private readonly options: Options) {}

  /** What the program has to know of it from the start. */
  get facts(): object {
    return {
      asks: Boolean(this.options.requestConfirmation),
      measures: Boolean(this.options.checkDiskFreeBytes),
      patience: this.options.confirmTimeoutMs ?? 0,
    }
  }

  answer(what: string, message: Record<string, unknown>): unknown {
    const { options } = this
    switch (what) {
      case 'settings': {
        const { dir, requireConfirm, minFreeBytes } = (options.getConfig ??
          options.getInboxConfig)!()
        return {
          folder: dir ?? options.defaultInboxDir?.() ?? '',
          ask: requireConfirm,
          spare: minFreeBytes,
        }
      }
      case 'free':
        return options.checkDiskFreeBytes!(message.folder as string)
      case 'confirm': {
        const asking = new AbortController()
        this.questions.set(message.question as number, asking)
        return options.requestConfirmation!(
          message.offer as InboxOffer,
          message.device as PairedDevice,
          asking.signal,
        ).catch(() => false)
      }
    }
    throw new Error(`The program asks a service for ${what}`)
  }

  heard(what: string, message: Record<string, unknown>): void {
    if (what === 'over') return this.questions.get(message.question as number)?.abort()
    const item = message.item as InboxRecentItem
    this.options.onReceived?.({
      device: { id: item.deviceId, name: item.deviceName } as PairedDevice,
      offer: { transferId: item.transferId } as InboxOffer,
      savedName: item.filename,
      savedPath: item.savedPath,
      bytesWritten: item.sizeBytes,
    })
  }
}

const services = new WeakMap<DataLaneRouter, Map<string, ServiceInCore>>()

/** The services of a router that the program has too. */
export function servicesOf(router: DataLaneRouter | undefined): Map<string, ServiceInCore> {
  return (router && services.get(router)) ?? new Map<string, ServiceInCore>()
}

function note(router: DataLaneRouter, name: string, service: ServiceInCore): void {
  services.set(router, servicesOf(router).set(name, service))
}

export class HostInboxService extends OwnInboxService {
  private readonly core: ServiceInCore

  constructor(options: HostInboxServiceOptions) {
    super(options)
    this.core = new ServiceInCore(options)
  }

  override register(router: DataLaneRouter): () => void {
    note(router, 'inbox', this.core)
    return super.register(router)
  }

  override get activeCount(): number {
    return this.core.ask ? this.core.ask('inbox.active') : super.activeCount
  }

  override listRecent(): InboxRecentItem[] {
    return this.core.ask ? this.core.ask('inbox.recent') : super.listRecent()
  }
}

export class HostFileTransferService extends OwnFileTransferService {
  private readonly core: ServiceInCore

  constructor(options: HostFileTransferServiceOptions) {
    super(options)
    this.core = new ServiceInCore(options)
  }

  override register(router: DataLaneRouter): () => void {
    note(router, 'file-transfer', this.core)
    return super.register(router)
  }
}
