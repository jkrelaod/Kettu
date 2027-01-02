// What a browser gets at a path of an artifact's frame, for a remote host that only passes it on.

import { readFile } from 'node:fs/promises'
import { ARTIFACT_ENTRY, artifactFileType, isHtmlPath } from '@shared/artifact-files'
import { parseServed, servedHtml } from '@shared/artifact-page'
import { VIEWER_PREFIX, viewerBase, viewerPage } from '@shared/artifact-types'
import { EMBEDDED_DIAGRAMS_PATH, MAX_EMBEDDED_DIAGRAMS_BYTES } from '@shared/diagram-embed'
import type { FrameFile } from '@shared/host-control'
import type { Locale } from '@shared/locale'
import { HostError } from '../errors'
import { resolveEmbeddedDiagrams } from './embedded-diagrams'
import type { ArtifactStore } from './store'

export async function servedFile(
  artifacts: ArtifactStore,
  asked: { id: string; path: string; locale: Locale },
): Promise<FrameFile | null> {
  const query = asked.path.indexOf('?')
  const wanted =
    query < 0
      ? parseServed(asked.path, new URLSearchParams())
      : parseServed(asked.path.slice(0, query), new URLSearchParams(asked.path.slice(query)))
  if (!wanted) return null
  const { path } = wanted
  const type = artifactFileType(path)
  const content = await artifacts
    .content(asked.id, wanted.version ?? undefined)
    .catch((error: unknown) => {
      if (error instanceof HostError && error.code === 'not_found') return null
      throw error
    })
  if (!content) return null
  if (path === EMBEDDED_DIAGRAMS_PATH) {
    if (content.type?.name !== 'document' && content.type?.name !== 'slides') return null
    const found = await artifacts.get(asked.id, { version: content.version })
    const { snapshots } = await resolveEmbeddedDiagrams(artifacts, found)
    const text = JSON.stringify(snapshots)
    return Buffer.byteLength(text) > MAX_EMBEDDED_DIAGRAMS_BYTES
      ? { tooLarge: true }
      : { type: 'application/json; charset=utf-8', text }
  }
  if (content.type && path.startsWith(VIEWER_PREFIX)) {
    return { type, viewer: path.slice(VIEWER_PREFIX.length) }
  }
  if (content.type && path === ARTIFACT_ENTRY) {
    const page = viewerPage(content.type, content.version, asked.locale, viewerBase(wanted.version))
    if (!page) return null
    const { version } = content
    return { type, text: servedHtml(page, null, { path, transport: 'port', version }) }
  }
  const found = content.files.find((file) => file.path === path)
  if (!found) return null
  const { strict } = content
  if (!isHtmlPath(path)) return { type, strict, file: found.file }
  // The page's runtime talks to the client over the port it hands the frame, never to this computer.
  const text = servedHtml(await readFile(found.file, 'utf8'), wanted.page, {
    path,
    transport: 'port',
    ...(wanted.version !== null && { version: wanted.version }),
  })
  return { type, strict, loose: !strict, text }
}
