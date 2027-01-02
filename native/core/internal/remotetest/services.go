package main

import (
	"context"
	"encoding/json/v2"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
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

func (h *host) files(name string, has service, words *texts.Texts) *transfer.Service {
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
