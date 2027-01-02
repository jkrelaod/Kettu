package main

import (
	"context"
	"encoding/json/v2"
	"net/netip"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/forward"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
	"github.com/kettuai/kettu/native/core/internal/remote/transfer"
)

// service is what a test gave a service for files: whether it can ask, whether it measures the disk, and
// how many milliseconds an answer may take.
type service struct {
	Asks     bool  `json:"asks"`
	Measures bool  `json:"measures"`
	Patience int64 `json:"patience"`
}

func (h *host) files(name string, given js.Value, words *texts.Texts) *transfer.Service {
	var has service
	check(json.Unmarshal(given, &has))
	s := &transfer.Service{
		Texts: words, Patience: milliseconds(has.Patience),
		Inbox: func() transfer.Inbox {
			var said struct {
				Folder string `json:"folder"`
				Ask    bool   `json:"ask"`
				Spare  int64  `json:"spare"`
			}
			check(json.Unmarshal(h.ask("settings", "of", name), &said, js.Lenient))
			return transfer.Inbox(said)
		},
		Received: func(item transfer.Received) { h.send("service", "of", name, "what", "received", "item", item) },
		Log:      func(level, text string) { h.send("log", "level", level, "text", text) },
	}
	if has.Measures {
		s.Free = func(folder string) uint64 {
			free, _ := h.ask("free", "of", name, "folder", folder).Number()
			return uint64(free)
		}
	}
	if has.Asks {
		s.Ask = func(ctx context.Context, offer transfer.Offer, device devices.Device) bool {
			question := h.next()
			answer := make(chan bool, 1)
			go func() {
				answer <- h.ask("confirm", "of", name, "question", question, "offer", offer, "device", device).IsTrue()
			}()
			select {
			case yes := <-answer:
				return yes
			case <-ctx.Done():
				h.send("service", "of", name, "what", "over", "question", question)
				return false
			}
		}
	}
	return s
}

// tunnels is what a test gave the service for ports: whether it finds the servers and looks up names
// itself, and how many milliseconds a connection may say nothing.
type tunnels struct {
	Finds bool  `json:"finds"`
	Looks bool  `json:"looks"`
	Most  int   `json:"most"`
	Idle  int64 `json:"idle"`
}

func (h *host) forwards(given js.Value) *forward.Tunnels {
	var has tunnels
	check(json.Unmarshal(given, &has))
	s := &forward.Tunnels{
		Most: has.Most, Idle: milliseconds(has.Idle),
		Rules: func() forward.Rules {
			var said struct {
				On     bool `json:"on"`
				Nearby bool `json:"nearby"`
			}
			check(json.Unmarshal(h.ask("rules", "of", "forward"), &said, js.Lenient))
			return forward.Rules{On: said.On, Nearby: said.Nearby, Blocked: func(port int) bool {
				return h.ask("blocked", "of", "forward", "port", port).IsTrue()
			}}
		},
		Changed: func(open []forward.Tunnel) { h.send("service", "of", "forward", "what", "changed", "open", open) },
		Log:     func(level, text string) { h.send("log", "level", level, "text", text) },
	}
	if has.Finds {
		s.Listening = func(context.Context) (ports []forward.Port, err error) {
			check(json.Unmarshal(h.ask("ports", "of", "forward"), &ports, js.Lenient))
			return ports, nil
		}
	}
	if has.Looks {
		s.LookUp = func(_ context.Context, name string) (found []netip.Addr, err error) {
			check(json.Unmarshal(h.ask("addresses", "of", "forward", "name", name), &found))
			return found, nil
		}
	}
	return s
}
