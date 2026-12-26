package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// RFC 6238's own test: the 20-byte ASCII secret at two moments.
func TestTOTPMatchesTheStandard(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // "12345678901234567890"
	if got := totpAt(secret, 59/30); got != "287082" {
		t.Errorf("got %s", got)
	}
	if got := totpAt(secret, 1111111109/30); got != "081804" {
		t.Errorf("got %s", got)
	}
	now := time.Unix(1111111109, 0)
	if totpMatch(secret, "081804", now) == 0 || totpMatch(secret, "081804", now.Add(20*time.Second)) == 0 {
		t.Error("a current code, or one a step old, didn't match")
	}
	if totpMatch(secret, "081804", now.Add(2*time.Minute)) != 0 || totpMatch(secret, "81804", now) != 0 {
		t.Error("an old or short code matched")
	}
	if u := totpURI("ABC", strings.Repeat("語", 32)); u != "otpauth://totp/BasaltOS?issuer=BasaltOS&secret=ABC" {
		t.Errorf("a long name made %s", u)
	}
}

func nowCode(secret string) string { return totpAt(secret, time.Now().Unix()/30) }

// turnOn sets up two-step sign-in for the signed-in person and returns the
// secret and recovery codes.
func turnOn(t *testing.T, h http.Handler, ck *http.Cookie, password string) (string, []string) {
	t.Helper()
	w := call(h, "POST", "/api/account/two-factor/begin", `{"current":"wrong"}`, ck)
	if w.Code != 400 {
		t.Fatalf("began with a wrong password: %d", w.Code)
	}
	w = call(h, "POST", "/api/account/two-factor/begin", `{"current":"`+password+`"}`, ck)
	var b struct {
		Secret, URI string
		QR          []string
	}
	json.Unmarshal(w.Body.Bytes(), &b)
	if w.Code != 200 || len(b.Secret) != 32 || !strings.Contains(b.URI, "secret="+b.Secret) || len(b.QR) < 21 {
		t.Fatalf("begin: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/account/two-factor/confirm", `{"code":"000000"}`, ck); w.Code != 400 && nowCode(b.Secret) != "000000" {
		t.Errorf("a wrong code turned it on: %d", w.Code)
	}
	w = call(h, "POST", "/api/account/two-factor/confirm", `{"code":"`+nowCode(b.Secret)+`"}`, ck)
	var c struct{ Recovery []string }
	json.Unmarshal(w.Body.Bytes(), &c)
	if w.Code != 200 || len(c.Recovery) != 10 || len(c.Recovery[0]) != 11 {
		t.Fatalf("confirm: %d %s", w.Code, w.Body)
	}
	return b.Secret, c.Recovery
}

func TestTwoStepSignIn(t *testing.T) {
	a, h, owner := peopleRig(t)
	secret, recovery := turnOn(t, h, owner, "longenough1")

	set := a.store.view()
	tf := set.People[0].TwoFactor
	if tf == nil || tf.Secret != secret || len(tf.Recovery) != 10 || strings.Contains(strings.Join(tf.Recovery, ""), recovery[0]) {
		t.Fatalf("saved as %+v", tf)
	}
	if w := call(h, "GET", "/api/session", "", owner); !strings.Contains(w.Body.String(), `"twoFactor":true`) {
		t.Errorf("session doesn't say it's on: %s", w.Body)
	}

	login := func(body string) (int, string) {
		w := call(h, "POST", "/api/login", body)
		if w.Code == 200 && len(w.Result().Cookies()) == 0 {
			t.Error("signed in without a cookie")
		}
		return w.Code, w.Body.String()
	}
	// The right password alone asks for a code and gives no session.
	if code, body := login(`{"password":"longenough1"}`); code != 403 || !strings.Contains(body, "needCode") {
		t.Errorf("password alone: %d %s", code, body)
	}
	// A wrong password never mentions a code.
	if code, body := login(`{"password":"wrongpass11","code":"123456"}`); code != 403 || strings.Contains(body, "needCode") {
		t.Errorf("wrong password: %d %s", code, body)
	}
	// The code from the app works, but only once: a step already used is refused.
	a.auth.codes.last = map[string]int64{} // the step used to turn it on
	c := nowCode(secret)
	if code, body := login(`{"password":"longenough1","code":"` + c + `"}`); code != 200 {
		t.Fatalf("right code: %d %s", code, body)
	}
	if code, _ := login(`{"password":"longenough1","code":"` + c + `"}`); code != 403 {
		t.Errorf("the same code worked twice: %d", code)
	}
	// A recovery code works once, typed any way.
	if code, body := login(`{"password":"longenough1","code":" ` + strings.ToLower(recovery[3]) + ` "}`); code != 200 {
		t.Fatalf("recovery code: %d %s", code, body)
	}
	if code, _ := login(`{"password":"longenough1","code":"` + recovery[3] + `"}`); code != 403 {
		t.Errorf("a recovery code worked twice: %d", code)
	}
	if n := len(a.store.view().People[0].TwoFactor.Recovery); n != 9 {
		t.Errorf("%d recovery codes left", n)
	}
}

// Wrong codes from many addresses add up for the person, and a right
// password doesn't wipe the count of wrong codes from one address.
func TestWrongCodesAreLimited(t *testing.T) {
	a, h, owner := peopleRig(t)
	secret, _ := turnOn(t, h, owner, "longenough1")
	wrong := "000000"
	if nowCode(secret) == wrong {
		wrong = "000001"
	}
	locked := false
	for i := range 8 {
		w := call(h, "POST", "/api/login", `{"password":"longenough1","code":"`+wrong+`"}`)
		if w.Code == 429 {
			locked = i >= maxFailures-1
			break
		}
	}
	if !locked {
		t.Error("wrong codes with the right password were never locked out")
	}
	a.auth.failures = map[string]*failure{} // as if from other addresses
	for range maxCodeMisses {
		a.auth.failures = map[string]*failure{}
		call(h, "POST", "/api/login", `{"password":"longenough1","code":"`+wrong+`"}`)
	}
	a.auth.failures = map[string]*failure{}
	a.auth.codes.last = map[string]int64{}
	w := call(h, "POST", "/api/login", `{"password":"longenough1","code":"`+nowCode(secret)+`"}`)
	if w.Code == 200 || !strings.Contains(w.Body.String(), "Wait 5 minutes") {
		t.Errorf("the person's pause didn't hold: %d %s", w.Code, w.Body)
	}
}

func TestTurningTwoStepOff(t *testing.T) {
	a, h, owner := peopleRig(t)
	sam := invitePerson(t, h, owner, "Sam", `{"role":"admin","servers":["s"]}`)
	secret, _ := turnOn(t, h, sam, "anotherpass1")
	samID := ""
	for _, u := range a.store.view().People {
		if u.Name == "Sam" {
			samID = u.ID
		}
	}
	// New recovery codes need the password and a code.
	a.auth.codes.last = map[string]int64{}
	if w := call(h, "POST", "/api/account/two-factor/recovery", `{"current":"anotherpass1"}`, sam); w.Code != 400 {
		t.Errorf("new codes without a code: %d", w.Code)
	}
	w := call(h, "POST", "/api/account/two-factor/recovery", `{"current":"anotherpass1","code":"`+nowCode(secret)+`"}`, sam)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "recovery") {
		t.Errorf("new codes: %d %s", w.Code, w.Body)
	}
	// Only an owner turns it off for someone else.
	if w := call(h, "DELETE", "/api/people/"+samID+"/two-factor", "", sam); w.Code != 403 {
		t.Errorf("an admin turned off two-step sign-in: %d", w.Code)
	}
	if w := call(h, "DELETE", "/api/people/"+samID+"/two-factor", "", owner); w.Code != 200 {
		t.Errorf("owner turning it off: %d %s", w.Code, w.Body)
	}
	if w := call(h, "DELETE", "/api/people/"+samID+"/two-factor", "", owner); w.Code != 409 {
		t.Errorf("turned off twice: %d", w.Code)
	}
	// And they can turn it on and off themselves.
	a.auth.codes.last = map[string]int64{}
	secret, _ = turnOn(t, h, sam, "anotherpass1")
	a.auth.codes.last = map[string]int64{}
	if w := call(h, "POST", "/api/account/two-factor/off", `{"current":"wrongpass11","code":"`+nowCode(secret)+`"}`, sam); w.Code != 409 {
		t.Errorf("off with a wrong password: %d", w.Code)
	}
	if w := call(h, "POST", "/api/account/two-factor/off", `{"current":"anotherpass1","code":"`+nowCode(secret)+`"}`, sam); w.Code != 200 {
		t.Errorf("off: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/login", `{"name":"Sam","password":"anotherpass1"}`); w.Code != 200 {
		t.Errorf("sign-in after turning it off: %d %s", w.Code, w.Body)
	}
}

// A reset from the machine's screen clears the owner's two-step sign-in, as
// they may have lost the phone too. Nobody else's changes.
func TestScreenResetClearsOwnersTwoStep(t *testing.T) {
	a, h, owner := peopleRig(t)
	sam := invitePerson(t, h, owner, "Sam", `{"role":"admin","servers":["s"]}`)
	turnOn(t, h, owner, "longenough1")
	turnOn(t, h, sam, "anotherpass1")
	a.auth.reset()
	if w := call(h, "POST", "/api/setup", `{"code":"`+a.auth.code()+`","password":"newpassword1"}`); w.Code != 200 {
		t.Fatalf("reset: %d %s", w.Code, w.Body)
	}
	for _, u := range a.store.view().People {
		if (u.Role == roleOwner) == (u.TwoFactor != nil) {
			t.Errorf("%s: two-step is %v", u.Name, u.TwoFactor != nil)
		}
	}
}
