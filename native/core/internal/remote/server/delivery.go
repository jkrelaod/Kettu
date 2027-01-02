package server

import (
	"strings"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/outbox"
)

const (
	// From slow and long on, the log has a message at its usual level.
	slow = 250 * time.Millisecond
	long = 64 << 10
	// What changes nothing, or is an update, has to be slower, slower to write, or behind more.
	verySlow    = 2 * time.Second
	slowToWrite = time.Second
	farBehind   = 512 << 10
)

// delivery is how long something took until it was written to the device, in milliseconds.
type delivery struct {
	Device string `json:"device"`
	MS     int64  `json:"ms"`
	// HostMS is how long the host took to answer a request.
	HostMS      *int64 `json:"hostMs,omitzero"`
	QueueMS     int64  `json:"queueMs"`
	WriteMS     int64  `json:"writeMs"`
	QueuedBytes int    `json:"queuedBytes"`
	Bytes       int    `json:"bytes"`
	Error       string `json:"error,omitzero"`
	Merged      int    `json:"merged,omitzero"`
	SessionID   string `json:"sessionId,omitzero"`
}

func milliseconds(from, to time.Time) int64 {
	return max(0, to.Sub(from).Round(time.Millisecond).Milliseconds())
}

// logDelivery logs how a message reached the device.
func (s *session) logDelivery(t outbox.Timing) {
	log := s.server.Delivered
	if log == nil {
		return
	}
	took, writing := t.Written.Sub(t.Started), t.Written.Sub(t.Began)
	d := delivery{Device: s.device, MS: milliseconds(t.Started, t.Written), QueueMS: milliseconds(t.Queued, t.Began),
		WriteMS: milliseconds(t.Began, t.Written), QueuedBytes: t.Ahead, Bytes: t.Bytes}
	matters := took >= slow || t.Bytes >= long || t.Ahead >= long
	text := t.Name + " delivered"
	if t.Answers {
		hostMS := milliseconds(t.Started, t.Queued)
		d.HostMS, d.Error = &hostMS, t.Error
		if t.Error != "" {
			matters = true
		} else if s.server.isRoutine(t.Name) && took < verySlow && t.Ahead < farBehind {
			matters = false
		}
	} else {
		text = t.Name + " written"
		if d.SessionID = t.Session; t.Merged > 1 {
			d.Merged = t.Merged
		}
		if t.Name == "session.patches" {
			s.mu.Lock()
			took -= time.Duration(s.pace * float64(time.Millisecond)) // They waited that long on purpose.
			s.mu.Unlock()
		}
		if took < verySlow && writing < slowToWrite && t.Ahead < farBehind {
			matters = false
		}
	}
	level := "debug"
	if matters {
		level = "info"
	}
	log(level, text, d)
}

// isRoutine tells the requests that change nothing.
func (s *Server) isRoutine(method string) bool {
	return s.reads[method[strings.LastIndexByte(method, '.')+1:]] || method == "sessions.show" || strings.HasPrefix(method, "sync.")
}
