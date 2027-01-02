# kettu-core

A small Go program that does background work of Kettu's hosts in a process of its own. For now it reads the agents' usage logs and keeps the usage database, in place of the usage worker in `src/agent-host/usage`, it lists the files of projects and watches their folders, in place of `FilesService.list` and `FilesWatches` in `src/agent-host`, it keeps the conversations and all else in `threads.db`, in place of the thread worker in `src/agent-host/threads`, and it keeps the index that conversations are searched in, in place of `src/agent-host/search`. A second one of its processes runs the terminals, in place of `src/terminal-host`. It ships with the app and the daemon, switched off: only `KETTU_CORE=1` in their environment turns it on. `pnpm dev` builds it where Go is installed and uses it, and `KETTU_CORE=0` turns it off there.

```sh
pnpm build:core            # out/helpers/kettu-core; needs Go
pnpm dev                   # an app that uses it
KETTU_CORE=0 pnpm dev      # one that does not, as users have it
pnpm test:core             # the tests of these parts, run against it
```

## How it fits in

The host starts it with the first service it needs (`src/agent-host/core/program.ts`) and talks to it over its standard streams, one JSON object per line, each with the service it belongs to: `usage` takes the messages of the usage worker (`src/agent-host/usage/protocol.ts`), `files` those in `src/agent-host/files/core-files.ts`, `threads:<n>`, one for each connection, those of the thread worker (`src/agent-host/threads/protocol.ts`), `search` those in `src/agent-host/search/core-search.ts`. A service begins with `open` and ends with `end`; the program ends when its input does. When it does not start or stops on its own, the host does all of its work until it starts again.

What the program tells the host goes through `pipe.Stdout`. A pipe of Windows at times takes nothing without reporting a failure, and an answer lost that way would leave the host waiting for ever.

| Folder                    | What it holds                                                             |
| ------------------------- | ------------------------------------------------------------------------- |
| `internal/pipe`           | The messages                                                              |
| `internal/js`             | JSON, text and dates by JavaScript's rules, which the logs are written by |
| `internal/disk`           | Files that are written whole or not at all                                |
| `internal/sqlite`         | One connection to a database, with its statements kept ready              |
| `internal/files`          | The lists of projects' files, and when they change                        |
| `internal/files/watch`    | Changes in a folder, as each system tells them                            |
| `internal/search`         | The index of conversations, and what it takes to keep it current          |
| `internal/threads`        | Reads conversations, and the text of each entry that a search finds       |
| `internal/store`          | The thread database: conversations, artifacts, runs of Routines and tasks |
| `internal/store/serve`    | Requests to it                                                            |
| `internal/fold`           | Text without case and accents, as `src/shared/search-fold.ts` makes it    |
| `internal/priority`       | Lets a thread's work give way to everything else                          |
| `internal/usage/logs`     | What all readers share: rows, cursors, lines of a growing log, prices     |
| `internal/usage/readers`  | One package per agent                                                     |
| `internal/usage/store`    | The usage database                                                        |
| `internal/usage/service`  | Requests and scans                                                        |
| `internal/readtest`       | Runs a single reader for `pnpm test:core`                                 |
| `internal/storetest`      | Keeps thread databases for `pnpm test:core`                               |
| `internal/remotetest`     | Serves the connections of devices for `pnpm test:core`                    |
| `internal/terminal`       | The terminals: their shells, output, titles, what agents do in them       |
| `internal/terminal/pty`   | Pseudo-terminals and the process table of each system                     |
| `internal/terminal/serve` | The way to the desktop app and to the daemon                              |
| `internal/remote`         | What a remote connection says, in layers; see below                       |

## Changing a log reader

Every reader exists twice until the TypeScript ones go: in `src/agent-host/usage/readers` and here. Change both, and add the test to the TypeScript one; `pnpm test:core` and CI run it against this program too. The keys of the rows, the ids and states of the cursors and the database are shared, since either version goes on where the other stopped.

## Changing the file lists

They exist twice as well, in `src/agent-host/files.ts` and in `internal/files`, and have to be the same to the last byte, since a client that holds a list is only told that it still has the right one. The program keeps what it read of each folder and what Git said of each name, and makes every list from that:

- A folder is read again when the watcher told of a change in it. macOS tells some changes late, so there the folders' times are compared as well before each list.
- Only Git decides what its rules ignore: a name is asked about once, and again when a `.gitignore` above it, the repository's settings or the user's changed.
- Nothing is kept where changes are not told, as on network drives.

Add a test for a list to `src/agent-host/files.test.ts`, and one for what has to be noticed between two lists to `src/agent-host/files/core-files.test.ts`.

## Changing the thread database

`src/agent-host/threads/db.ts` and `internal/store` read and write the same `threads.db` and the same files beside it, and either goes on where the other stopped, so a change of what is stored goes into both.

- The tables stay in TypeScript: the app sends the steps of `schema.ts` when it opens a database, and the program runs those that are missing.
- What makes a stored entry, session, artifact, run or task valid stays in TypeScript too. The program hands it over as it is stored, and `CoreReplies` in `core-worker.ts` checks it with `core-records.ts`.
- An entry goes through the program as the bytes it was sent in or stored in, as `js.Value`. Make one only from text that was parsed: long ones are written to the host without a second look.
- Answers above 1 MB are sent in parts, so that no other service waits for them.
- A connection that the program cannot open is opened by a thread worker in its place.

Add a test to `src/agent-host/threads`. `pnpm test:core` runs those of `ThreadDb` with a stand-in that waits for the program (`src/agent-host/testing/threads-core.ts`); a method the program takes over is listed there.

## Changing the search

What a search finds is decided twice, in `src/agent-host/search` with `src/shared/search-fold.ts` and here, and has to be the same. The index is not: this program keeps one of its own, `search-core.db`, and has no index of words.

- The folded text lies in blocks of 64 KB. What the user and the agents wrote is stored as it is, and a search reads all of it, which takes a few milliseconds. Tool calls and thoughts are most of the text, are found in their own conversation only, and are compressed.
- The host alone writes `threads.db`. It tells the program which entries it wrote, and when the conversation had changed before and after. Where those do not join up with what the index holds, and after a start, the program reads the conversation in again.
- `schema` in `internal/threads` names the version of `threads.db` the program reads. Raise it with `SCHEMA_VERSION` in `src/agent-host/threads/db.ts`, once what changed is read here as well.
- Raise `format` in `internal/search` when text is kept or folded in another way. The index is then made again.

Add a test to `src/agent-host/search/core-search.test.ts`, which compares both with the same writes.

## Changing the terminals

`kettu-core terminal` is the whole terminal host in a process of its own: a crash of the other services must not end anyone's shell. They exist twice, in `src/terminal-host` and in `internal/terminal`, and do the same.

- `Host` in `internal/terminal` runs one thing at a time, under one lock. What may take long, such as reading the process table, gives the lock up meanwhile (`wait`).
- `src/terminal-host/core-app.ts` is the app's side: the shell to start, its environment, the texts in the user's language and the log stay in TypeScript.
- The desktop app passes the windows' messages on in its main process (`src/main/core-terminal.ts`), as lines of JSON one way and frames the other. The daemon's clients connect to the program itself, over a Unix socket. On Windows the daemon keeps the host in Node.js, and so does the desktop app before build 18309, whose pseudo-consoles do not work well enough.
- Once the program stopped on its own, the next terminals run in Node.js until the app starts again.
- macOS tells the name of a program far slower than its number. Ask for the name only when another program came to the foreground.

Add a test for what the terminals do to `src/terminal-host`, and one for the way to them to `src/main/core-terminal.test.ts` or `src/daemon/core-terminals.test.ts`.

## Changing the remote connection

`internal/remote` speaks the protocol between a device and its host that `src/shared/remote` defines. Nothing uses it yet: devices still connect to the host in `src/remote-host`. Each layer is a package that knows only the ones below it:

| Package    | What it does                                                                  |
| ---------- | ----------------------------------------------------------------------------- |
| `noise`    | The handshake, and the ciphers that come out of it                            |
| `channel`  | Messages of any length over encrypted frames, a short one ahead of a long one |
| `lane`     | Many streams over one channel, each with its own window                       |
| `relay`    | What a relay and a host tell each other                                       |
| `wire`     | The channel's messages over a TCP stream or a WebSocket                       |
| `reach`    | The way to a relay, by its name or with the pin of its certificate            |
| `relays`   | This computer signed in to its relays, and the devices that come through them |
| `regions`  | Which relays those are: the signed list, and what is close to whom            |
| `direct`   | The port where devices come without a relay, and how often they may try       |
| `web`      | What browsers get at that port: the web client, artifacts, and a WebSocket    |
| `protocol` | A device's hello, the host's welcome, and why a connection ends               |
| `pairing`  | The codes that devices pair with, the digits that both screens show, the asks |
| `devices`  | The paired devices, and when they were connected                              |
| `outbox`   | What waits for a device: its order, its pace, and what it gets again          |
| `uploads`  | What a device sends ahead of the request that names it                        |
| `transfer` | This computer's files for a device, archives of them, and what it sends       |
| `forward`  | Connections of a device with servers on this computer, and which those may be |
| `push`     | What a push says and how it is sealed, for Apple's service and for browsers   |
| `notify`   | Who is told of what while they are away, and the cards on lock screens        |
| `port`     | The way to the other hosts of this computer, over local sockets               |
| `texts`    | What the users of the devices read, in the app's language                     |
| `server`   | The connections: who may come in, their sessions, and who answers what        |
| `state`    | The files all of this is kept in                                              |
| `later`    | A lock whose holder leaves calls for when it is free                          |
| `rpc`      | Errors as both sides write them                                               |
| `vectors`  | Reads the files that both implementations are checked against, for the tests  |

Phones and browsers of every version connect to one host, so what goes over the wire may not change by a byte. `src/shared/remote/*-vectors.json` holds examples that were recorded from TypeScript. `protocol-vectors.test.ts` beside them checks TypeScript against them and the tests of each package check Go. Write down a new message there first, then make both read it.

`src/remote-host/server.ts` and `internal/remote/server` are the same server twice until the TypeScript one goes, so a change of what a device may do or hears goes into both. `pnpm test:core` runs the tests of `RemoteServer` against this one (`src/remote-host/testing/server-core.ts` with `internal/remotetest`): the connections, the agent host's ports and all the questions to the app go through two pipes. Add a test to `src/remote-host/server.test.ts`; what depends on the clock goes to `server_test.go` here.

`notifications.ts`, `notifier.ts` and the senders beside them are `internal/remote/push` and `internal/remote/notify` here. They decide what leaves this computer, so a change of who hears what goes into both, with a test in both.

`inbox.ts` and `file-transfer.ts` are `internal/remote/transfer` here, as far as they serve a device; what asks another computer for files stays in TypeScript. They decide which files a device reads and where it writes, so a change of that goes into both as well. Their tests run against both with `pnpm test:core`.

`forwards.ts` and `user-forwards.ts` are `internal/remote/forward` here, as far as they serve a device. They keep a device from all that the owner did not allow, so a change of what it may reach goes into both, with a test in both. A test that connects in place of the network leaves this one out, and `tunnels_test.go` has the same.

- A package that tells its owner of something does so without a lock of its own (`later`), so that the owner may ask it anything at once.
- What depends on time or on the network is tested in a `synctest` bubble, with `reach/reachtest` as the network.
- A session is used by the goroutine that reads its connection, in its `turn`, and by those that read a port. Lock a side port before its session, and the session before the server.
- What the agent host and the app write is passed on as it is. Only its type, its id and the fields named in the code are looked at, by JavaScript's rules: the last of two fields of one name counts.
- Previews, synced settings and remote desktop are not here yet, and the tests of those leave this server out.
