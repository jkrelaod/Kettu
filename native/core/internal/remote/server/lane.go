package server

import (
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

// LaneRequest is a stream that a device asks for on a data lane.
type LaneRequest struct {
	*lane.Incoming
	Device devices.Device
	Path
}

// dataLane is a connection of its own for what a device streams, so that it never holds up the session's.
type dataLane struct {
	*connection
	device devices.Device
	mux    *lane.Mux

	timing sync.Mutex
	// idle ends the lane when nothing streams for a while.
	idle *time.Timer
}

// serveLane answers the hello of a data lane, and serves its streams until the connection ends.
func (c *connection) serveLane(device devices.Device, version int, facts Facts) {
	s := c.server
	l := &dataLane{connection: c, device: device}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	delete(s.connections, c)
	s.lanes[l] = true
	s.mu.Unlock()
	s.Devices.Connected(device.ID)
	defer func() {
		s.mu.Lock()
		delete(s.lanes, l)
		s.mu.Unlock()
		s.Devices.Connected(device.ID)
	}()

	l.mux = lane.New(lane.Options{
		Channel: c.channel,
		Incoming: func(asked *lane.Incoming) {
			serve := s.Services[asked.Target.String()]
			if serve == nil {
				asked.Reject(&rpc.Error{Code: "unavailable", Message: "No data lane handler registered for " + asked.Target.String()})
				return
			}
			serve(&LaneRequest{asked, device, c.origin.Path})
		},
		Count: func(streams int) {
			l.timing.Lock()
			defer l.timing.Unlock()
			if streams > 0 {
				l.idle.Stop()
			} else {
				l.idle.Reset(s.Times.LaneIdle)
			}
		},
		Invalid: func(why lane.Invalid) {
			s.Log("warn", "Data lane message from device "+device.ID+" not understood ("+why.String()+")")
		},
		Failed: func(error) { c.end() },
	})
	defer l.mux.Close(&rpc.Error{Code: "unavailable", Message: "Host data lane closed"})
	l.idle = time.AfterFunc(s.Times.LaneIdle, func() {
		s.Log("info", "Closing idle data lane for device "+device.ID)
		c.end()
	})
	defer l.idle.Stop()

	if c.say(protocol.Welcome{
		Type: "welcome", Protocol: version, Host: facts.Host, Features: []string{laneFeature}, Role: "owner",
		Device: protocol.Named{ID: device.ID, Name: device.Name}, Addresses: []protocol.Address{}, Account: facts.Account,
	}) != nil {
		return
	}
	if version >= protocol.Keepalive {
		c.keep()
	}
	for {
		message, err := c.read()
		if err != nil {
			return
		}
		l.mux.Handle(message)
	}
}

// close tells the device why, before what its streams still have to send.
func (l *dataLane) close(reason string) { l.closeAs(reason, channel.High) }
