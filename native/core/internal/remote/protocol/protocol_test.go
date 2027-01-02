package protocol

import (
	"reflect"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/vectors"
)

func TestHellos(t *testing.T) {
	type said struct {
		Protocol struct{ Min, Max int }
		Client   struct{ Kind, Version, Platform string }
		Role     string
		Device   struct{ Name, Model string }
		Features []string
		Resume   struct {
			Token    string
			Received int64
		}
		Standby, Account string
	}
	var all struct {
		Hellos []struct {
			Name   string
			Hello  js.Value
			Read   *said
			Agreed js.Value
		}
		Names    []struct{ Typed, Name js.Value }
		Promotes []struct{ Message, Received js.Value }
	}
	vectors.Read(t, "hello", &all)
	for _, c := range all.Hellos {
		got := ReadHello(c.Hello)
		if c.Read == nil || got == nil {
			if (c.Read == nil) != (got == nil) {
				t.Errorf("%s: %+v", c.Name, got)
			}
			continue
		}
		r := c.Read
		want := &Hello{
			r.Protocol.Min, r.Protocol.Max, r.Client.Kind, r.Client.Version, r.Client.Platform, r.Role == "data",
			r.Device.Name, r.Device.Model, r.Features, r.Resume.Token, r.Resume.Received, r.Standby, r.Account,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", c.Name, got, want)
		}
		version, refused := got.Agreed()
		if n, ok := c.Agreed.SafeInteger(); ok && int64(version) != n {
			t.Errorf("%s: version %d, want %d", c.Name, version, n)
		}
		if reason, _ := c.Agreed.String(); refused != reason {
			t.Errorf("%s: %q, want %q", c.Name, refused, reason)
		}
	}
	for _, c := range all.Names {
		if want, _ := c.Name.String(); DeviceName(c.Typed) != want {
			t.Errorf("%s: %q, want %q", c.Typed, DeviceName(c.Typed), want)
		}
		if got := DeviceName(c.Typed); got != "" && !IsName(got) {
			t.Errorf("%q is no name", got)
		}
	}
	for _, c := range all.Promotes {
		got, ok := ReadPromote(c.Message)
		if want, is := c.Received.SafeInteger(); ok != is || (ok && got != want) {
			t.Errorf("%s: %d %v", c.Message, got, ok)
		}
	}
}
