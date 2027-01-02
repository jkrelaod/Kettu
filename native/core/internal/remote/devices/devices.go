// Package devices keeps which devices are paired with this computer, and what each of them did.
package devices

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
)

// most is how many devices there may be, and as many that were removed.
const most = 1000

// Device is a paired device. Times are in milliseconds since 1970.
type Device struct {
	// ID is made of the key: the first 16 bytes of its SHA-256, in hexadecimal.
	ID string `json:"id"`
	// PublicKey is the X25519 key, in base64.
	PublicKey string `json:"publicKey"`
	Name      string `json:"name"`
	// Kind is ios, android, harmonyos, web or desktop.
	Kind string `json:"kind"`
	// Platform is its system, as "iOS 26.1", and Model is empty when it named none.
	Platform string `json:"platform"`
	Model    string `json:"model"`
	AddedAt  int64  `json:"addedAt"`
	// LastConnectedAt is when a session last opened or ended.
	LastConnectedAt *int64 `json:"lastConnectedAt"`
	// Account is the one its last hello named. While it is another than the host's, the device cannot
	// connect.
	Account *string `json:"account"`
}

// Key is the device's public key.
func (d *Device) Key() []byte { return keyOf(d.PublicKey) }

// Removed is a device that was removed, whose key is still told from one never seen.
type Removed struct {
	ID        string `json:"id"`
	PublicKey string `json:"publicKey"`
	RemovedAt int64  `json:"removedAt"`
}

// stored is a device with its notifications, which never leave with the list of devices.
type stored struct {
	Device `json:",inline"`
	Push   js.Value `json:"push,omitzero"`
}

// ID is the id of the device with this public key.
func ID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:16])
}

// keyOf reads a key, in the one way it is written, or gives nil.
func keyOf(text string) []byte {
	key, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != text {
		return nil
	}
	return key
}

// Store holds the devices, in the order they were added.
type Store struct {
	file *state.File

	mu      sync.Mutex
	devices []*stored
	removed []Removed // The oldest first.
}

// Open reads devices.json in the folder of the remote connection.
func Open(folder string, log state.Log) (*Store, error) {
	s := &Store{}
	dropped := false
	var err error
	s.file, err = state.Open(filepath.Join(folder, "devices.json"), log, s.data, func(fields js.Object) string {
		list := fields["devices"].Array()
		if list == nil || len(list) > most {
			return "devices is not a list"
		}
		var devices []*stored
		for i, item := range list {
			d := readDevice(item.Object())
			if d == nil {
				return fmt.Sprintf("device %d is malformed", i)
			}
			// An entry whose id is not the one its key gives is not to be trusted.
			if d.ID == ID(d.Key()) {
				devices = append(devices, d)
			}
		}
		gone := fields["removed"]
		if !gone.IsNull() && !gone.IsArray() || len(gone.Array()) > most {
			return "removed is not a list"
		}
		var removed []Removed
		for i, item := range gone.Array() {
			fields := item.Object()
			r := Removed{RemovedAt: -1}
			r.ID, _ = fields["id"].String()
			r.PublicKey, _ = fields["publicKey"].String()
			at, ok := timeOf(fields["removedAt"])
			key := keyOf(r.PublicKey)
			if r.RemovedAt = at; !ok || key == nil || !fields["id"].IsString() {
				return fmt.Sprintf("removed device %d is malformed", i)
			}
			if r.ID == ID(key) {
				removed = append(removed, r)
			}
		}
		dropped = len(devices) != len(list) || len(removed) != len(gone.Array())
		s.devices, s.removed = devices, removed
		return ""
	})
	if err != nil {
		return nil, err
	}
	if dropped {
		log("warn", "Dropped devices whose id is not their key")
		s.file.Changed()
	}
	return s, nil
}

func timeOf(v js.Value) (int64, bool) {
	n, ok := v.Number()
	return int64(n), ok && n >= 0 && n <= js.MaxSafe
}

func readDevice(fields js.Object) *stored {
	d := &stored{}
	id, isID := fields["id"].String()
	publicKey, _ := fields["publicKey"].String()
	name, _ := fields["name"].String()
	kind, _ := fields["kind"].String()
	platform, _ := fields["platform"].String()
	model, isModel := fields["model"].String()
	addedAt, isTime := timeOf(fields["addedAt"])
	if !isID || keyOf(publicKey) == nil || !protocol.IsName(name) || !protocol.IsField(kind) || !protocol.IsField(platform) ||
		!isModel && !fields["model"].IsNull() || !protocol.IsModel(model) || !isTime {
		return nil
	}
	d.Device = Device{ID: id, PublicKey: publicKey, Name: name, Kind: kind, Platform: platform, Model: model, AddedAt: addedAt}
	last := fields["lastConnectedAt"]
	if at, ok := timeOf(last); ok {
		d.LastConnectedAt = &at
	} else if !last.Exists() || !last.IsNull() {
		return nil
	}
	if account := fields["account"]; !account.IsNull() {
		text, _ := account.String()
		if !protocol.IsAccount(text) {
			return nil
		}
		d.Account = &text
	}
	if push := fields["push"]; push.IsObject() {
		d.Push = push
	}
	return d
}

func (s *Store) data() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	devices := []stored{}
	for _, d := range s.devices {
		devices = append(devices, *d)
	}
	return struct {
		Version int       `json:"version"`
		Devices []stored  `json:"devices"`
		Removed []Removed `json:"removed"`
	}{1, devices, append([]Removed{}, s.removed...)}
}

// List is all devices.
func (s *Store) List() []Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]Device, 0, len(s.devices))
	for _, d := range s.devices {
		list = append(list, d.Device)
	}
	return list
}

func (s *Store) find(id string) *stored {
	for _, d := range s.devices {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// Get is the device with this id.
func (s *Store) Get(id string) (Device, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.find(id); d != nil {
		return d.Device, true
	}
	return Device{}, false
}

// WithKey is the device with this public key.
func (s *Store) WithKey(key []byte) (Device, bool) {
	d, ok := s.Get(ID(key))
	return d, ok && slices.Equal(d.Key(), key)
}

// WasRemoved tells whether the device with this public key was removed.
func (s *Store) WasRemoved(key []byte) bool {
	text := base64.StdEncoding.EncodeToString(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.removed, func(r Removed) bool { return r.PublicKey == text })
}

// Add pairs a device, of which the caller gives the key, the names and the account. One with the same
// key starts over. With allow, that is asked in the same step in which the device is kept: after a
// no, nothing changes. ok is false when the device was not added.
func (s *Store) Add(device Device, allow func() bool) (added Device, ok bool) {
	key := device.Key()
	if key == nil || !protocol.IsName(device.Name) || !protocol.IsField(device.Kind) || !protocol.IsField(device.Platform) ||
		!protocol.IsModel(device.Model) || device.Account != nil && !protocol.IsAccount(*device.Account) {
		return Device{}, false
	}
	device.ID, device.AddedAt, device.LastConnectedAt = ID(key), time.Now().UnixMilli(), nil
	s.mu.Lock()
	before := s.find(device.ID)
	if before == nil && len(s.devices) >= most || allow != nil && !allow() {
		s.mu.Unlock()
		return Device{}, false
	}
	if before == nil {
		before = &stored{}
		s.devices = append(s.devices, before)
	}
	*before = stored{Device: device}
	s.removed = slices.DeleteFunc(s.removed, func(r Removed) bool { return r.PublicKey == device.PublicKey })
	s.mu.Unlock()
	s.save()
	return device, true
}

// save writes at once what may not be lost.
func (s *Store) save() {
	s.file.Changed()
	s.file.Flush()
}

// Remove forgets a device, and keeps its key among those removed.
func (s *Store) Remove(id string) bool {
	s.mu.Lock()
	d := s.find(id)
	if d != nil {
		s.devices = slices.DeleteFunc(s.devices, func(other *stored) bool { return other == d })
		s.removed = append(s.removed, Removed{d.ID, d.PublicKey, time.Now().UnixMilli()})
		s.removed = slices.Delete(s.removed, 0, max(0, len(s.removed)-most))
	}
	s.mu.Unlock()
	if d != nil {
		s.save()
	}
	return d != nil
}

// ForgetRemoved empties the list of removed devices, as when the host gets a new identity.
func (s *Store) ForgetRemoved() {
	s.mu.Lock()
	s.removed = nil
	s.mu.Unlock()
	s.save()
}

// change lets a device be changed, and tells whether it is there and was.
func (s *Store) change(id string, change func(*stored) bool) bool {
	s.mu.Lock()
	d := s.find(id)
	changed := d != nil && change(d)
	s.mu.Unlock()
	if changed {
		s.file.Changed()
	}
	return changed
}

// Rename gives a device another name.
func (s *Store) Rename(id, name string) bool {
	ok := protocol.IsName(name) && s.change(id, func(d *stored) bool { d.Name = name; return true })
	if ok {
		s.file.Flush()
	}
	return ok
}

// Connected notes that a session of the device opens or ends now.
func (s *Store) Connected(id string) {
	now := time.Now().UnixMilli()
	s.change(id, func(d *stored) bool { d.LastConnectedAt = &now; return true })
}

// Said notes the account and the system that the hello of a device named, and tells whether the
// system is another than before. An empty platform is for a hello that is not looked at further.
func (s *Store) Said(id string, account *string, platform string) (updated bool) {
	s.change(id, func(d *stored) bool {
		same := account == d.Account || account != nil && d.Account != nil && *account == *d.Account
		updated = protocol.IsField(platform) && platform != d.Platform
		if d.Account = account; updated {
			d.Platform = platform
		}
		return updated || !same
	})
	return updated
}

// Push is what the device set for its notifications; missing when it set none.
func (s *Store) Push(id string) js.Value {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.find(id); d != nil {
		return d.Push
	}
	return nil
}

// SetPush keeps a device's notifications, or forgets them when push is missing. It does not wait for
// them to be written, as Flush does.
func (s *Store) SetPush(id string, push js.Value) bool {
	return s.change(id, func(d *stored) bool { d.Push = push; return true })
}

// Flush writes what is not written yet.
func (s *Store) Flush() { s.file.Flush() }
