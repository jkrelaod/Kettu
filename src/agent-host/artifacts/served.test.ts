import { mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { afterAll, beforeAll, describe, expect, it } from 'vitest'
import { HostError } from '../errors'
import { servedFile } from './served'
import type { ArtifactStore } from './store'

let folder: string

beforeAll(() => {
  folder = mkdtempSync(path.join(os.tmpdir(), 'kettu-served-'))
  writeFileSync(path.join(folder, 'page'), '<!doctype html><head></head><p>hello')
})

afterAll(() => rmSync(folder, { recursive: true, force: true }))

/** Asks for a path of an artifact at version 3, whose versions from 9 on do not exist. */
function ask(at: string, content: Record<string, unknown> = {}) {
  const artifacts = {
    content: async (_id: string, version?: number) => {
      if ((version ?? 3) >= 9) throw new HostError('not_found', 'none')
      const file = path.join(folder, 'page')
      const files = ['index.html', 'sub/index.html', 'a b.png'].map((path) => ({ path, file }))
      return { version: version ?? 3, strict: false, type: null, files, ...content }
    },
  } as unknown as ArtifactStore
  return servedFile(artifacts, { id: 'art', path: at, locale: 'zh-CN' })
}

describe('what a frame of an artifact is answered with', () => {
  it('gives pages with the runtime, and says whether they may load from elsewhere', async () => {
    const page = await ask('/')
    expect(page).toMatchObject({ type: 'text/html; charset=utf-8', strict: false, loose: true })
    const { text } = page as { text: string }
    expect(text).toMatch(/^<!doctype html><script>/)
    expect(text).toContain('"transport":"port"')
    expect(await ask('/sub/', { strict: true })).toMatchObject({ strict: true, loose: false })
    const alone = (await ask('/?page=0.2')) as { text: string }
    expect(alone.text).toContain(':nth-child(2 of [data-page])')
  })

  it('tells where another file lies, and that a path has none', async () => {
    const file = path.join(folder, 'page')
    expect(await ask('/a%20b.png')).toEqual({ type: 'image/png', strict: false, file })
    expect(await ask('/_kettu/v/2/a%20b.png')).toMatchObject({ file })
    for (const at of [
      '/none.png',
      '/../page',
      '/%2e%2e/page',
      '/%zz',
      '/_kettu/v/9/',
      '/_kettu/x',
    ]) {
      expect(await ask(at)).toBeNull()
    }
  })

  it("shows an artifact that has a type in the type's viewer", async () => {
    const typed = { type: { name: 'document', format: 1 } }
    const page = (await ask('/_kettu/v/2/', typed)) as { text: string; loose?: boolean }
    expect(page.text.includes('lang="zh-CN"')).toBe(true)
    expect(page.text.includes('src="../../../_kettu/viewer/document.js"')).toBe(true)
    expect(page.loose).toBeUndefined()
    const script = { type: 'text/javascript; charset=utf-8', viewer: 'document.js' }
    expect(await ask('/_kettu/viewer/document.js', typed)).toEqual(script)
    expect(await ask('/_kettu/viewer/document.js')).toBeNull()
  })
})
