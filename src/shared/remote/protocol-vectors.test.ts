// What the channel, the data lane, direct connections, pairing codes and a device's hello put on the
// wire, against vectors recorded from this implementation. Every other implementation is checked
// against the same files, so a change that breaks one of these would break connections between
// versions.

import { createHash } from 'node:crypto'
import { describe, expect, it } from 'vitest'
import { Channel, type ChannelMessage } from './channel'
import channelVectors from './channel-vectors.json'
import { describeInvalidDataLaneMessage, parseDataLaneMessage } from './data-lane'
import laneVectors from './data-lane-vectors.json'
import { normalizeDeviceName } from './device'
import helloVectors from './hello-vectors.json'
import { CipherState } from './noise'
import {
  diagnoseNatFromCandidates,
  normalizeStunUrl,
  P2pBackoff,
  parseP2p,
  selectStunServers,
  type P2pFailureReason,
} from './p2p'
import p2pVectors from './p2p-vectors.json'
import {
  decodePairing,
  encodePairing,
  normalizeShortPairingCode,
  pairingCode,
  type PairingPayload,
} from './pairing'
import pairingVectors from './pairing-vectors.json'
import { negotiate, parseHello, parsePromote } from './protocol'
import { StreamMux, type MuxStream } from './stream-mux'

const bytes = (hex: string): Uint8Array => new Uint8Array(Buffer.from(hex, 'hex'))
const hex = (value: Uint8Array): string => Buffer.from(value).toString('hex')

interface VectorMessage {
  text?: string
  stream?: number
  data?: string
  fill?: number
  length?: number
}

function messageOf({ text, stream, data, fill, length }: VectorMessage): ChannelMessage {
  if (text !== undefined) return { kind: 'json', value: JSON.parse(text) }
  const body = data === undefined ? new Uint8Array(length!).fill(fill!) : bytes(data)
  return { kind: 'bytes', stream: stream!, data: body }
}

describe('channel vectors', () => {
  const key = bytes(channelVectors.key)
  const ciphers = () => ({ send: new CipherState(key), receive: new CipherState(key) })

  async function read(frames: string[]): Promise<{ messages: ChannelMessage[]; ended: number }> {
    const messages: ChannelMessage[] = []
    let ended = 0
    const channel = new Channel(ciphers(), {
      write: () => {},
      message: (message) => messages.push(message),
      end: () => ended++,
    })
    const other = new CipherState(key)
    for (const frame of frames) await channel.receive(await other.encrypt(bytes(frame)))
    return { messages, ended }
  }

  it.each(channelVectors.sent)('writes $name', async ({ messages, frames, rekeyBytes }) => {
    const written: Uint8Array[] = []
    const channel = new Channel(
      ciphers(),
      { write: (frame) => written.push(frame), message: () => {}, end: () => {} },
      rekeyBytes ? { rekeyBytes } : {},
    )
    for (const message of messages) await channel.send(messageOf(message))
    expect(
      written.map((frame, i) =>
        typeof frames[i] === 'string'
          ? hex(frame)
          : { length: frame.length, sha256: createHash('sha256').update(frame).digest('hex') },
      ),
    ).toEqual(frames)
  })

  it.each(channelVectors.received)('reads $name', async ({ messages, frames }) => {
    expect(await read(frames)).toEqual({ messages: messages.map(messageOf), ended: 0 })
  })

  it.each(channelVectors.refused)('ends at $name', async ({ frames }) => {
    expect(await read(frames)).toEqual({ messages: [], ended: 1 })
  })
})

describe('data lane vectors', () => {
  it('reads what is valid and says why the rest is not', () => {
    for (const message of laneVectors.valid) expect(parseDataLaneMessage(message)).toEqual(message)
    for (const { message, info } of laneVectors.invalid) {
      expect(parseDataLaneMessage(message)).toBeNull()
      expect(describeInvalidDataLaneMessage(message)).toEqual(info)
    }
  })

  interface Step {
    in?: unknown
    inBytes?: { stream: number; length: number }
    do?: string
    target?: unknown
    stream?: number
    length?: number
    out: unknown[]
  }
  interface Transcript {
    name: string
    window?: number
    maxStreams?: number
    refuse?: boolean
    steps: Step[]
  }

  function act(mux: StreamMux, streams: Map<number, MuxStream>, step: Step): void {
    if (step.in !== undefined) return void mux.handleJson(step.in)
    if (step.inBytes) {
      return mux.handleBytes(step.inBytes.stream, new Uint8Array(step.inBytes.length))
    }
    if (step.do === 'open') {
      const opening = mux.openStream(step.target as Parameters<StreamMux['openStream']>[0])
      return void opening.then(
        (stream) => streams.set(stream.id, stream),
        () => {},
      )
    }
    const stream = streams.get(step.stream!)!
    if (step.do === 'write') void stream.write(new Uint8Array(step.length!)).catch(() => {})
    if (step.do === 'consume') stream.consume(step.length!)
    if (step.do === 'grant') stream.grantCredit(step.length!)
    if (step.do === 'end') void stream.end()
    if (step.do === 'cancel') void stream.cancel()
  }

  it.each(laneVectors.transcripts as Transcript[])('$name', async (run) => {
    const sent: unknown[] = []
    const streams = new Map<number, MuxStream>()
    const mux = new StreamMux({
      role: 'responder',
      transport: {
        sendJson: async (message) => void sent.push(message),
        sendBytes: async (stream, data) => void sent.push({ stream, length: data.length }),
      },
      onIncoming: (request) => {
        if (run.refuse) return
        const stream = request.accept()
        stream.onData(() => {})
        streams.set(stream.id, stream)
      },
      ...(run.window ? { defaultWindowBytes: run.window } : {}),
      ...(run.maxStreams ? { maxStreams: run.maxStreams } : {}),
    })
    for (const step of run.steps) {
      act(mux, streams, step)
      await new Promise((resolve) => setImmediate(resolve))
      expect(sent.splice(0)).toEqual(step.out)
    }
  })
})

describe('direct connection vectors', () => {
  it('reads the signalling messages and refuses the rest', () => {
    for (const message of p2pVectors.valid) expect(parseP2p(message)).toEqual(message)
    for (const message of p2pVectors.invalid) expect(parseP2p(message)).toBeNull()
    const { message, read } = p2pVectors.unknownReason
    expect(parseP2p(message)).toEqual(read)
  })

  it('uses STUN servers alone, of different hosts', () => {
    for (const { entry, url } of p2pVectors.stun) expect(normalizeStunUrl(entry)).toBe(url)
    for (const { servers, selected } of p2pVectors.select) {
      expect(selectStunServers(servers)).toEqual(selected)
    }
  })

  it('says why an attempt failed and when to try again', () => {
    for (const { candidates, stun, reason } of p2pVectors.diagnoses) {
      expect(diagnoseNatFromCandidates(candidates, stun, 'timeout')).toBe(reason)
    }
    for (const { reasons, waits } of p2pVectors.backoff) {
      const backoff = new P2pBackoff(undefined, undefined, () => 0)
      const fail = (reason: string | null) =>
        backoff.recordFailure((reason ?? undefined) as P2pFailureReason | undefined)
      expect(reasons.map(fail)).toEqual(waits)
    }
  })
})

describe('pairing code vectors', () => {
  const hostKey = bytes(pairingVectors.hostKey)
  const secret = bytes(pairingVectors.secret)

  it.each(pairingVectors.codes)('carries $name', ({ payload, code, read }) => {
    const given = { version: 1, hostKey, secret, ...payload } as PairingPayload
    expect(encodePairing(given)).toBe(code)
    expect(decodePairing(code)).toEqual({ ...read, hostKey, secret })
  })

  it('refuses a broken code', () => {
    const taken = pairingVectors.invalid.filter(({ code }) => decodePairing(code) !== null)
    expect(taken).toEqual([])
  })

  it('works out the digits both screens show, and reads a short code as typed', async () => {
    for (const { hash, code } of pairingVectors.verification) {
      expect(await pairingCode(bytes(hash))).toBe(code)
    }
    for (const { typed, code } of pairingVectors.short) {
      expect(normalizeShortPairingCode(typed)).toBe(code)
    }
  })
})

describe('hello vectors', () => {
  it.each(helloVectors.hellos)('reads $name', ({ hello, read, agreed }) => {
    const parsed = parseHello(hello)
    expect(parsed).toEqual(read)
    if (parsed) expect(negotiate(parsed.protocol)).toBe(agreed)
  })

  it('keeps the names devices suggest, and counts what they received', () => {
    for (const { typed, name } of helloVectors.names) expect(normalizeDeviceName(typed)).toBe(name)
    for (const { message, received } of helloVectors.promotes) {
      expect(parsePromote(message)).toBe(received)
    }
  })
})
