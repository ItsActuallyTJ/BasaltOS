package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDefaultGateway(t *testing.T) {
	table := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"wlx1\t00000000\t0104A8C0\t0003\t0\t0\t3072\t00000000\t0\t0\t0\n" +
		"wlan0\t00000000\t0156A8C0\t0003\t0\t0\t2048\t00000000\t0\t0\t0\n" +
		"wlan0\t0004A8C0\t00000000\t0001\t0\t0\t2048\t00FCFFFF\t0\t0\t0\n"
	if g := defaultGateway(table); !g.Equal(net.ParseIP("192.168.86.1")) {
		t.Errorf("got %v, want the route with the lowest metric, 192.168.86.1", g)
	}
	if g := defaultGateway("Iface\tDestination\n"); g != nil {
		t.Errorf("no default route gave %v", g)
	}
}

func TestNatpmpMessages(t *testing.T) {
	req := natpmpMapRequest(25565, false, time.Hour)
	want := []byte{0, 2, 0, 0, 0x63, 0xdd, 0x63, 0xdd, 0, 0, 0x0e, 0x10}
	if !bytes.Equal(req, want) {
		t.Errorf("request %x, want %x", req, want)
	}
	ok := []byte{0, 130, 0, 0, 0, 0, 0, 9, 0x63, 0xdd, 0x63, 0xdd, 0, 0, 0x0e, 0x10}
	if _, err := natpmpReply(ok, 130, 16); err != nil {
		t.Error(err)
	}
	refused := append([]byte{}, ok...)
	refused[3] = 2
	if _, err := natpmpReply(refused, 130, 16); err == nil || err.Error() != "not allowed" {
		t.Errorf("got %v", err)
	}
	if _, err := natpmpReply(ok[:8], 130, 16); err == nil {
		t.Error("a short answer was accepted")
	}
}

func TestSSDPLocation(t *testing.T) {
	gw := net.ParseIP("192.168.4.1")
	answer := func(loc string) []byte {
		return []byte("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=120\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:1\r\nLOCATION: " + loc + "\r\n\r\n")
	}
	if u := ssdpLocation(answer("http://192.168.4.1:5000/rootDesc.xml"), gw); u == nil || u.Path != "/rootDesc.xml" {
		t.Errorf("got %v", u)
	}
	for _, bad := range []string{"http://192.168.4.23:5000/rootDesc.xml", "https://192.168.4.1/x.xml", "http://example.com/x.xml", "file:///etc/passwd"} {
		if u := ssdpLocation(answer(bad), gw); u != nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

const routerDescription = `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
 <device><deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType>
  <serviceList><service><serviceType>urn:schemas-upnp-org:service:Layer3Forwarding:1</serviceType><controlURL>/ctl/L3F</controlURL></service></serviceList>
  <deviceList><device><deviceType>urn:schemas-upnp-org:device:WANDevice:1</deviceType>
   <deviceList><device><deviceType>urn:schemas-upnp-org:device:WANConnectionDevice:1</deviceType>
    <serviceList><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/ctl/IPConn</controlURL></service></serviceList>
   </device></deviceList>
  </device></deviceList>
 </device>
</root>`

func TestUPnPDescription(t *testing.T) {
	gw := net.ParseIP("192.168.4.1")
	loc, _ := url.Parse("http://192.168.4.1:5000/rootDesc.xml")
	u, err := parseDescription(strings.NewReader(routerDescription), loc, gw)
	if err != nil {
		t.Fatal(err)
	}
	if u.control != "http://192.168.4.1:5000/ctl/IPConn" || u.service != "urn:schemas-upnp-org:service:WANIPConnection:1" {
		t.Errorf("got %s %s", u.control, u.service)
	}
	elsewhere := strings.Replace(routerDescription, "<controlURL>/ctl/IPConn", "<controlURL>http://192.168.4.66/ctl", 1)
	if _, err := parseDescription(strings.NewReader(elsewhere), loc, gw); err == nil {
		t.Error("a control address on another device was accepted")
	}
	none := strings.Replace(routerDescription, "WANIPConnection", "Something", 1)
	if _, err := parseDescription(strings.NewReader(none), loc, gw); err == nil {
		t.Error("a router without port forwarding was accepted")
	}
}

// fakeUPnP answers SOAP requests like a router, without a network.
type fakeUPnP struct {
	seen  []string // action and body of each request
	fault map[string][]int
}

func (f *fakeUPnP) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	action := r.Header.Get("SOAPAction")
	f.seen = append(f.seen, action+" "+string(b))
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	for name, codes := range f.fault {
		if strings.Contains(action, "#"+name) && len(codes) > 0 {
			code := codes[0]
			f.fault[name] = codes[1:]
			return reply(500, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>`+
				strconv.Itoa(code)+`</errorCode><errorDescription>Refused</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`)
		}
	}
	if strings.Contains(action, "#GetExternalIPAddress") {
		return reply(200, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetExternalIPAddressResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1"><NewExternalIPAddress>203.0.113.7</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>`)
	}
	return reply(200, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body/></s:Envelope>`)
}

func fakeRouterUPnP(f *fakeUPnP) *upnp {
	return &upnp{gw: net.ParseIP("192.168.4.1"), me: net.ParseIP("192.168.4.60"), control: "http://192.168.4.1:5000/ctl/IPConn",
		service: "urn:schemas-upnp-org:service:WANIPConnection:1", client: &http.Client{Transport: f}}
}

func TestUPnPRequests(t *testing.T) {
	f := &fakeUPnP{}
	u := fakeRouterUPnP(f)
	if _, err := u.add(25565, false, "BasaltOS <Friday & co>"); err != nil {
		t.Fatal(err)
	}
	got := f.seen[0]
	for _, want := range []string{`"urn:schemas-upnp-org:service:WANIPConnection:1#AddPortMapping"`, "<NewExternalPort>25565</NewExternalPort>",
		"<NewInternalClient>192.168.4.60</NewInternalClient>", "<NewProtocol>TCP</NewProtocol>", "<NewLeaseDuration>3600</NewLeaseDuration>",
		"BasaltOS &lt;Friday &amp; co&gt;"} {
		if !strings.Contains(got, want) {
			t.Errorf("request lacks %s:\n%s", want, got)
		}
	}
	if ip, err := u.externalIP(); err != nil || ip.String() != "203.0.113.7" {
		t.Errorf("got %v %v", ip, err)
	}

	// A router that only keeps permanent forwards gets one without a lease.
	f = &fakeUPnP{fault: map[string][]int{"AddPortMapping": {725}}}
	if _, err := fakeRouterUPnP(f).add(25565, false, "x"); err != nil || !strings.Contains(f.seen[1], "<NewLeaseDuration>0</NewLeaseDuration>") {
		t.Errorf("got %v, requests %v", err, f.seen)
	}
	// Another device already has the port.
	f = &fakeUPnP{fault: map[string][]int{"AddPortMapping": {718}}}
	if _, err := fakeRouterUPnP(f).add(25565, false, "x"); !errors.Is(err, errPortTaken) {
		t.Errorf("got %v", err)
	}
	f = &fakeUPnP{fault: map[string][]int{"AddPortMapping": {606}}}
	if _, err := fakeRouterUPnP(f).add(25565, false, "x"); err == nil || err.Error() != "Refused" {
		t.Errorf("got %v", err)
	}
}

// fakeRouter stands in for NAT-PMP or UPnP in the loop's tests.
type fakeRouter struct {
	ext    string
	taken  bool
	added  []int
	gone   []int
	udp    []int // added over UDP
	udpBad bool
	failed bool
}

func (r *fakeRouter) externalIP() (net.IP, error) { return net.ParseIP(r.ext), nil }
func (r *fakeRouter) local() net.IP               { return net.ParseIP("192.168.4.60") }
func (r *fakeRouter) remove(port int, udp bool) error {
	if udp {
		port = -port
	}
	r.gone = append(r.gone, port)
	return nil
}
func (r *fakeRouter) add(port int, udp bool, _ string) (time.Duration, error) {
	if udp {
		if r.udpBad {
			return 0, errors.New("no UDP")
		}
		r.udp = append(r.udp, port)
		return time.Hour, nil
	}
	if r.taken {
		return 0, errPortTaken
	}
	if r.failed {
		return 0, errors.New("broken")
	}
	r.added = append(r.added, port)
	return time.Hour, nil
}

func TestPortmapLoop(t *testing.T) {
	want := map[string]wantedForward{}
	r := &fakeRouter{ext: "203.0.113.7"}
	looks := 0
	p := newPortmap(func() map[string]wantedForward { return want })
	p.discover = func() (router, error) { looks++; return r, nil }
	now := time.Unix(1e9, 0)

	p.step(now)
	if p.view("a") != nil || len(r.added) != 0 {
		t.Fatal("forwarded a port nobody asked for")
	}
	want["a"] = wantedForward{port: 25566, name: "Friday"}
	p.step(now)
	if v := p.view("a"); v == nil || v.Address != "203.0.113.7:25566" || v.Problem != "" {
		t.Fatalf("got %+v", v)
	}
	p.step(now.Add(10 * time.Minute))
	if len(r.added) != 1 {
		t.Errorf("asked again too soon: %v", r.added)
	}
	p.step(now.Add(31 * time.Minute))
	if len(r.added) != 2 {
		t.Errorf("not renewed at half the lease: %v", r.added)
	}
	if looks != 1 {
		t.Errorf("looked for the router %d times", looks)
	}
	delete(want, "a") // stopped, or switched off
	p.step(now.Add(32 * time.Minute))
	if p.view("a") != nil || len(r.gone) != 1 || r.gone[0] != 25566 {
		t.Errorf("forward not removed: %v", r.gone)
	}

	// The port changed in the settings: the old forward goes, the new one comes.
	want["b"] = wantedForward{port: 25565, name: "B"}
	p.step(now.Add(40 * time.Minute))
	want["b"] = wantedForward{port: 25570, name: "B"}
	p.step(now.Add(41 * time.Minute))
	if r.gone[len(r.gone)-1] != 25565 || r.added[len(r.added)-1] != 25570 {
		t.Errorf("removed %v, added %v", r.gone, r.added)
	}
	p.removeAll()
	if r.gone[len(r.gone)-1] != 25570 || p.view("b") != nil {
		t.Errorf("not removed at shutdown: %v", r.gone)
	}
}

// A forward the router accepted is still removed when the server stops, even
// if renewing it failed in between.
func TestPortmapRemovesAfterFailedRenewal(t *testing.T) {
	want := map[string]wantedForward{"a": {port: 25565, name: "A"}}
	r := &fakeRouter{ext: "203.0.113.7"}
	p := newPortmap(func() map[string]wantedForward { return want })
	p.discover = func() (router, error) { return r, nil }
	now := time.Unix(1e9, 0)
	p.step(now)
	r.failed = true
	p.step(now.Add(31 * time.Minute))
	if v := p.view("a"); v == nil || v.Problem == "" {
		t.Fatalf("renewal didn't fail: %+v", v)
	}
	delete(want, "a")
	p.step(now.Add(32 * time.Minute))
	if len(r.gone) != 1 || r.gone[0] != 25565 {
		t.Errorf("forward left on the router: removed %v", r.gone)
	}
}

func TestPortmapProblems(t *testing.T) {
	want := map[string]wantedForward{"a": {port: 25565, name: "A"}}
	check := func(r *fakeRouter, contains string) {
		t.Helper()
		p := newPortmap(func() map[string]wantedForward { return want })
		p.discover = func() (router, error) {
			if r == nil {
				return nil, errors.New("nothing answered")
			}
			return r, nil
		}
		p.step(time.Unix(1e9, 0))
		v := p.view("a")
		if v == nil || v.Address != "" || !strings.Contains(v.Problem, contains) {
			t.Errorf("want a problem about %q, got %+v", contains, v)
		}
	}
	check(nil, "Turn on UPnP or NAT-PMP")
	check(&fakeRouter{ext: "192.168.86.20"}, "connected through another router, which gave it the address 192.168.86.20")
	check(&fakeRouter{ext: "100.72.1.9"}, "shares one public address among many homes")
	check(&fakeRouter{ext: "203.0.113.7", taken: true}, "already forwards port 25565 to another device")
	check(&fakeRouter{ext: "203.0.113.7", failed: true}, "refused to forward port 25565 (broken). Forward it to 192.168.4.60 by hand")

	// After no answer, it waits a minute before asking the network again.
	looks := 0
	p := newPortmap(func() map[string]wantedForward { return want })
	p.discover = func() (router, error) { looks++; return nil, errors.New("no") }
	now := time.Unix(1e9, 0)
	p.step(now)
	p.step(now.Add(30 * time.Second))
	p.step(now.Add(61 * time.Second))
	if looks != 2 {
		t.Errorf("looked %d times, want 2", looks)
	}
}

// A server Bedrock players can join is forwarded over UDP too, on the same
// number, and a router that won't do UDP still leaves Java players a way in.
func TestPortmapBedrock(t *testing.T) {
	want := map[string]wantedForward{"a": {port: 25565, name: "A", udp: true}}
	r := &fakeRouter{ext: "203.0.113.7"}
	p := newPortmap(func() map[string]wantedForward { return want })
	p.discover = func() (router, error) { return r, nil }
	now := time.Unix(1e9, 0)
	p.step(now)
	if v := p.view("a"); len(r.udp) != 1 || r.udp[0] != 25565 || len(r.added) != 1 || v.Address != "203.0.113.7" || v.Problem != "" {
		t.Fatalf("tcp %v udp %v view %+v", r.added, r.udp, v)
	}
	// Bedrock switched off: both go, then only TCP comes back.
	want["a"] = wantedForward{port: 25565, name: "A"}
	p.step(now.Add(time.Second))
	if len(r.gone) != 2 || r.gone[0]+r.gone[1] != 0 || len(r.udp) != 1 || len(r.added) != 2 {
		t.Errorf("gone %v udp %v tcp %v", r.gone, r.udp, r.added)
	}
	r2 := &fakeRouter{ext: "203.0.113.7", udpBad: true}
	p2 := newPortmap(func() map[string]wantedForward {
		return map[string]wantedForward{"a": {port: 25565, name: "A", udp: true}}
	})
	p2.discover = func() (router, error) { return r2, nil }
	p2.step(now)
	if v := p2.view("a"); v.Address == "" || !strings.Contains(v.Problem, "Bedrock players can't join from outside") {
		t.Errorf("udp refused: %+v", v)
	}
	if req := natpmpMapRequest(19132, true, time.Hour); req[1] != 1 {
		t.Errorf("NAT-PMP asked for opcode %d, want 1 (UDP)", req[1])
	}
}
