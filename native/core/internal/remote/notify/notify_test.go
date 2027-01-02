package notify

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/push"
	"github.com/kettuai/kettu/native/core/internal/remote/reach"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/server"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

var (
	_ server.Notifications = (*Center)(nil)
	_ Connected            = (*server.Server)(nil)
	_ Net                  = (*reach.Net)(nil)
)

// world has a center with devices, and notes what is sent to them. A phone's token is one letter, 64
// times, and the letter is what it goes by here.
type world struct {
	*Center
	t    *testing.T
	keys map[string]*ecdh.PrivateKey

	mu sync.Mutex
	// front is the session a device shows, "-" for none.
	front map[string]string
	since time.Time
	sent  []string
	told  []string
	// answer is what the gateway says, 200 when it is nil.
	answer func(token string) (status int, body string)
}

func (w *world) Showing(device, session string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.front[device] == session
}
func (w *world) Foreground(device string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.front[device] != ""
}
func (w *world) Focused(string) []string        { return nil }
func (w *world) Say(_ string, message js.Value) { w.note(&w.told, string(message)) }

// as has the world be another way from now on.
func (w *world) as(change func()) { w.mu.Lock(); defer w.mu.Unlock(); change() }

func (w *world) note(list *[]string, line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	*list = append(*list, line)
}

// take gives what was sent since it was last called, each with how long after.
func (w *world) take(wait time.Duration) []string {
	w.t.Helper()
	time.Sleep(wait)
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	sent := w.sent
	w.sent, w.since = nil, time.Now()
	return sent
}

func (w *world) expect(wait time.Duration, want ...string) {
	w.t.Helper()
	if got := w.take(wait); !slices.Equal(got, want) {
		w.t.Errorf("sends\n  %s\nnot\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func (w *world) Ask(ctx context.Context, _, url, _, body string, pairs ...string) (*reach.Answer, error) {
	if url != "https://push.test"+push.Path {
		w.note(&w.sent, fmt.Sprintf("%v browser", time.Since(w.since)))
		return &reach.Answer{Status: 201}, nil
	}
	var said struct {
		Token string `json:"token"`
		Push  struct {
			Type   string `json:"type"`
			Event  string `json:"event"`
			Sealed string `json:"sealed"`
		} `json:"push"`
	}
	if err := json.Unmarshal([]byte(body), &said); err != nil {
		return nil, err
	}
	var content struct {
		Kind  string `json:"kind"`
		Phase string `json:"phase"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(w.opened(said.Push.Sealed), &content); err != nil {
		return nil, err
	}
	token := said.Token[:1]
	what := strings.Join(slices.DeleteFunc([]string{token, cmp.Or(said.Push.Event, said.Push.Type), content.Kind, content.Phase, content.Title},
		func(s string) bool { return s == "" }), " ")
	w.note(&w.sent, fmt.Sprintf("%v %s", time.Since(w.since), what))
	status := 200
	w.mu.Lock()
	answer := w.answer
	w.mu.Unlock()
	if answer != nil {
		if status, body = answer(token); status == 0 {
			return nil, errors.New("offline")
		}
	}
	return &reach.Answer{Status: status, Header: http.Header{}, Body: []byte(body)}, nil
}

// opened opens what only one of the phones can.
func (w *world) opened(sealed string) []byte {
	e, _ := relay.Decode(sealed)
	from, err := ecdh.X25519().NewPublicKey(e[1:33])
	if err != nil {
		w.t.Error(err)
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, key := range w.keys {
		shared, _ := key.ECDH(from)
		secrets, _ := hkdf.Key(sha256.New, shared, append(slices.Clone(e[1:33]), key.PublicKey().Bytes()...), "kettu-push-seal/1", 44)
		block, _ := aes.NewCipher(secrets[:32])
		sealing, _ := cipher.NewGCM(block)
		if text, err := sealing.Open(nil, secrets[32:], e[33:], e[:33]); err == nil {
			return text[64:]
		}
	}
	w.t.Error("no phone can open it")
	return nil
}

func inWorld(t *testing.T, f func(*testing.T, *world)) {
	synctest.Test(t, func(t *testing.T) {
		store, err := devices.Open(t.TempDir(), func(_, text string) { t.Log(text) })
		if err != nil {
			t.Fatal(err)
		}
		_, key, _ := ed25519.GenerateKey(nil)
		w := &world{t: t, keys: map[string]*ecdh.PrivateKey{}, front: map[string]string{}, since: time.Now()}
		w.Center = New(Options{Devices: store, Server: w, ID: "host", Key: key, HostName: func() string { return "Studio" }, Safe: push.NewSafe([]byte("identity")),
			Gateway: "https://push.test", Net: w, Texts: &texts.Texts{}, Log: func(_, text string) { w.note(&w.told, text) }, Delivered: func(string, string, any) {}})
		w.Access("access")
		f(t, w)
		w.Stop()
		store.Flush()
		synctest.Wait()
	})
}

func (w *world) device(kind string) string {
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	added, _ := w.Devices.Add(devices.Device{PublicKey: base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()), Name: "Mine", Kind: kind, Platform: "x"}, nil)
	w.as(func() { w.keys[added.ID] = key })
	return added.ID
}

func (w *world) set(id, params string) {
	w.t.Helper()
	if _, failed := w.Set(id, js.Value(params)); failed != nil {
		w.t.Fatal(failed)
	}
}

// target is that of a phone whose app has token a, and cards the rest of it.
func target(cards string) string {
	for _, token := range "bcdef" {
		cards = strings.ReplaceAll(cards, "@"+string(token), strings.Repeat(string(token), 64))
	}
	return `{"target":{"apns":{"token":"` + strings.Repeat("a", 64) + `","environment":"production"},"activity":{` + cards + `}}`
}

func (w *world) phone(cards, choices string) string {
	id := w.device("ios")
	w.set(id, target(cards)+`,"choices":{"onlyAway":false`+choices+`}}`)
	return id
}

const (
	ended   = `{"kind":"turn-ended","sessionId":"s1","title":"Tests","body":"All pass","front":{"any":false}}`
	asks    = `{"kind":"permission","sessionId":"s1","title":"Tests","body":"Run ls","front":{"any":false},"request":{"id":"r1"}}`
	waiting = `{"s1":["r1"]}`
)

// says passes on a message of the agent host, after what waits if it is a request.
func (w *world) says(message string) {
	w.t.Helper()
	if message == asks {
		w.Waiting(js.Value(waiting))
	}
	if !w.Attention(js.Value(message)) {
		w.t.Errorf("does not take %s", message)
	}
}

func TestWhoHearsWhat(t *testing.T) {
	limit := `{"kind":"plan-limit","agentId":"codex","level":"near","title":"Limit","body":"90%"}`
	for name, test := range map[string]struct {
		choices, message string
		before           func(w *world, id string)
		want             string
	}{
		"a turn that ended":         {message: ended, want: "1s a alert turn-ended Tests"},
		"a request":                 {message: asks, want: "1s a alert permission Tests"},
		"details off":               {choices: `,"details":false`, message: asks, want: "1s a alert permission"},
		"turns off":                 {choices: `,"turnEnded":false`, message: ended},
		"requests off":              {choices: `,"permission":false`, message: asks},
		"the session muted":         {choices: `,"muted":["s1"]`, message: asks},
		"another session muted":     {choices: `,"muted":["s2"]`, message: asks, want: "1s a alert permission Tests"},
		"limits, if not asked for":  {message: limit},
		"limits, if asked for":      {choices: `,"planLimits":true`, message: limit, want: "1s a alert plan-limit Limit"},
		"someone at the computer":   {choices: `,"onlyAway":true`, message: asks, before: func(w *world, _ string) { w.Present(true) }},
		"nobody at the computer":    {choices: `,"onlyAway":true`, message: asks, before: func(w *world, _ string) { w.Present(false) }, want: "1s a alert permission Tests"},
		"seen at the computer":      {message: strings.Replace(ended, `"any":false`, `"any":true,"local":true`, 1)},
		"the session on the screen": {message: asks, before: func(w *world, id string) { w.as(func() { w.front[id] = "s1" }) }},
		"the app on the screen":     {message: asks, before: func(w *world, id string) { w.as(func() { w.front[id] = "-" }) }, want: "1s a alert permission Tests"},
		"removed":                   {message: asks, before: func(w *world, id string) { w.Devices.Remove(id); w.Forget(id) }},
		"answered meanwhile":        {message: asks, before: func(w *world, _ string) { time.AfterFunc(time.Second/2, func() { w.Waiting(js.Value(`{}`)) }) }},
		"read meanwhile":            {message: ended, before: func(w *world, _ string) { time.AfterFunc(time.Second/2, func() { w.Seen("s1") }) }},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				id := w.phone("", test.choices)
				if test.before != nil {
					test.before(w, id)
				}
				w.says(test.message)
				var want []string
				if test.want != "" {
					want = []string{test.want}
				}
				w.expect(time.Minute, want...)
			})
		})
	}
}

func TestWithdraws(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.phone("", "")
		w.says(asks)
		w.says(ended)
		w.expect(2*time.Second, "1s a alert turn-ended Tests")
		w.Seen("s1")
		w.expect(time.Second, "0s a background withdraw")
		w.says(asks)
		w.expect(2*time.Second, "1s a alert permission Tests")
		w.Seen("s1")
		w.expect(time.Second)
		w.Waiting(js.Value(`{}`))
		w.expect(time.Second, "0s a background withdraw")
	})
}

func TestTellsOfWhatHappenedAtTheComputer(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.phone("", `,"onlyAway":true`)
		w.Present(true)
		w.says(strings.ReplaceAll(ended, "s1", "s2"))
		w.take(catchUp + time.Second)
		w.says(asks)
		w.says(strings.ReplaceAll(ended, "s1", "s3"))
		w.expect(time.Minute)
		w.Present(false)
		sent := w.take(time.Minute)
		slices.Sort(sent) // Both go out at the same moment.
		if !slices.Equal(sent, []string{"1s a alert permission Tests", "1s a alert turn-ended Tests"}) {
			t.Error("tells only", sent)
		}
	})
}

func TestTriesAgain(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.phone("", "")
		w.as(func() { w.answer = func(string) (int, string) { return 0, "" } })
		w.says(asks)
		heard := " a alert permission Tests"
		w.expect(time.Hour, "1s"+heard, "2s"+heard, "4s"+heard, "8s"+heard, "16s"+heard, "32s"+heard)
		if len(w.told) != 1 || !strings.HasSuffix(w.told[0], "after 6 tries: unreachable") {
			t.Error("logs", w.told)
		}
		// What was answered is not told of again.
		w.says(asks)
		w.take(1500 * time.Millisecond)
		w.as(func() { w.answer = nil })
		w.Waiting(js.Value(`{}`))
		w.expect(time.Hour, "0s a background withdraw")
	})
}

func TestForgetsTokensThatAreGone(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		id := w.phone(`"start":"@b","version":4`, "")
		w.answer = func(token string) (int, string) {
			if token == "b" {
				return 400, `{"error":"unregistered"}`
			}
			return 200, ""
		}
		w.says(asks)
		w.expect(time.Hour, "1s a alert permission Tests", "1.01s b start waiting Tests")
		set := push.Read(w.Devices.Push(id))
		if set == nil || set.Target == nil || set.Target.Cards.Start != "" {
			t.Errorf("keeps %s", w.Devices.Push(id))
		}
		w.as(func() { w.answer = func(string) (int, string) { return 410, "" } })
		w.says(ended)
		w.expect(time.Hour, "1s a alert turn-ended Tests")
		w.says(ended)
		w.expect(time.Hour)
		if set := push.Read(w.Devices.Push(id)); set.Target != nil || !set.Choices.TurnEnded {
			t.Errorf("keeps %s", w.Devices.Push(id))
		}
	})
}

func TestCard(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		id := w.phone(`"start":"@b","version":4`, `,"permission":true,"turnEnded":false`)
		running := func(body string) {
			w.Activity(js.Value(`{"running":[{"sessionId":"s1","agentId":"codex","title":"Tests","turnStartedAt":1,"body":"` + body + `"}],"error":[],"ended":[],"limit":null,"waitingMeta":{}}`))
		}
		running("")
		w.expect(time.Minute) // Only what waits for the user starts a card.
		w.says(asks)
		w.expect(time.Minute, "1s a alert permission Tests", "1.01s b start waiting Tests")
		w.says(asks)
		w.expect(time.Minute, "1s a alert permission Tests") // One card is enough.
		w.set(id, target(`"start":"@b","update":"@c","version":4`)+`}`)
		w.expect(time.Minute)
		w.Waiting(js.Value(`{}`))
		w.expect(time.Minute, "0s a background withdraw", "1.01s c update running Tests")
		for i := range 30 {
			running(fmt.Sprint(i))
			time.Sleep(time.Second)
		}
		if sent := w.take(0); len(sent) != 2 {
			t.Error("sends each step of a turn:", sent)
		}
		w.as(func() { w.front[id] = "-" })
		w.Changed()
		running("the app shows it")
		w.expect(time.Minute)
		w.as(func() { delete(w.front, id) })
		w.Activity(js.Value(`{"running":[],"error":[],"ended":[],"limit":null,"waitingMeta":{}}`))
		w.expect(time.Minute, "1.01s c end waiting")
		w.expect(24 * time.Hour)
		if set := push.Read(w.Devices.Push(id)); set.Target.Cards.Update != "" {
			t.Error("keeps the token of a card that ended")
		}
	})
}

func TestSealsCardsToTheirOwnKey(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		key, _ := ecdh.X25519().GenerateKey(rand.Reader)
		w.phone(`"start":"@b","version":4,"key":"`+relay.Encode(key.PublicKey().Bytes())+`"`, "")
		w.says(asks)
		w.expect(1005*time.Millisecond, "1s a alert permission Tests") // To that of the app.
		w.as(func() { w.keys = map[string]*ecdh.PrivateKey{"card": key} })
		w.expect(time.Minute, "5ms b start waiting Tests")
	})
}

// listing is what goes on in a session that a card follows.
func listing(running, ended string) js.Value {
	return js.Value(`{"running":[` + running + `],"error":[],"ended":[` + ended + `],"limit":null,"waitingMeta":{},"follow":{"bySession":{"s1":{}},"sessions":["s1"],"bots":{},"projects":{},"tasks":{}}}`)
}

const (
	follows = `"version":4,"follows":[{"token":"@d","subject":{"kind":"session","sessionId":"s1"}}]`
	works   = `{"sessionId":"s1","agentId":"codex","title":"Tests","turnStartedAt":1}`
)

func TestFollowsAcrossRestarts(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		id := w.phone(follows, `,"turnEnded":false`)
		restart := func() {
			w.Stop()
			w.Devices.Flush()
			w.Center = New(w.Options)
			w.Access("access")
		}
		w.Activity(listing(works, ""))
		w.expect(time.Minute, "1.01s d update follow working")
		restart()
		// Its turn ended while the host was not there.
		w.Activity(listing("", ""))
		w.expect(time.Minute, "1.01s d update follow done")
		restart()
		w.Activity(listing("", ""))
		w.expect(time.Hour, "9m1.01s d end follow done")
		if set := push.Read(w.Devices.Push(id)); len(set.Target.Cards.Follows)+len(set.Active)+len(set.Ends) != 0 {
			t.Errorf("keeps %s", w.Devices.Push(id))
		}
	})
}

func TestEndsWaitForAnAccessToken(t *testing.T) {
	begin := func(w *world) string {
		id := w.phone(follows, `,"turnEnded":false`)
		w.Activity(listing(works, ""))
		w.expect(time.Minute, "1.01s d update follow working")
		w.Access("")
		w.Activity(listing("", ""))
		w.expect(time.Hour)
		return id
	}
	inWorld(t, func(t *testing.T, w *world) {
		begin(w)
		w.Access("access")
		w.expect(time.Hour, "0s d end follow done")
	})
	inWorld(t, func(t *testing.T, w *world) {
		id := begin(w)
		time.Sleep(endsFor)
		w.Access("access")
		w.expect(time.Hour)
		if set := push.Read(w.Devices.Push(id)); len(set.Target.Cards.Follows) != 0 {
			t.Error("keeps a card that nobody can end")
		}
	})
	inWorld(t, func(t *testing.T, w *world) {
		begin(w)
		w.Account(true)
		w.Account(false)
		w.Access("access") // Of another account.
		w.expect(time.Hour)
	})
	inWorld(t, func(t *testing.T, w *world) {
		d := w.device("ios")
		w.set(d, target("")+`}`)
		for i := range mostEnds + 5 {
			w.mu.Lock()
			w.Center.mu.Lock()
			w.wait(&entry{job: &job{to: w.Center.device(d)}, key: fmt.Sprint(i), spent: true})
			w.Center.mu.Unlock()
			w.mu.Unlock()
		}
		if len(w.ends) != mostEnds || w.ends[0].key != "5" {
			t.Error("waits with", len(w.ends))
		}
	})
}

func TestBrowser(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		id := w.device("web")
		browser, _ := ecdh.P256().GenerateKey(rand.Reader)
		own, _ := ecdh.P256().GenerateKey(rand.Reader)
		subscription := fmt.Sprintf(`{"endpoint":"https://fcm.googleapis.com/fcm/send/1","p256dh":"%s","auth":"%s","vapid":{"publicKey":"%s","privateKey":"%s"}}`,
			relay.Encode(browser.PublicKey().Bytes()), relay.Encode(make([]byte, 16)), relay.Encode(own.PublicKey().Bytes()), relay.Encode(own.Bytes()))
		w.set(id, `{"web":`+subscription+`,"choices":{"onlyAway":false}}`)
		if strings.Contains(string(w.Devices.Push(id)), relay.Encode(own.Bytes())) {
			t.Error("keeps the key of a browser as it is")
		}
		w.says(asks)
		w.expect(time.Minute, "1s browser")
		// A push cannot take a notification away, so its page is told to.
		w.Waiting(js.Value(`{}`))
		w.expect(time.Minute)
		known, _ := w.Devices.Get(id)
		tag := push.Tag(known.Key(), "host", "s1")
		if want := `{"type":"notifications.withdrawn","tags":["` + tag + `"]}`; !slices.Equal(w.told, []string{want}) {
			t.Error("tells", w.told)
		}
		if state := string(w.Get(id)); !strings.Contains(state, `"withdrawn":["`+tag+`"]`) {
			t.Error("says", state)
		}
		w.as(func() { w.front[id] = "-" })
		w.says(asks)
		w.expect(time.Minute) // The page shows it itself.
	})
}

func TestTakesNothingElse(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		id := w.phone("", "")
		before := string(w.Devices.Push(id))
		for _, params := range []string{``, `1`, `{"target":{}}`, `{"target":{"apns":{"token":"x","environment":"production"},"activity":{}}}`, `{"choices":{"muted":[1]}}`,
			`{"web":{"endpoint":"https://example.com/1","p256dh":"","auth":"","vapid":{}}}`} {
			if _, failed := w.Set(id, js.Value(params)); failed == nil || failed.Code != "invalid_params" {
				t.Errorf("takes %s: %v", params, failed)
			}
		}
		if _, failed := w.Set("nobody", js.Value(`{"choices":{}}`)); failed == nil || failed.Code != "not_found" {
			t.Error("takes the choices of a device that is not paired:", failed)
		}
		if after := string(w.Devices.Push(id)); after != before {
			t.Error("keeps", after)
		}
		long := strings.Repeat("x", mostText+1)
		for _, message := range []string{``, `1`, `{"kind":"permission","title":"a","body":"b"}`, `{"kind":"other","sessionId":"s1","title":"a","body":"b"}`,
			`{"kind":"error","sessionId":"s1","title":1,"body":"b"}`, `{"kind":"error","sessionId":"s1","title":"a","body":"` + long + `"}`, `{"kind":"plan-limit","title":"a","body":"b"}`} {
			if w.Attention(js.Value(message)) {
				t.Errorf("takes %.80s", message)
			}
		}
		w.says(asks)
		for _, message := range []string{``, `[]`, `{"s1":"r1"}`, `{"s1":[1]}`, `{"s1":[""]}`} {
			w.Waiting(js.Value(message)) // What waits stays as it was.
		}
		w.expect(time.Minute, "1s a alert permission Tests")
	})
}

func TestTellsOfDevices(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.phone("", "")
		w.DeviceAsks(7, "Phone")
		w.DeviceAsks(7, "Phone")
		w.expect(time.Minute, "0s a alert device-request push.deviceRequestTitle")
		w.DeviceAnswered(6)
		w.expect(time.Minute)
		w.DeviceAnswered(7)
		w.expect(time.Minute, "0s a background withdraw")
		joined, _ := w.Devices.Get(w.device("ios"))
		w.DeviceJoined(joined)
		w.expect(time.Minute, "0s a alert device-joined push.deviceJoinedTitle")
	})
}
