// Package reachtest is a network for tests, which is in memory and so works in a synctest bubble.
package reachtest

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/kettuai/kettu/native/core/internal/remote/reach"
)

// Net reaches the server that `at` gives for an address, such as relay.test:80, and nobody where that is
// nil.
func Net(at func(address string) http.Handler) *reach.Net {
	return &reach.Net{Dial: func(_ context.Context, _, address string) (net.Conn, error) {
		handler := at(address)
		if handler == nil {
			return nil, errors.New("nobody is there")
		}
		near, far := net.Pipe()
		go (&http.Server{Handler: handler}).Serve(&once{far})
		return near, nil
	}}
}

// once is a listener that gives one connection.
type once struct{ conn net.Conn }

func (o *once) Accept() (net.Conn, error) {
	conn := o.conn
	if o.conn = nil; conn == nil {
		return nil, net.ErrClosed
	}
	return conn, nil
}
func (o *once) Close() error   { return nil }
func (o *once) Addr() net.Addr { return nil }
