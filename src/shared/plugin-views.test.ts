import { describe, expect, it } from 'vitest'
import { scopePluginViewPlace, type PluginViewPlace } from './plugin-views'

describe('plugin view place scoping', () => {
  const about = { kind: 'card', entry: 'usage' } as const

  it.each([{ stack: ['card'] }, { stack: ['card', 'card'] }, { stack: ['card', 'home', 'card'] }])(
    'keeps the subject and reference when the root view recurs: $stack',
    ({ stack }) => {
      const place = { about, sessionId: 'session', projectPath: '/project' }
      expect(scopePluginViewPlace(place, stack.at(-1) === stack[0])).toBe(place)
      expect(place.about).toBe(about)
    },
  )

  it('keeps a subject-free place by reference for either view identity', () => {
    for (const place of [{}, { sessionId: 'session' }, { projectPath: '/project' }]) {
      expect(scopePluginViewPlace(place, true)).toBe(place)
      expect(scopePluginViewPlace(place, false)).toBe(place)
    }
  })

  it('removes the subject from a different view and keeps surrounding context', () => {
    const place = { about, sessionId: 'session', projectPath: '/project' }
    const scoped = scopePluginViewPlace(place, false)
    expect(scoped).toEqual({ sessionId: 'session', projectPath: '/project' })
    expect(scoped).not.toHaveProperty('about')
    expect(place.about).toBe(about)
  })

  it.each([
    [{}, {}],
    [{ sessionId: 'session' }, { sessionId: 'session' }],
    [{ projectPath: '/project' }, { projectPath: '/project' }],
    [
      { sessionId: '', projectPath: '' },
      { sessionId: '', projectPath: '' },
    ],
    [{ sessionId: undefined, projectPath: undefined }, {}],
  ] satisfies [PluginViewPlace, PluginViewPlace][])(
    'omits absent context keys when stripping a subject: %j',
    (context, expected) => {
      const scoped = scopePluginViewPlace({ ...context, about }, false)
      expect(scoped).toStrictEqual(expected)
      expect(Object.values(scoped)).not.toContain(undefined)
    },
  )
})
