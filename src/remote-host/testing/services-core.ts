// The services that a test gives the program of server-core.ts: which ones a router has, and how the
// program asks for what the test decides.

import type { DataLaneRouter } from '../data-lane'

/** A service as the program works with it. */
export abstract class ServiceInCore {
  /** Asks the program about it, once a server has it. */
  ask: (<T>(op: string, fields?: object) => T) | null = null
  /** The same for what takes an answer of the test that is not there at once. */
  later: (<T>(op: string, fields?: object) => Promise<T>) | null = null

  /** What the program has to know of it from the start. */
  abstract readonly facts: object

  /** What the program asks the test. */
  abstract answer(what: string, message: Record<string, unknown>): unknown

  /** What the program tells it. */
  abstract heard(what: string, message: Record<string, unknown>): void
}

const services = new WeakMap<DataLaneRouter, Map<string, ServiceInCore>>()

/** The services of a router that the program has too. */
export function servicesOf(router: DataLaneRouter | undefined): Map<string, ServiceInCore> {
  return (router && services.get(router)) ?? new Map<string, ServiceInCore>()
}

export function note(router: DataLaneRouter, name: string, service: ServiceInCore): void {
  services.set(router, servicesOf(router).set(name, service))
}
