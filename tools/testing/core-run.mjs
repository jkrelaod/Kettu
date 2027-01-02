// Runs the tests of usage, file lists, the thread database, search, terminals and the connections of
// devices with kettu-core doing the work, from out/core-tests: `pnpm test:core`.

import { spawnSync } from 'node:child_process'
import path from 'node:path'
import process from 'node:process'

const result = spawnSync(
  process.execPath,
  [
    'node_modules/vitest/vitest.mjs',
    'run',
    'src/agent-host/usage',
    'src/agent-host/files.test.ts',
    'src/agent-host/files/',
    'src/agent-host/core/',
    'src/agent-host/search/core-search.test.ts',
    'src/agent-host/threads/',
    'src/agent-host/artifacts/',
    'src/agent-host/bots/records/',
    'src/agent-host/decision/',
    'src/agent-host/project-move/',
    'src/agent-host/sent-copies.test.ts',
    'src/agent-host/sessions.test.ts',
    'src/agent-host/sessions/',
    'src/main/core-terminal.test.ts',
    'src/daemon/core-terminals.test.ts',
    'src/remote-host/account-pairing.test.ts',
    'src/remote-host/client-disconnect.test.ts',
    'src/remote-host/client-main-port.test.ts',
    'src/remote-host/client-multi-relay.test.ts',
    'src/remote-host/client-reconnect.test.ts',
    'src/remote-host/client-relay-preference.test.ts',
    'src/remote-host/client-resume-expiry.test.ts',
    'src/remote-host/connection-relay-p0.test.ts',
    'src/remote-host/daemon-account-attach.test.ts',
    'src/remote-host/data-lane.test.ts',
    'src/remote-host/file-transfer.test.ts',
    'src/remote-host/inbox.test.ts',
    'src/remote-host/own-relay.test.ts',
    'src/remote-host/path-moves.test.ts',
    'src/remote-host/relay-recovery.test.ts',
    'src/remote-host/relay-regions.test.ts',
    'src/remote-host/response-stream.test.ts',
    'src/remote-host/server.test.ts',
    'src/remote-host/terminal-order.test.ts',
    'src/remote-host/user-forwards.test.ts',
    ...process.argv.slice(2),
  ],
  {
    stdio: 'inherit',
    env: { ...process.env, KETTU_TEST_CORE: path.resolve('out', 'core-tests') },
  },
)
process.exit(result.status ?? 1)
