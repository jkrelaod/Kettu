package main

import (
	"cmp"
	"context"
	"encoding/base64"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/pipe"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/forward"
	"github.com/kettuai/kettu/native/core/internal/remote/pairing"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/server"
	"github.com/kettuai/kettu/native/core/internal/remote/transfer"
)

type call struct {
	End      int64              `json:"end"`
	ID       string             `json:"device"`
	Name     js.Value           `json:"name"`
	By       string             `json:"by"`
	Via      string             `json:"via"`
	Relay    js.Value           `json:"relay"`
	Address  string             `json:"address"`
	Reason   string             `json:"reason"`
	On       bool               `json:"on"`
	List     []protocol.Address `json:"addresses"`
	Text     string             `json:"text"`
	Client   string             `json:"clientId"`
	Value    js.Value           `json:"value"`
	Added    devices.Device     `json:"added"`
	Key      []byte             `json:"key"`
	Number   int64              `json:"number"`
	Approver *pairing.Approver  `json:"approver"`
	Attempt  string             `json:"attempt"`
	Except   string             `json:"except"`
	Project  string             `json:"project"`
	Token    string             `json:"token"`
	Path     string             `json:"path"`
}

// call does what the test asks of the server or what it stands on.
func (h *host) call(request *pipe.Request) any {
	var c call
	check(request.Read(&c))
	ctx := context.Background()
	name, _ := c.Name.String()
	device := func(d devices.Device, ok bool) any {
		if !ok {
			return nil
		}
		return d
	}
	switch request.Op {
	case "accept":
		id, q := h.end(c.End)
		at, _ := c.Relay.String()
		go h.server.Serve(transport{q, h, id}, server.Origin{Path: server.Path{Via: server.Via(c.Via), Relay: at}, Address: c.Address})
	case "online":
		return h.server.Online()
	case "reports":
		return h.server.Reports()
	case "refused":
		return h.server.Refused()
	case "showing":
		return h.server.Showing(c.ID, c.Text)
	case "foreground":
		return h.server.Foreground(c.ID)
	case "focused":
		return append([]string{}, h.server.Focused(c.ID)...)
	case "lanes":
		return h.server.Lanes(c.ID)
	case "probe":
		h.server.Probe()
	case "addresses":
		h.server.SetAddresses(c.List)
	case "terminal":
		h.server.SetTerminal(c.On)
	case "hostName":
		h.server.SetHostName(name)
	case "frameFile":
		file, err := h.server.FrameFile(ctx, c.Token, c.Path, "en")
		check(err)
		if file == nil {
			return nil
		}
		return file
	case "account":
		h.server.SetAccount(c.Text, c.Client)
	case "relayMoved":
		var place *relay.Place
		if c.Relay.IsObject() {
			place = new(relay.Place)
			check(request.Read(&struct {
				Relay *relay.Place `json:"relay"`
			}{place}))
		}
		h.server.SetRelay(ctx, place)
	case "daemon":
		h.server.SetDaemon(c.Value)
	case "regionsChanged":
		h.server.RegionsChanged()
	case "event":
		h.server.Event(c.Value, c.ID, c.Except)
	case "say":
		h.server.Say(c.ID, c.Value)
	case "flush":
		h.server.Flush(ctx)
	case "watch":
		go h.server.Watch()
	case "addDevice":
		return device(h.server.AddDevice(c.Added, c.Via, nil))
	case "renameDevice":
		return device(h.server.RenameDevice(c.ID, c.Name, c.By))
	case "removeDevice":
		return h.server.RemoveDevice(c.ID, cmp.Or(c.By, "owner"))
	case "disconnectDevice":
		return h.server.DisconnectDevice(c.ID)
	case "reset":
		h.server.Reset()
	case "stop":
		h.server.Stop(c.Reason)

	case "devices.list":
		return h.devices.List()
	case "devices.withKey":
		return device(h.devices.WithKey(c.Key))
	case "devices.wasRemoved":
		return h.devices.WasRemoved(c.Key)
	case "devices.add":
		return device(h.devices.Add(c.Added, nil))
	case "devices.remove":
		return h.devices.Remove(c.ID)
	case "devices.rename":
		h.devices.Rename(c.ID, name)
		return device(h.devices.Get(c.ID))
	case "devices.push":
		return h.devices.Push(c.ID)
	case "devices.setPush":
		ok := h.devices.SetPush(c.ID, c.Value)
		h.devices.Flush()
		return ok
	case "activity.list":
		return append([]devices.Event{}, h.log.List(c.ID)...)

	case "codes.open":
		h.codes.Open(c.Number)
	case "codes.close":
		h.codes.Close(c.Number)
	case "codes.stop":
		h.codes.Stop()
	case "codes.current":
		if code := h.codes.Current(); code != nil {
			return base64.StdEncoding.EncodeToString(code.Secret[:])
		}
	case "codes.answer":
		return h.codes.Answer(c.Number, pairing.Answer{Add: c.On, Name: name, Attempt: c.Attempt})
	case "asks.on":
		h.asks.SetOn(c.On)
	case "asks.pending":
		return h.asks.Pending()
	case "asks.answer":
		return h.asks.Answer(c.Number, c.On, name, c.Approver)
	case "asks.stop":
		h.asks.Stop()

	case "inbox.active":
		return h.inbox.Active()
	case "inbox.recent":
		return append([]transfer.Received{}, h.inbox.Recent()...)

	case "forward.open":
		return h.tunnels.Open()
	case "forward.ports":
		ports, err := h.tunnels.Ports(ctx)
		check(err)
		return append([]forward.Port{}, ports...)
	case "forward.drop":
		h.tunnels.Drop(c.Reason)
	case "forward.dropDevice":
		h.tunnels.DropDevice(c.ID, c.Reason)
	case "forward.dropNearby":
		h.tunnels.DropNearby(c.Reason)
	case "forward.close":
		h.tunnels.Close(c.Reason)
	default:
		panic("no such call: " + request.Op)
	}
	return nil
}
