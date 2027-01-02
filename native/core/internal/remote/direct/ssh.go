package direct

import (
	"fmt"
	"net"

	"github.com/kettuai/kettu/native/core/internal/remote/server"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
	"github.com/kettuai/kettu/native/core/internal/remote/wire"
)

// SSH takes the connections that come through SSH, on 127.0.0.1 alone: who can sign in to this computer
// reaches the host without its port being open to anyone else.
type SSH struct {
	// Port is where it listens, or 0 when it cannot.
	Port     int
	listener net.Listener
}

// ListenSSH listens on a port, which is the one of the run before so that the computers that know it find
// it at once. When there was none, or another program has it, any other will do.
func ListenSSH(port int, serve func(server.Transport, server.Origin), log state.Log) *SSH {
	for _, tried := range []int{port, 0} {
		listener, err := listen("tcp4", fmt.Sprint("127.0.0.1:", tried))
		if err != nil {
			log("warn", fmt.Sprintf("Channels through SSH cannot listen on 127.0.0.1:%d: %v", tried, cause(err)))
			continue
		}
		s := &SSH{listener.Addr().(*net.TCPAddr).Port, listener}
		go accept(listener, log, func(conn net.Conn) {
			serve(wire.Stream(conn, conn), server.Origin{Path: server.Path{Via: server.SSH}})
		})
		return s
	}
	return &SSH{}
}

// Stop takes no more connections. Those there are go on.
func (s *SSH) Stop() {
	if s.listener != nil {
		s.listener.Close()
	}
}
