// What tools/testing/core.mts puts in place of `UserForwardsService` in the tests written for it.
// Behind a `RemoteServer` of server-core.ts, the program connects devices with the servers here, and
// asks this only for what a test gave it.

import type { ActiveUserForwardTunnel, DiscoveredLoopbackPort } from '@shared/remote/user-forwards'
import type { DataLaneRouter } from '../data-lane'
import {
  UserForwardsService as OwnUserForwardsService,
  type UserForwardsServiceOptions,
} from '../user-forwards'
import { note, ServiceInCore } from './services-core'

export * from '../user-forwards'

class ForwardsInCore extends ServiceInCore {
  constructor(private readonly options: UserForwardsServiceOptions) {
    super()
  }

  get facts(): object {
    const { probeListeningPorts, lookup, maxPerDevice, idleTimeoutMs } = this.options
    return {
      finds: Boolean(probeListeningPorts),
      looks: Boolean(lookup),
      most: maxPerDevice ?? 0,
      idle: idleTimeoutMs ?? 0,
    }
  }

  answer(what: string, message: Record<string, unknown>): unknown {
    const { options } = this
    switch (what) {
      case 'rules':
        return { on: options.allowUserForwards(), nearby: options.allowLanForwards?.() ?? false }
      case 'blocked':
        return options.isBlockedPort?.(message.port as number) ?? false
      case 'ports':
        return options.probeListeningPorts!()
      case 'addresses':
        return options.lookup!(message.name as string).then((found) =>
          found.map(({ address }) => address),
        )
    }
    throw new Error(`The program asks the service for ${what}`)
  }

  heard(_: string, message: Record<string, unknown>): void {
    this.options.onChanged?.(message.open as ActiveUserForwardTunnel[])
  }
}

export class UserForwardsService extends OwnUserForwardsService {
  private readonly core: ForwardsInCore

  constructor(options: UserForwardsServiceOptions) {
    super(options)
    this.core = new ForwardsInCore(options)
  }

  override register(router: DataLaneRouter): () => void {
    note(router, 'forward', this.core)
    return super.register(router)
  }

  override listActive(): ActiveUserForwardTunnel[] {
    return this.core.ask ? this.core.ask('forward.open') : super.listActive()
  }

  override activeCount(device?: string): number {
    if (!this.core.ask) return super.activeCount(device)
    return this.listActive().filter((open) => device === undefined || open.deviceId === device)
      .length
  }

  override closeDevice(device: string, reason = 'Device removed'): void {
    if (this.core.ask) this.core.ask('forward.dropDevice', { device, reason })
    else super.closeDevice(device, reason)
  }

  override closeAll(reason = 'User forwards service stopped'): void {
    if (this.core.ask) this.core.ask('forward.close', { reason })
    else super.closeAll(reason)
  }

  override dropActive(reason = 'Loopback port forwarding disabled'): void {
    if (this.core.ask) this.core.ask('forward.drop', { reason })
    else super.dropActive(reason)
  }

  override dropNonLoopback(reason = 'LAN port forwarding disabled'): void {
    if (this.core.ask) this.core.ask('forward.dropNearby', { reason })
    else super.dropNonLoopback(reason)
  }

  override listListeningPorts(): Promise<DiscoveredLoopbackPort[]> {
    return this.core.later ? this.core.later('forward.ports') : super.listListeningPorts()
  }
}
