// Package later has calls wait until a lock is free.
package later

import "sync"

// Mutex is a lock whose holder can leave calls for when it lets go. They are made one at a time and in
// order, and may take the lock again.
type Mutex struct {
	mu      sync.Mutex
	calls   []func()
	calling bool
}

// Lock takes the lock.
func (m *Mutex) Lock() { m.mu.Lock() }

// Then has f called once the lock is free. The caller holds it.
func (m *Mutex) Then(f func()) { m.calls = append(m.calls, f) }

// Forget drops the calls that were not made yet. The caller holds the lock.
func (m *Mutex) Forget() { m.calls = nil }

// Unlock lets others in, and makes the calls, unless another goroutine is at it already.
func (m *Mutex) Unlock() {
	if m.calling {
		m.mu.Unlock()
		return
	}
	m.calling = true
	for len(m.calls) > 0 {
		next := m.calls[0]
		m.calls = m.calls[1:]
		m.mu.Unlock()
		next()
		m.mu.Lock()
	}
	m.calls, m.calling = nil, false
	m.mu.Unlock()
}
