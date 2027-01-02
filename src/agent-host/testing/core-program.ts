// The program `pnpm test:core` builds, for the tests it runs with it.

import { join } from 'node:path'
import { CoreProgram } from '../core/program'
import type { LogFn } from '../storage'

/** Where the programs are. Read at once, as the tests' own host leaves no such variable. */
export const CORE_FOLDER = process.env.KETTU_TEST_CORE ?? ''

/** A kettu-core of its own; undefined in the other runs of the tests. */
export function coreProgram(
  log: LogFn = (_level, message) => console.warn(message),
): CoreProgram | undefined {
  if (!CORE_FOLDER) return undefined
  const file = join(CORE_FOLDER, process.platform === 'win32' ? 'kettu-core.exe' : 'kettu-core')
  return new CoreProgram(file, log)
}
