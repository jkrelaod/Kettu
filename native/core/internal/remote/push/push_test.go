package push

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/v2"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/vectors"
)

type samples struct {
	Keys struct {
		HostSeed, HostID                                       string
		DevicePrivateKey, DevicePublicKey, EphemeralPrivateKey string
	}
	Tags   map[string]string
	Sealed []struct {
		Name                   string
		Content                js.Value
		Body, Envelope, Signed string
	}
	Request struct {
		Origin, ID, AccessToken, Body, Signature string
	}
	Targets, Choices struct{ Valid, Invalid []js.Value }
}

func read(t *testing.T) *samples {
	s := &samples{}
	vectors.Read(t, "push", s)
	return s
}

func raw(t *testing.T, text string) []byte {
	t.Helper()
	b, ok := relay.Decode(text)
	if !ok {
		t.Fatalf("%q is not base64url", text)
	}
	return b
}

func TestEnvelopes(t *testing.T) {
	s := read(t)
	host := ed25519.NewKeyFromSeed(raw(t, s.Keys.HostSeed))
	device, err := ecdh.X25519().NewPublicKey(raw(t, s.Keys.DevicePublicKey))
	once, err2 := ecdh.X25519().NewPrivateKey(raw(t, s.Keys.EphemeralPrivateKey))
	if err != nil || err2 != nil || len(s.Sealed) == 0 {
		t.Fatal(err, err2, len(s.Sealed))
	}
	for _, sample := range s.Sealed {
		envelope, err := seal(host, device, once, []byte(sample.Body))
		if err != nil || relay.Encode(envelope) != sample.Envelope {
			t.Errorf("%s: another envelope: %v", sample.Name, err)
		}
		// The same content, read into an event and written again.
		said := letter{}
		if err := json.Unmarshal(sample.Content, &said); err != nil {
			t.Errorf("%s: %v", sample.Name, err)
		}
		var want, got any
		text, _ := json.Marshal(said)
		json.Unmarshal(text, &got)
		json.Unmarshal(sample.Content, &want)
		if js.Stringify(want) != js.Stringify(got) {
			t.Errorf("%s: wrote %s", sample.Name, text)
		}
	}
	for subject, tag := range s.Tags {
		if got := Tag(device.Bytes(), s.Keys.HostID, subject); got != tag {
			t.Errorf("the tag of %s is %s", subject, got)
		}
	}
	h := &Host{ID: s.Keys.HostID, Key: host}
	headers := h.headers(s.Request.Origin, s.Request.AccessToken, s.Request.Body)
	if headers[1] != "Bearer "+s.Request.AccessToken || headers[7] != s.Request.Signature {
		t.Error("another signature of a request:", headers)
	}
}

func TestSettings(t *testing.T) {
	s := read(t)
	for _, value := range s.Targets.Valid {
		if target := readTarget(value); target == nil || !same(target, value) {
			t.Errorf("read %s as %s", value, js.Stringify(target))
		}
	}
	for _, value := range s.Targets.Invalid {
		if readTarget(value) != nil {
			t.Errorf("took the target %s", value)
		}
	}
	for _, value := range s.Choices.Valid {
		if _, ok := Default.over(value); !ok {
			t.Errorf("refused the choices %s", value)
		}
	}
	for _, value := range s.Choices.Invalid {
		if _, ok := Default.over(value); ok {
			t.Errorf("took the choices %s", value)
		}
	}
}

func same(got any, want js.Value) bool {
	var a, b any
	json.Unmarshal([]byte(js.Stringify(got)), &a)
	json.Unmarshal(want, &b)
	return js.Stringify(a) == js.Stringify(b)
}

// The notes the host keeps about its cards never come from a device, and stay only with their card.
func TestNotesAreTheHosts(t *testing.T) {
	a, b := strings.Repeat("a1", 32), strings.Repeat("b2", 32)
	update := ReadUpdate(js.Value(`{"target":{"apns":{"token":"` + a + `","environment":"sandbox"},"activity":{"follows":[
		{"token":"` + b + `","subject":{"kind":"session","sessionId":"s1"}},{"token":"no"},{"token":"` + b + `","subject":{"kind":"bot","botId":"b"}}]}},
		"followEnds":[{"token":"` + b + `","subject":{"kind":"session","sessionId":"s1"},"endAt":5}]}`))
	d := update.Of(nil, nil)
	if len(d.Target.Cards.Follows) != 1 || d.Ends != nil {
		t.Fatalf("took %s", js.Stringify(d))
	}
	follow := d.Target.Cards.Follows[0]
	d = d.Noting(follow, nil)
	d = d.Noting(follow, &End{follow.Token, follow.Subject, 5, "done"})
	if len(d.Ends) != 1 || d.Active != nil {
		t.Errorf("noted %s", js.Stringify(d))
	}
	if again := Read(js.Value(js.Stringify(d))); js.Stringify(again) != js.Stringify(d) {
		t.Errorf("read back %s", js.Stringify(again))
	}
	if gone := d.At(d.Target.Without(b)); gone.Ends != nil || gone.Target.Cards.Follows != nil {
		t.Errorf("kept %s", js.Stringify(gone))
	}
}

// An answer that allows something goes only with the whole of what it allows.
func TestNothingIsAllowedUnseen(t *testing.T) {
	e := Event{Title: "T", Body: strings.Repeat("x", 401), Kind: Permission, SessionID: "s", RequestID: "r",
		Actions: &Actions{Allow: Answer{"a", "Allow"}}, Quick: &QuickPicks{Target: "permission", Items: []Quick{{"a", "Allow", "allow"}}}}
	for version := range e.alert(true) {
		if version.Actions != nil || version.Quick != nil {
			t.Error("a cut notification offers to allow it")
		}
	}
	e.Kind, e.Body = Waiting, strings.Repeat("x", 141)
	first := true
	for version := range e.card(true, false) {
		if whole := version.Body == e.Body; whole != (version.Actions != nil) || whole != (version.Quick != nil) || first && !whole {
			t.Errorf("the body has %d letters, and the answers are there: %v", len(version.Body), version.Actions != nil)
		}
		first = false
	}
	e.Body = "short"
	request := e
	request.Kind = Permission
	for _, version := range slices.Concat(slices.Collect(request.alert(false)), slices.Collect(e.card(false, false))) {
		if version.Actions != nil || version.Quick != nil || version.Title != "" || version.Body != "" {
			t.Errorf("it shows %s without details", js.Stringify(version))
		}
	}
}

func TestEnvelopesFit(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	device, _ := ecdh.X25519().GenerateKey(rand.Reader)
	h := &Host{ID: "host", Name: "Studio", Key: key}
	to := Reader{Key: device.PublicKey().Bytes(), Card: device.PublicKey().Bytes(), Details: true}
	long := strings.Repeat("字", 400)
	e := Event{Title: long, Body: long, Kind: TurnEnded, SessionID: "s", Parts: &Parts{Kind: TurnEnded, Session: long, Reply: long}}
	if p := h.Alert(to, e, "s", 1, 600e9); p == nil || len(p.Sealed) > maxSealed || len(p.Sealed) < maxSealed/2 || p.TTL != 600 {
		t.Errorf("the push is %+v", p)
	}
	e.InboxItemID = strings.Repeat("x", 3000)
	if p := h.Alert(to, e, "s", 1, 600e9); p != nil {
		t.Error("something too long was sent")
	}
}

// The example of RFC 8291.
func TestEncryption(t *testing.T) {
	const wanted = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	once, err := ecdh.P256().NewPrivateKey(raw(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := encrypt(raw(t, "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24"),
		public("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"),
		raw(t, "BTBZMqHH6r4Tts7J_aSIgg"), once, raw(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil || relay.Encode(body) != wanted {
		t.Errorf("wrote %s, %v", relay.Encode(body), err)
	}
}

func subscription(t *testing.T, endpoint string) (js.Value, *ecdh.PrivateKey) {
	t.Helper()
	browser, _ := ecdh.P256().GenerateKey(rand.Reader)
	pair, _ := ecdh.P256().GenerateKey(rand.Reader)
	return js.Value(js.Stringify(map[string]any{
		"endpoint": endpoint, "p256dh": relay.Encode(browser.PublicKey().Bytes()), "auth": relay.Encode(make([]byte, 16)),
		"vapid": map[string]string{"publicKey": relay.Encode(pair.PublicKey().Bytes()), "privateKey": relay.Encode(pair.Bytes())},
	})), browser
}

func TestBrowsersAreAtTheirPushServices(t *testing.T) {
	for endpoint, ok := range map[string]bool{
		"https://fcm.googleapis.com/fcm/send/abc": true, "https://web.push.apple.com:443/x": true,
		"https://wns2-by3p.notify.windows.com/w/?token=x": true, "https://FCM.googleapis.com/x": true,
		"http://fcm.googleapis.com/x": false, "https://fcm.googleapis.com:8443/x": false, "https://example.com/x": false,
		"https://fcm.googleapis.com.example.com/x": false, "https://evilfcm.googleapis.com.": false, "https://a@fcm.googleapis.com/x": false,
		"https://127.0.0.1/fcm.googleapis.com": false, `https://example.com\.fcm.googleapis.com/`: false, "https://example.com#.fcm.googleapis.com": false,
		"https://fcm.googleapis.com/" + strings.Repeat("x", 2048): false,
	} {
		value, _ := subscription(t, endpoint)
		if got := readSubscription(value) != nil; got != ok {
			t.Errorf("%s: %v", endpoint, got)
		}
	}
}

func TestSubscriptionsAreSafe(t *testing.T) {
	value, browser := subscription(t, "https://fcm.googleapis.com/fcm/send/abc")
	given := ReadUpdate(js.Value(`{"web":` + string(value) + `}`)).Web
	if given == nil || !given.Usable() {
		t.Fatal("refused a subscription")
	}
	other, _ := subscription(t, given.Endpoint)
	mixed := *readSubscription(other)
	if mixed.private = given.private; mixed.Usable() {
		t.Error("took a private key that is of another pair")
	}
	safe := NewSafe(make([]byte, 32))
	kept := safe.Keep("device", given)
	if text := js.Stringify(kept); strings.Contains(text, relay.Encode(given.private)) || readKept(js.Value(text)) == nil {
		t.Error("stored", text)
	}
	moved := *kept
	moved.Endpoint += "d"
	if !safe.Opens("device", kept) || safe.Opens("other", kept) || safe.Opens("device", &moved) || NewSafe([]byte("x")).Opens("device", kept) {
		t.Error("the secrets open for another device, endpoint or host, or not at all")
	}

	public, key, _ := ed25519.GenerateKey(rand.Reader)
	h := &Host{ID: "host", Name: "Studio", Key: key}
	request := h.Web(safe, "device", make([]byte, 32), kept, Event{Title: "Done", Kind: TurnEnded, SessionID: "s"}, "s", true)
	checkVapid(t, request.Headers[1], kept)
	// As the browser opens it.
	body := []byte(request.Body)
	server, err := ecdh.P256().NewPublicKey(body[21:headSize])
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := browser.ECDH(server)
	secret, _ := hkdf.Key(sha256.New, shared, given.auth, "WebPush: info\x00"+string(browser.PublicKey().Bytes())+string(body[21:headSize]), 32)
	opening, _ := hkdf.Key(sha256.New, secret, body[:16], "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, secret, body[:16], "Content-Encoding: nonce\x00", 12)
	text, err := gcm(opening).Open(nil, nonce, body[headSize:], nil)
	if err != nil || text[len(text)-1] != 2 || !bytes.HasPrefix(text, []byte("1.")) {
		t.Fatalf("opened %q, %v", text, err)
	}
	content := text[89 : len(text)-1]
	signed := slices.Concat([]byte("kettu-web-push/1\n"), browser.PublicKey().Bytes(), content)
	if !ed25519.Verify(public, signed, raw(t, string(text[2:88]))) || !bytes.Contains(content, []byte(`"title":"Done"`)) {
		t.Errorf("the host did not sign %s", content)
	}
}

func checkVapid(t *testing.T, header string, kept *Kept) {
	t.Helper()
	token, key, _ := strings.Cut(strings.TrimPrefix(header, "vapid t="), ", k=")
	parts := strings.Split(token, ".")
	signature := raw(t, parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	point, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw(t, key))
	if err != nil || key != kept.VapidKey ||
		!ecdsa.Verify(point, sum[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		t.Error("the token is not signed with the browser's key")
	}
	if claims := string(raw(t, parts[1])); !strings.Contains(claims, `"aud":"https://fcm.googleapis.com"`) {
		t.Error("the token says", claims)
	}
}
