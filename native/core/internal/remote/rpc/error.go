// Package rpc holds what the messages between a device and the hosts behind it share.
package rpc

import "github.com/kettuai/kettu/native/core/internal/js"

// Error is why a request or a stream was refused, as every side of a port knows it.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Log is the message in English when Message is in the user's language.
	Log  string   `json:"log,omitzero"`
	Data js.Value `json:"data,omitzero"`
}

func (e *Error) Error() string { return e.Message }

// ErrorOf reads a port's error, or nil when the value is none.
func ErrorOf(value js.Value) *Error {
	fields := value.Object()
	code, isCode := fields["code"].String()
	message, isMessage := fields["message"].String()
	if !isCode || !isMessage {
		return nil
	}
	log, _ := fields["log"].String()
	return &Error{Code: code, Message: message, Log: log, Data: fields["data"]}
}
