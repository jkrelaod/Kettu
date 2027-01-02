package server

import (
	"slices"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// shown is what the device says someone sees on it: sessions, and a Bot. The agent host hears that only
// while the device is in front of someone, and that it shows nothing otherwise, whatever the device says.
// It is used in the session's turn; list is changed under its mu as well, as others read it.
type shown struct {
	list               []string
	focused, reminders js.Value
	// told is set while the agent host takes the device to show sessions, and toldBot a Bot.
	told, toldBot bool
	// opened are those the device opened while nobody looked, which the agent host has to hear of.
	opened    []string
	bot       bot
	openedBot bool
	// asked numbers the session's own requests, whose ids are negative.
	asked int64
}

// bot is the Bot a device shows. chat is JSON, as its absence and null are not the same.
type bot struct{ id, chat string }

// foreground tells whether someone looks at the device.
func (s *session) foreground() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFront()
}

// showing tells whether someone sees the session on the device.
func (s *session) showing(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFront() && slices.Contains(s.shown.list, id)
}

// showsNow lists what the device shows while it is connected.
func (s *session) showsNow() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stage != open {
		return nil
	}
	return s.shown.list
}

func unique(list js.Value) []string {
	var texts []string
	for _, item := range list.Array() {
		if text, ok := item.String(); ok && !slices.Contains(texts, text) {
			texts = append(texts, text)
		}
	}
	return texts
}

func boolean(v js.Value) js.Value {
	if !v.IsBool() {
		return nil
	}
	return slices.Clone(v)
}

// show takes a sessions.show of the device and returns what the agent host gets of it.
func (s *session) show(m message) js.Value {
	fields := m.params.Fields("sessionIds", "opened", "focused", "reminders")
	before, list := s.shown.list, unique(fields[0])
	isOpened := func(id string) bool { return !slices.Contains(before, id) }
	if fields[1].IsArray() {
		named := unique(fields[1])
		isOpened = func(id string) bool { return slices.Contains(named, id) }
	}
	front := s.foreground()
	var opened []string
	if !front {
		for _, id := range list {
			if isOpened(id) || slices.Contains(s.shown.opened, id) {
				opened = append(opened, id)
			}
		}
	}
	s.shown.opened, s.shown.told = opened, front && len(list) > 0
	s.shown.focused, s.shown.reminders = boolean(fields[2]), boolean(fields[3])
	s.mu.Lock()
	s.shown.list = list
	s.mu.Unlock()
	s.server.focus(s.device, list)
	if front {
		return m.text
	}
	s.server.notInFront()
	if len(list) == 0 {
		return m.text
	}
	return m.text.With("params", js.Value(`{"sessionIds":[]}`))
}

// showBot takes a bots.show of the device and returns what the agent host gets of it.
func (s *session) showBot(m message) js.Value {
	fields := m.params.Fields("botId", "chatSessionId", "opened")
	before, now := s.shown.bot, bot{}
	if now.id, _ = fields[0].String(); now.id != "" && (fields[1].IsString() || fields[1].Exists() && fields[1].IsNull()) {
		now.chat = string(fields[1])
	}
	front, shows := s.foreground(), now.id != ""
	opened := now != before
	if fields[2].IsBool() {
		opened = fields[2].IsTrue()
	}
	s.shown.bot, s.shown.toldBot = now, front && shows
	s.shown.openedBot = !front && shows && (opened || now == before && s.shown.openedBot)
	if front || !shows {
		return m.text
	}
	return m.text.With("params", noBot)
}

var noBot = js.Value(`{"botId":null}`)

// sync tells the agent host what the device shows now that someone looks at it, or nobody does any more.
func (s *session) sync(front bool) {
	s.phones.show(front)
	shown := &s.shown
	if !front {
		if shown.told {
			shown.told = false
			s.tell("sessions.show", js.Value(`{"sessionIds":[]}`))
		}
		if shown.toldBot {
			shown.toldBot = false
			s.tell("bots.show", noBot)
		}
		return
	}
	if !shown.told && len(shown.list) > 0 {
		shown.told = true
		// To be in front again is no opening, but what was opened meanwhile is one.
		s.tell("sessions.show", struct {
			SessionIDs []string `json:"sessionIds"`
			Focused    js.Value `json:"focused,omitzero"`
			Reminders  js.Value `json:"reminders,omitzero"`
			Opened     []string `json:"opened"`
		}{shown.list, shown.focused, shown.reminders, append([]string{}, shown.opened...)})
		shown.opened = nil
	}
	if !shown.toldBot && shown.bot.id != "" {
		shown.toldBot = true
		s.tell("bots.show", struct {
			BotID  string   `json:"botId"`
			Chat   js.Value `json:"chatSessionId,omitzero"`
			Opened bool     `json:"opened"`
		}{shown.bot.id, js.Value(shown.bot.chat), shown.openedBot})
		shown.openedBot = false
	}
}

// tell makes a request of the session's own, whose answer goes nowhere.
func (s *session) tell(method string, params any) {
	s.shown.asked--
	s.agent.Send(js.Value(js.Stringify(request{"request", s.shown.asked, method, params})))
}

type request struct {
	Type   string `json:"type"`
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}
