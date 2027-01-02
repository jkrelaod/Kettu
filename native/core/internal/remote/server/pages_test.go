package server

import (
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
)

func (d *device) opens(stream, port int) {
	d.say(fmt.Sprintf(`{"type":"forward.open","stream":%d,"sessionId":"s1","host":"127.0.0.1","port":%d}`, stream, port))
}

// hears tells whether the session said this to the device.
func (d *device) hears(text string) func() bool {
	return func() bool {
		return slices.ContainsFunc(d.messages(), func(said string) bool { return strings.Contains(said, text) })
	}
}

func TestOpensPagesThatTheAgentHostNames(t *testing.T) {
	h := start(t)
	over := make(chan error, 1)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, err := io.Copy(conn, conn)
				conn.Close()
				over <- err
			}()
		}
	}()
	page := listener.Addr().(*net.TCPAddr).Port
	phone := h.phone()
	phone.opens(1, page)
	until(t, "the refusal", phone.hears(`{"type":"stream.cancel","stream":1,"error":{"code":"forbidden"`))

	h.tell(fmt.Sprintf(`{"type":"event","event":{"type":"browser.call","call":{"sessionId":"s1","forward":{"host":"127.0.0.1","port":%d}}}}`, page))
	until(t, "the call", phone.hears("browser.call"))
	got := func(stream uint32, want string) {
		t.Helper()
		until(t, want, func() bool { phone.mu.Lock(); defer phone.mu.Unlock(); return string(phone.bytes[stream]) == want })
	}
	phone.opens(3, page)
	phone.channel.SendBytes(3, []byte("hello"))
	got(3, "hello")
	phone.say(`{"type":"stream.end","stream":3}`)
	until(t, "the end", phone.hears(`{"type":"stream.end","stream":3}`))
	<-over

	phone.opens(5, page)
	phone.channel.SendBytes(5, []byte("hello"))
	got(5, "hello")
	phone.say(`{"type":"stream.cancel","stream":5}`)
	<-over

	// A session goes on without what was open on a connection that is lost.
	phone.opens(7, page)
	phone.channel.SendBytes(7, []byte("hello"))
	got(7, "hello")
	token, received := phone.token(), len(phone.messages())
	phone.Close()
	<-over
	phone = h.dial(h.key, nil, hello(4, fmt.Sprintf(`,"resume":{"token":%s,"received":%d}`, js.Stringify(token), received)))
	until(t, "the welcome", phone.isWelcome)
	phone.opens(9, page)
	phone.channel.SendBytes(9, []byte("hello"))
	got(9, "hello")

	// An id that was there before breaks the protocol, and the pages end with their session.
	phone.opens(9, page)
	until(t, "the end", phone.isOver)
	<-over
	phone.mu.Lock()
	defer phone.mu.Unlock()
	if !slices.Contains(phone.own, closes("invalid")) {
		t.Errorf("says %q", phone.own)
	}
}
