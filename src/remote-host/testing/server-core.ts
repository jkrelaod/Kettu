// What tools/testing/core.mts puts in place of `RemoteServer` in the tests written for it, so that
// they run against the server of kettu-core (native/core). The stores a test gives it are the
// program's from then on. They call both as objects that answer at once, so this waits for the
// program: it writes and reads two named pipes without giving way.

import { execFileSync, spawn } from 'node:child_process'
import { KeyObject } from 'node:crypto'
import { constants, mkdtempSync, openSync, readSync, rmSync, writeSync } from 'node:fs'
import type { Socket } from 'node:net'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { Duplex } from 'node:stream'
import { DEVICE_METHODS } from '@shared/device-host'
import { rawTexts, t } from '@shared/hosts-text'
import { READS } from '@shared/log/requests'
import type { PortChannel } from '@shared/port-channel'
import type { PortDevice, PairedDevice } from '@shared/remote/device'
import { HOST_ADMIN_METHODS, type HostAdminEvent } from '@shared/remote/host-admin'
import type { KeyPair } from '@shared/remote/noise'
import type { PairingState } from '@shared/remote/pairing'
import type { DirectAddress } from '@shared/remote/protocol'
import type { HostRelay } from '@shared/remote/relay'
import { parseNotificationsUpdate } from '@shared/remote/push'
import type { Transport } from '@shared/remote/transport'
import { REMOTE_DESKTOP_LOCAL_METHODS, REMOTE_DESKTOP_METHODS } from '@shared/remote-desktop'
import { socketPort } from '@shared/socket-port'
import { CORE_FOLDER } from '../../agent-host/testing/core-program'
import {
  RemoteServer as OwnRemoteServer,
  type AcceptInfo,
  type AcceptVia,
  type RemoteServerOptions,
} from '../server'
import { servicesOf, type ServiceInCore } from './services-core'

export * from '../server'

type Fields = Record<string, unknown>
type Message = Fields & { service: string; type: string }

// The tests' own clock may stand still, but the program's does not.
const every = setInterval

const servers = new Map<string, RemoteServer>()
const chunk = Buffer.alloc(1 << 16)
const replies = new Map<number, unknown>()
const waiting = new Map<number, (value: unknown) => void>()
const pause = new Int32Array(new SharedArrayBuffer(4))
let input = 0
let output = 0
let ready = false
let rest = Buffer.alloc(0)
let calls = 0
let named = 0
let ends = 0

function connect(): void {
  const folder = mkdtempSync(join(tmpdir(), 'kettu-remotetest-'))
  const [there, back] = [join(folder, 'in'), join(folder, 'out')]
  execFileSync('mkfifo', [there, back])
  const program = join(CORE_FOLDER, 'remotetest')
  // It ends with the tests, whose end of the pipe closes.
  spawn('/bin/sh', ['-c', 'exec "$0" < "$1" > "$2"', program, there, back], {
    stdio: ['ignore', 'ignore', 'inherit'],
  }).unref()
  input = openSync(there, 'w')
  output = openSync(back, constants.O_RDONLY | constants.O_NONBLOCK)
  while (!ready) {
    const first = read()
    ready = first.some((message) => message.type === 'ready')
    if (!ready) Atomics.wait(pause, 0, 0, 1)
  }
  rmSync(folder, { recursive: true, force: true })
  every(pump, 1).unref()
}

/** Bytes as base64. A Buffer has made something else of itself by the time it is the value. */
function base64(this: Fields, key: string, value: unknown): unknown {
  const own = this[key]
  return own instanceof Uint8Array ? Buffer.from(own).toString('base64') : value
}

function send(message: Fields): void {
  const line = Buffer.from(`${JSON.stringify(message, base64)}\n`)
  for (let at = 0; at < line.length;) at += writeSync(input, line, at)
}

/** What the program said since, without waiting for more. */
function read(): Message[] {
  const parts = [rest]
  for (;;) {
    let size = 0
    try {
      size = readSync(output, chunk)
      if (size === 0 && ready) throw new Error('The program has ended')
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== 'EAGAIN') throw error
    }
    if (size === 0) break
    parts.push(Buffer.from(chunk.subarray(0, size)))
  }
  const all = Buffer.concat(parts)
  const end = all.lastIndexOf(10)
  rest = all.subarray(end + 1)
  if (end < 0) return []
  return all
    .subarray(0, end)
    .toString()
    .split('\n')
    .map((line) => JSON.parse(line) as Message)
}

const unheard: Message[] = []

function pump(): void {
  unheard.push(...read())
  for (let message = unheard.shift(); message; message = unheard.shift()) {
    if (message.type !== 'reply') {
      servers.get(message.service)?.heard(message)
      continue
    }
    const id = message.id as number
    const settle = waiting.get(id)
    waiting.delete(id)
    if (settle) settle(message.value)
    else replies.set(id, message.value)
  }
}

/** The binary messages and values of Node.js's own JSON come as base64. */
const bytes = (value: unknown): Uint8Array => new Uint8Array(Buffer.from(value as string, 'base64'))

const without = (fields: Fields): Fields =>
  Object.fromEntries(Object.entries(fields).filter(([, value]) => value !== undefined))

/** The raw key of a pair, also of one that WebCrypto does not export. */
function rawKey(pair: KeyPair): Uint8Array {
  const { d } = KeyObject.from(pair.privateKey as Parameters<typeof KeyObject.from>[0]).export({
    format: 'jwk',
  })
  return new Uint8Array(Buffer.from(d!, 'base64url'))
}

/** An end the program writes to and reads from. */
interface End {
  data(data: Uint8Array): void
  closed(): void
}

export class RemoteServer extends OwnRemoteServer {
  private readonly name = `server:${++named}`
  private readonly ends = new Map<number, End>()
  private readonly services: Map<string, ServiceInCore>
  private known: [account: string, relay: string]

  constructor(options: RemoteServerOptions) {
    super(options)
    if (input === 0) connect()
    servers.set(this.name, this)
    this.services = servicesOf(options.dataLaneRouter)
    for (const service of this.services.values()) {
      service.ask = (op, fields) => this.ask(op, { ...fields })
      service.later = (op, fields) => this.later(op, { ...fields })
    }
    const stored = options.devices as unknown as { removedByKey: Map<string, object> }
    const texts = (locale: 'en'): Record<string, string> =>
      Object.fromEntries(
        (['remote', 'terminal', 'devices', 'remoteDesktop'] as const).flatMap((group) =>
          Object.entries(rawTexts(locale, group)).map(([key, text]) => [`${group}.${key}`, text]),
        ),
      )
    this.ask('open', {
      folder: dirname(options.uploads),
      key: rawKey(options.staticKey),
      stored: {
        version: 1,
        devices: options.devices.list().map((device) => {
          const push = options.devices.push(device.id)
          return { ...device, ...(push ? { push } : {}) }
        }),
        removed: [...stored.removedByKey.values()],
      },
      said: texts('en'),
      english: texts('en'),
      methods: {
        Admin: HOST_ADMIN_METHODS,
        Phones: DEVICE_METHODS,
        Desktop: REMOTE_DESKTOP_METHODS,
        DesktopHere: REMOTE_DESKTOP_LOCAL_METHODS,
        Reads: [...READS],
      },
      times: {
        hello: options.helloTimeoutMs,
        hold: options.disconnectHoldMs === 0 ? 1 : options.disconnectHoldMs,
        away: options.resumeMs,
        awayBehind: options.backgroundResumeMs,
        quiet: options.keepalive?.quietMs,
        silent: options.keepalive?.answerMs,
        laneIdle: options.dataLaneIdleMs,
      },
      has: {
        admin: Boolean(options.admin),
        notifications: Boolean(options.notifications?.()),
        regions: Boolean(options.regions),
      },
      services: Object.fromEntries(
        [...this.services].map(([name, service]) => [name, service.facts]),
      ),
      asks: options.discovery?.on ?? false,
      host: options.host,
      addresses: [],
      terminal: options.terminal ?? true,
      ...this.facts(),
    })
    this.known = this.own()
    this.adopt()
  }

  private facts(): Fields {
    const { options } = this
    return {
      relay: options.relay?.() ?? undefined,
      relayId: options.relayId?.() ?? '',
      account: options.account?.() ?? '',
      clientId: options.clientId?.() ?? '',
      reverseHosts: options.reverseHosts?.() ?? false,
      daemon: options.daemon?.() ?? undefined,
    }
  }

  /** Asks the program something and waits for its answer. */
  private ask<T>(op: string, fields: Fields = {}): T {
    const id = ++calls
    send({ service: this.name, id, op, ...without(fields) })
    for (pump(); !replies.has(id); pump()) Atomics.wait(pause, 0, 0, 0.1)
    const value = replies.get(id)
    replies.delete(id)
    return value as T
  }

  /** The same for what takes the tests' own answers meanwhile. */
  private later<T>(op: string, fields: Fields = {}): Promise<T> {
    const id = ++calls
    return new Promise((resolve) => {
      waiting.set(id, resolve as (value: unknown) => void)
      send({ service: this.name, id, op, ...without(fields) })
    })
  }

  private tell(op: string, fields: Fields): void {
    send({ service: this.name, op, ...without(fields) })
  }

  /** What the program says of itself, in order. */
  heard(message: Message): void {
    const { options } = this
    switch (message.type) {
      case 'log':
        return options.log(message.level as 'info', message.text as string)
      case 'changed':
        return options.changed()
      case 'joined':
        return options.joined?.(message.device as PairedDevice, message.via as 'code')
      case 'pairing':
        return (
          options.pairing as unknown as {
            options: { send(codeId: number, state: PairingState): void }
          }
        ).options.send(message.opener as number, message.state as PairingState)
      case 'progress':
        return (
          options.discovery as unknown as { options: { send(event: unknown): void } }
        ).options.send(message.event)
      case 'notifications.changed':
        return options.notifications?.()?.deviceChanged()
      case 'service':
        return this.services.get(message.of as string)!.heard(message.what as string, message)
      case 'data':
        return this.ends.get(message.end as number)?.data(bytes(message.data))
      case 'closed':
        this.ends.get(message.end as number)?.closed()
        this.ends.delete(message.end as number)
        return
      case 'ask': {
        const told = (value: unknown): void =>
          this.tell('told', { ask: message.ask, value: value ?? null })
        const answer = this.answer(message)
        if (answer instanceof Promise) void answer.then(told)
        else told(answer)
      }
    }
  }

  private answer(message: Message): unknown {
    const { options } = this
    const { regions } = options
    const device = message.device as string
    if (typeof message.of === 'string') {
      return this.services.get(message.of)!.answer(message.what as string, message)
    }
    switch (message.what) {
      case 'payload': {
        const pairing = options.pairing as unknown as {
          options: { addresses(): DirectAddress[]; relay?(): HostRelay | null }
        }
        return without({
          addresses: pairing.options.addresses(),
          relay: pairing.options.relay?.() ?? undefined,
        })
      }
      case 'port':
        return this.port(message)
      case 'admin':
        return options.admin!(device, message.method as 'settings.get', message.params).catch(
          (error: Error) => {
            options.log(
              'warn',
              `Device ${device}'s ${String(message.method)} failed before answering: ${error.message}`,
            )
            return { error: { code: 'internal', message: t('remote.hostCouldNotAnswer') } }
          },
        )
      case 'notifications.get':
        return options.notifications!()!.state(device)
      case 'notifications.set':
        return this.setNotifications(device, message.params)
      case 'notifications.forget':
        return options.notifications?.()?.forget(device)
      case 'regions.offered':
        return regions!.offered()
      case 'regions.list': {
        const said = regions!.message()
        return said
          ? {
              message: said,
              what: `${said.list.payload} ${said.regions.map((region) => region.id).join()}`,
              times: said.regions.map((region) => region.rtt).join(),
            }
          : {}
      }
      case 'regions.own': {
        const said = regions!.ownMessage?.()
        if (!said) return {}
        const { own, owns = [], groups, policy } = said
        const plain = (relay: object): object => ({ ...relay, rtt: undefined })
        const has = own || owns.length > 0 || groups !== undefined || policy !== undefined
        return {
          message: said,
          what: has
            ? JSON.stringify([own ? plain(own) : null, owns.map(plain), groups, policy])
            : '',
          times: [own, ...owns].map((relay) => relay?.rtt).join(),
        }
      }
      case 'regions.prefers':
        return regions!.preferred(device, message.message)
      case 'regions.seen':
        return regions!.seen(device)
    }
    throw new Error(`The program asks for ${String(message.what)}`)
  }

  private async setNotifications(device: string, params: unknown): Promise<unknown> {
    const invalid = (message: string): unknown => ({ error: { code: 'invalid_params', message } })
    const update = parseNotificationsUpdate(params)
    if (!update) return invalid('The target or the choices are not ones')
    const state = await this.options.notifications!()!.update(device, update)
    if (state === 'invalid') return invalid('The subscription keys are not ones')
    return state
      ? { result: state }
      : { error: { code: 'not_found', message: 'This device is not paired' } }
  }

  /** Opens a port for the program, whose bytes pass as those of a local socket do. */
  private async port(message: Message): Promise<boolean> {
    const { options } = this
    const device = message.device as PortDevice
    const open = {
      agent: () => options.openAgentPort(device),
      terminals: () => options.openTerminalPort?.(device),
      phones: () => options.openDevicePort?.(device),
      desktop: () => options.openRemoteDesktopPort?.(device, message.via as 'direct'),
    }[message.host as 'agent']
    const there: PortChannel | null = (await open()) ?? null
    if (!there) return false
    const end = message.end as number
    const socket = new Duplex({
      read: () => {},
      write: (data: Uint8Array, _, done) => {
        this.tell('data', { end, data })
        done()
      },
      // The program reads the end of the port and closes it too, as with a local socket.
      final: (done) => {
        this.tell('closed', { end })
        done()
      },
      destroy: (_, done) => {
        this.tell('closed', { end })
        done(null)
      },
    })
    this.ends.set(end, {
      data: (data) => void socket.push(data),
      closed: () => void socket.destroy(),
    })
    const here = socketPort(socket as Socket)
    here.onMessage((value) => there.send(value))
    here.onClose(() => there.close())
    there.onMessage((value) => here.send(value))
    there.onClose(() => here.close())
    return true
  }

  override accept(transport: Transport, via: AcceptVia = 'direct', info: AcceptInfo = {}): void {
    const end = -++ends
    this.ends.set(end, {
      data: (data) => {
        transport.send(data)
        const taken = (): void => this.tell('taken', { end })
        if (transport.buffered() > 0) void transport.drained().then(taken)
        else taken()
      },
      closed: () => transport.close(),
    })
    this.look()
    this.ask('accept', { end, via, ...info })
    transport.onMessage((data) => this.tell('data', { end, data }))
    transport.onClose(() => this.tell('closed', { end }))
  }

  private own(): [account: string, relay: string] {
    const { relay, clientId } = this.options
    return [
      JSON.stringify({ text: this.account ?? '', clientId: clientId?.() ?? '' }),
      JSON.stringify({ relay: relay?.() ?? null }),
    ]
  }

  /** Tells the program of an account or a relay that the test changed on its own. */
  private look(): void {
    const [[account, relay], before] = [this.own(), this.known]
    this.known = [account, relay]
    if (account !== before[0]) this.ask('account', JSON.parse(account) as Fields)
    if (relay !== before[1]) void this.later('relayMoved', JSON.parse(relay) as Fields)
  }

  /** The program has the agent host look up the file by its path, as a browser asks for it. */
  override async frameFile(
    token: string,
    version: number | null,
    file: string,
  ): Promise<{ file: string; size: number; strict: boolean } | null> {
    const at = `/${version === null ? '' : `_kettu/v/${version}/`}${file}`
    type Found = { file: string; text: string; strict: boolean }
    const found = await this.later<Found | null>('frameFile', { token, path: at })
    return found && { file: found.file, size: found.text.length, strict: found.strict }
  }

  override accountChanged(): void {
    this.look()
  }

  override dataLaneCount(device?: string): number {
    return this.ask('lanes', { device })
  }

  override get refused(): number {
    return this.ask('refused')
  }

  override setAddresses(addresses: DirectAddress[]): void {
    super.setAddresses(addresses)
    this.ask('addresses', { addresses: this.addresses })
  }

  override setTerminal(allowed: boolean): void {
    super.setTerminal(allowed)
    this.ask('terminal', { on: allowed })
  }

  override setHostName(name: string): void {
    super.setHostName(name)
    this.ask('hostName', { name })
  }

  override showing(device: string, text: string): boolean {
    return this.ask('showing', { device, text })
  }

  override foreground(device: string): boolean {
    return this.ask('foreground', { device })
  }

  override focusedSessions(device: string): readonly string[] {
    return this.ask('focused', { device })
  }

  override withdrawn(device: string, value: object): void {
    this.ask('say', { device, value })
  }

  override sessionReports(): ReturnType<OwnRemoteServer['sessionReports']> {
    return this.ask('reports')
  }

  override probeSessions(): void {
    this.ask('probe')
  }

  override online(): string[] {
    return this.ask('online')
  }

  override addDevice(added: object, via = 'code'): Promise<PairedDevice | null> {
    return this.later('addDevice', { added, via })
  }

  override disconnectDevice(device: string): Promise<boolean> {
    return this.later('disconnectDevice', { device })
  }

  override removeDevice(device: string, by?: string): Promise<boolean> {
    return this.later('removeDevice', { device, by })
  }

  override renameDevice(device: string, name: unknown, by: string): Promise<PairedDevice | null> {
    return this.later('renameDevice', { device, name, by })
  }

  override adminEvent(value: HostAdminEvent, device: string | null, except?: string): void {
    this.ask('event', { value, device: device ?? undefined, except })
  }

  override flushAdminEvents(): Promise<void> {
    return this.later('flush')
  }

  override relayMoved(relay: HostRelay | null): Promise<void> {
    return this.later('relayMoved', { relay })
  }

  override regionsChanged(): void {
    this.ask('regionsChanged')
  }

  override ownRelayChanged(): void {
    this.ask('regionsChanged')
  }

  override startSweeping(): void {
    this.ask('watch')
  }

  override reset(): Promise<void> {
    return this.later('reset')
  }

  override stop(reason: 'remote_off' | 'stopping'): Promise<void> {
    return this.later('stop', { reason })
  }

  /** Has the stores of the test ask the program from now on. */
  private adopt(): void {
    const { devices, activity, pairing, discovery } = this.options
    Object.assign(devices, {
      list: () => this.ask('devices.list'),
      get: (id: string) =>
        this.ask<PairedDevice[]>('devices.list').find((device) => device.id === id) ?? null,
      withKey: (key: Uint8Array) => this.ask('devices.withKey', { key }),
      removedWithKey: (key: Uint8Array) => this.ask('devices.wasRemoved', { key }) || null,
      add: async (added: object) => this.ask('devices.add', { added }),
      remove: async (device: string) => this.ask('devices.remove', { device }),
      rename: async (device: string, name: string) => this.ask('devices.rename', { device, name }),
      push: (device: string) => this.ask('devices.push', { device }),
      setPush: async (device: string, value: unknown) =>
        this.ask('devices.setPush', { device, value }),
    })
    Object.assign(activity, {
      list: (device: string) => this.ask('activity.list', { device }),
    })
    Object.assign(pairing, {
      open: (number: number) => this.ask('codes.open', { number }),
      close: (number: number) => this.ask('codes.close', { number }),
      stop: () => this.ask('codes.stop'),
      current: () => {
        const secret = this.ask('codes.current')
        return secret ? { secret: bytes(secret) } : null
      },
      answer: (number: number, { add, name, attempt }: Fields) =>
        this.ask('codes.answer', { number, on: add, name, attempt }),
    })
    if (!discovery) return
    const enable = discovery.setEnabled.bind(discovery)
    Object.assign(discovery, {
      setEnabled: (on: boolean) => {
        // For its own `on`.
        enable(on)
        this.ask('asks.on', { on })
      },
      pending: () => this.ask('asks.pending'),
      answer: (number: number, on: boolean, name: string, by: object | null = null) =>
        this.ask('asks.answer', { number, on, name, approver: by ?? undefined }),
      stop: () => this.ask('asks.stop'),
    })
  }
}
