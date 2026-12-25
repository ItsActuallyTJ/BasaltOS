package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// "Open to the internet": while a server with it switched on runs, BasaltOS
// asks the home router to forward the server's port to this machine, with
// NAT-PMP or UPnP, the two ways home routers accept such requests. Only the
// game port is forwarded, voice chat's too when it's added, and the web map's
// only when the person turned that on; and only while the server runs.
// Nothing outside the home network is involved.

const (
	leaseTime  = time.Hour
	retryAfter = time.Minute // after the router said no, or didn't answer
)

// router is one way of asking the router for a forward.
type router interface {
	externalIP() (net.IP, error)
	add(port int, udp bool, desc string) (time.Duration, error) // how long it lasts
	remove(port int, udp bool) error
	local() net.IP // this machine's address, as the router sees it
}

// A forward the router already gives to another device.
var errPortTaken = errors.New("port taken")

// InternetView is what the web page shows about a server's forward.
type InternetView struct {
	Address string `json:"address,omitempty"` // for players outside the home
	Problem string `json:"problem,omitempty"`
	Waiting bool   `json:"waiting,omitempty"` // still asking the router
	Notice  string `json:"notice,omitempty"`  // limits worth knowing, from the relay
	// BedrockPort is the relay's port for Bedrock players, at Address's host.
	BedrockPort int `json:"bedrockPort,omitempty"`
	// MapAddress is the web map's link for people outside, once forwarded.
	MapAddress string `json:"mapAddress,omitempty"`
}

type forward struct {
	port      int
	udp       bool      // also over UDP, for Bedrock players
	renew     time.Time // ask again from then on
	mapped    bool      // the router holds it, so remove it when done
	udpMapped bool
	address   string
	problem   string
	extra     []extraForward
	extraMap  []bool // which of extra the router holds
	mapURL    string
}

type wantedForward struct {
	port  int
	name  string
	udp   bool           // Bedrock players join on the same number over UDP
	extra []extraForward // voice chat and the web map, each on its own port
}

// extraForward is one more port a server's plugin listens on.
type extraForward struct {
	port int
	udp  bool
	what string // for people: "voice chat" or "web map"
}

type Portmap struct {
	wanted   func() map[string]wantedForward // the running servers that should be open
	discover func() (router, error)

	mu   sync.Mutex          // guards fwd; held only briefly, so the page never waits on the router
	fwd  map[string]*forward // by server
	kick chan struct{}

	talk    sync.Mutex // one conversation with the router at a time; guards r and foundAt
	r       router
	foundAt time.Time
}

func newPortmap(wanted func() map[string]wantedForward) *Portmap {
	return &Portmap{wanted: wanted, discover: discoverRouter, fwd: map[string]*forward{}, kick: make(chan struct{}, 1)}
}

// poke makes the loop look again now, for example after a switch was flipped.
func (p *Portmap) poke() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

func (p *Portmap) view(id string) *InternetView {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.fwd[id]
	if f == nil {
		return nil
	}
	return &InternetView{Address: f.address, Problem: f.problem, Waiting: f.address == "" && f.problem == "", MapAddress: f.mapURL}
}

func (p *Portmap) run(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		p.step(time.Now())
		select {
		case <-ctx.Done():
			p.removeAll()
			return
		case <-t.C:
		case <-p.kick:
		}
	}
}

// step brings the router's forwards in line with the servers that want one.
func (p *Portmap) step(now time.Time) {
	p.talk.Lock()
	defer p.talk.Unlock()
	want := p.wanted()
	type job struct {
		id       string
		port     int
		name     string
		udp      bool
		mapped   bool // the router holds it from before, even if renewing fails
		udpMap   bool
		extra    []extraForward
		extraMap []bool
	}
	var drops []forward
	var jobs []job
	p.mu.Lock()
	for id, f := range p.fwd {
		if w, ok := want[id]; !ok || w.port != f.port || w.udp != f.udp || !slices.Equal(w.extra, f.extra) {
			drops = append(drops, *f)
			delete(p.fwd, id)
		}
	}
	for id, w := range want {
		f := p.fwd[id]
		if f == nil {
			f = &forward{port: w.port, udp: w.udp, extra: w.extra}
			p.fwd[id] = f
		}
		if !now.Before(f.renew) {
			jobs = append(jobs, job{id, w.port, w.name, w.udp, f.mapped, f.udpMapped, w.extra, slices.Clone(f.extraMap)})
		}
	}
	p.mu.Unlock()

	for i := range drops {
		p.drop(&drops[i])
	}
	for _, j := range jobs {
		res := forward{port: j.port, udp: j.udp, extra: j.extra}
		p.open(&res, j.name, now)
		res.mapped = res.mapped || j.mapped
		res.udpMapped = res.udpMapped || j.udpMap
		if len(res.extraMap) != len(j.extra) { // the router said no before getting to them
			res.extraMap = make([]bool, len(j.extra))
		}
		for i := range res.extraMap {
			res.extraMap[i] = res.extraMap[i] || i < len(j.extraMap) && j.extraMap[i]
		}
		p.mu.Lock()
		if f := p.fwd[j.id]; f != nil && f.port == j.port && f.udp == j.udp && slices.Equal(f.extra, j.extra) {
			*f = res
		}
		p.mu.Unlock()
	}
}

// open asks for one forward and records the outcome in f.
func (p *Portmap) open(f *forward, name string, now time.Time) {
	f.renew = now.Add(retryAfter)
	r := p.router(now)
	if r == nil {
		f.problem = fmt.Sprintf("Your router didn't answer a request to forward port %d. Turn on UPnP or NAT-PMP in its settings, or forward port %d to this machine by hand.", f.port, f.port)
		return
	}
	life, err := r.add(f.port, false, "BasaltOS "+name)
	if err != nil {
		p.r = nil // look for the router again next time
		if errors.Is(err, errPortTaken) {
			f.problem = fmt.Sprintf("Your router already forwards port %d to another device. Choose another port in this server's settings, or remove that forward in the router's settings.", f.port)
		} else {
			f.problem = fmt.Sprintf("Your router refused to forward port %d (%v). Forward it to %s by hand in the router's settings.", f.port, err, r.local())
		}
		return
	}
	f.mapped = true
	if life <= 0 || life > leaseTime {
		life = leaseTime // renewing early also notices a router that restarted
	}
	f.renew = now.Add(life / 2)
	bedrock := ""
	if f.udp {
		if _, err := r.add(f.port, true, "BasaltOS "+name+" (Bedrock)"); err != nil {
			bedrock = fmt.Sprintf(" Bedrock players can't join from outside yet: your router didn't forward port %d over UDP (%v). Forward UDP port %d to %s by hand in the router's settings.", f.port, err, f.port, r.local())
		} else {
			f.udpMapped = true
		}
	}
	f.extraMap = make([]bool, len(f.extra))
	for i, e := range f.extra {
		if _, err := r.add(e.port, e.udp, "BasaltOS "+name+" ("+e.what+")"); err != nil {
			bedrock += " " + extraProblem(e, err, r.local())
		} else {
			f.extraMap[i] = true
		}
	}
	defer func() {
		if bedrock != "" {
			f.problem = strings.TrimSpace(f.problem + bedrock)
		}
	}()
	ip, err := r.externalIP()
	switch {
	case err != nil || ip == nil || ip.IsUnspecified():
		f.problem = fmt.Sprintf("Your router forwarded port %d but didn't say its public address. Players outside can join at your home's public address with port %d.", f.port, f.port)
	case sharedAddress(ip):
		f.problem = fmt.Sprintf("Your router forwarded port %d, but your internet provider shares one public address among many homes (it gives your router %s). Players outside can't reach this machine that way. A tunnel service such as playit.gg can get around it.", f.port, ip)
	case ip.IsPrivate():
		f.problem = fmt.Sprintf("Your router forwarded port %d, but it is connected through another router, which gave it the address %s. Forward port %d on that other router too, to %s, or switch one of the two routers to bridge mode.", f.port, ip, f.port, ip)
	default:
		f.address = joinAddress(ip.String(), f.port)
		for i, e := range f.extra {
			if f.extraMap[i] && e.what == "web map" {
				f.mapURL = "http://" + joinAddress(ip.String(), e.port)
			}
		}
	}
}

// extraProblem says plainly why voice chat or the map can't be reached from
// outside, and what to do about it.
func extraProblem(e extraForward, err error, me net.IP) string {
	proto := "TCP"
	if e.udp {
		proto = "UDP"
	}
	why := fmt.Sprintf("your router didn't forward %s port %d (%v)", proto, e.port, err)
	if errors.Is(err, errPortTaken) {
		why = fmt.Sprintf("your router already forwards %s port %d to another device", proto, e.port)
	}
	lead := "Voice chat doesn't reach players outside yet"
	if e.what == "web map" {
		lead = "The web map can't be opened from outside yet"
	}
	return fmt.Sprintf("%s: %s. Forward %s port %d to %s by hand in the router's settings.", lead, why, proto, e.port, me)
}

// router returns the router to ask, looking for it at most once a minute.
func (p *Portmap) router(now time.Time) router {
	if p.r == nil && now.Sub(p.foundAt) >= retryAfter {
		p.foundAt = now
		r, err := p.discover()
		if err != nil {
			log.Printf("port forwarding: %v", err)
		}
		p.r = r
	}
	return p.r
}

func (p *Portmap) drop(f *forward) {
	if f.mapped && p.r == nil {
		p.router(time.Now()) // a failed renewal forgot the router; the forward is still there
	}
	if f.mapped && p.r != nil {
		if err := p.r.remove(f.port, false); err != nil {
			log.Printf("port forwarding: removing port %d: %v", f.port, err)
		}
	}
	if f.udpMapped && p.r != nil {
		if err := p.r.remove(f.port, true); err != nil {
			log.Printf("port forwarding: removing UDP port %d: %v", f.port, err)
		}
	}
	for i, e := range f.extra {
		if i < len(f.extraMap) && f.extraMap[i] && p.r != nil {
			if err := p.r.remove(e.port, e.udp); err != nil {
				log.Printf("port forwarding: removing %s port %d: %v", e.what, e.port, err)
			}
		}
	}
}

func (p *Portmap) removeAll() {
	p.talk.Lock()
	defer p.talk.Unlock()
	p.mu.Lock()
	all := p.fwd
	p.fwd = map[string]*forward{}
	p.mu.Unlock()
	for _, f := range all {
		p.drop(f)
	}
}

// sharedAddress spots carrier-grade NAT, whose addresses (100.64.0.0/10)
// are shared by many homes.
func sharedAddress(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 64
}

// ---- Finding the router ------------------------------------------------------

func discoverRouter() (router, error) {
	b, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil, err
	}
	gw := defaultGateway(string(b))
	if gw == nil {
		return nil, errors.New("no default route")
	}
	// Dialing UDP sends nothing; it only picks the address used to reach gw.
	c, err := net.Dial("udp4", net.JoinHostPort(gw.String(), "5351"))
	if err != nil {
		return nil, err
	}
	me := c.LocalAddr().(*net.UDPAddr).IP
	c.Close()
	n := &natpmp{gw: gw, me: me}
	if _, err := n.externalIP(); err == nil {
		return n, nil
	}
	u, err := findUPnP(gw, me, &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("router %s answers neither NAT-PMP nor UPnP: %w", gw, err)
	}
	return u, nil
}

// defaultGateway reads /proc/net/route and returns the gateway of the default
// route with the lowest metric.
func defaultGateway(table string) net.IP {
	var best net.IP
	bestMetric := -1
	for _, line := range strings.Split(table, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		g, err := hex.DecodeString(f[2])
		metric, merr := strconv.Atoi(f[6])
		if err != nil || merr != nil || len(g) != 4 || f[2] == "00000000" {
			continue
		}
		if bestMetric < 0 || metric < bestMetric {
			best, bestMetric = net.IPv4(g[3], g[2], g[1], g[0]), metric // the kernel writes it backwards
		}
	}
	return best
}

// ---- NAT-PMP (RFC 6886) --------------------------------------------------------

type natpmp struct {
	gw, me net.IP
}

func (n *natpmp) local() net.IP { return n.me }

var natpmpErrors = map[uint16]string{1: "unsupported version", 2: "not allowed", 3: "network failure", 4: "out of resources", 5: "unsupported request"}

// call sends a request and waits for its answer, asking again a few times
// because UDP can drop either.
func (n *natpmp) call(req []byte, size int) ([]byte, error) {
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: n.gw, Port: 5351})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	buf := make([]byte, 64)
	for wait := 250 * time.Millisecond; wait <= time.Second; wait *= 2 {
		if _, err := c.Write(req); err != nil {
			return nil, err
		}
		_ = c.SetReadDeadline(time.Now().Add(wait))
		got, err := c.Read(buf)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			continue
		}
		if err != nil {
			return nil, err // usually "connection refused": nothing listens there
		}
		return natpmpReply(buf[:got], req[1]+128, size)
	}
	return nil, errors.New("no answer")
}

func natpmpReply(b []byte, op byte, size int) ([]byte, error) {
	if len(b) < size || b[0] != 0 || b[1] != op {
		return nil, errors.New("unexpected answer")
	}
	if code := binary.BigEndian.Uint16(b[2:4]); code != 0 {
		if s := natpmpErrors[code]; s != "" {
			return nil, errors.New(s)
		}
		return nil, fmt.Errorf("error %d", code)
	}
	return b, nil
}

func (n *natpmp) externalIP() (net.IP, error) {
	b, err := n.call([]byte{0, 0}, 12)
	if err != nil {
		return nil, err
	}
	return net.IPv4(b[8], b[9], b[10], b[11]), nil
}

func natpmpMapRequest(port int, udp bool, life time.Duration) []byte {
	req := make([]byte, 12)
	req[1] = 2 // TCP
	if udp {
		req[1] = 1
	}
	binary.BigEndian.PutUint16(req[4:], uint16(port))
	binary.BigEndian.PutUint16(req[6:], uint16(port))
	binary.BigEndian.PutUint32(req[8:], uint32(life/time.Second))
	return req
}

func (n *natpmp) add(port int, udp bool, _ string) (time.Duration, error) {
	b, err := n.call(natpmpMapRequest(port, udp, leaseTime), 16)
	if err != nil {
		return 0, err
	}
	if got := int(binary.BigEndian.Uint16(b[10:12])); got != port {
		// The router offered a different outside port: someone has this one.
		_, _ = n.call(natpmpMapRequest(port, udp, 0), 16)
		return 0, errPortTaken
	}
	return time.Duration(binary.BigEndian.Uint32(b[12:16])) * time.Second, nil
}

func (n *natpmp) remove(port int, udp bool) error {
	_, err := n.call(natpmpMapRequest(port, udp, 0), 16)
	return err
}

// ---- UPnP (Internet Gateway Device) ----------------------------------------------

type upnp struct {
	gw, me  net.IP
	control string // the URL that takes requests
	service string // the service type, which requests must name
	client  *http.Client
}

func (u *upnp) local() net.IP { return u.me }

// findUPnP asks the router itself, not the whole network, where its UPnP
// description is. A unicast question gets a unicast answer, which the firewall
// lets in as a reply, and no other device on the network can claim to be the
// router.
func findUPnP(gw, me net.IP, client *http.Client) (*upnp, error) {
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: gw, Port: 1900})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	for _, st := range []string{"urn:schemas-upnp-org:device:InternetGatewayDevice:1", "urn:schemas-upnp-org:device:InternetGatewayDevice:2"} {
		msg := "M-SEARCH * HTTP/1.1\r\nHOST: " + gw.String() + ":1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: " + st + "\r\n\r\n"
		if _, err := c.Write([]byte(msg)); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, 4096)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		got, err := c.Read(buf)
		if err != nil {
			return nil, errors.New("no UPnP answer")
		}
		loc := ssdpLocation(buf[:got], gw)
		if loc == nil {
			continue
		}
		if u, err := describe(loc, gw, client); err == nil {
			u.me = me
			return u, nil
		}
	}
}

// ssdpLocation reads where the description is from an answer, if it is on gw.
func ssdpLocation(b []byte, gw net.IP) *url.URL {
	res, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(b)), nil)
	if err != nil {
		return nil
	}
	res.Body.Close()
	u, err := url.Parse(res.Header.Get("Location"))
	if err != nil || !onRouter(u, gw) {
		return nil
	}
	return u
}

func onRouter(u *url.URL, gw net.IP) bool {
	return u.Scheme == "http" && net.ParseIP(u.Hostname()).Equal(gw)
}

type upnpDevice struct {
	Services []struct {
		Type    string `xml:"serviceType"`
		Control string `xml:"controlURL"`
	} `xml:"serviceList>service"`
	Devices []upnpDevice `xml:"deviceList>device"`
}

func (d *upnpDevice) find() (service, control string) {
	for _, s := range d.Services {
		t := strings.TrimSpace(s.Type)
		if strings.HasPrefix(t, "urn:schemas-upnp-org:service:WANIPConnection:") || strings.HasPrefix(t, "urn:schemas-upnp-org:service:WANPPPConnection:") {
			return t, strings.TrimSpace(s.Control)
		}
	}
	for i := range d.Devices {
		if t, c := d.Devices[i].find(); t != "" {
			return t, c
		}
	}
	return "", ""
}

func describe(loc *url.URL, gw net.IP, client *http.Client) (*upnp, error) {
	res, err := client.Get(loc.String())
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("description: %s", res.Status)
	}
	return parseDescription(io.LimitReader(res.Body, 1<<20), loc, gw)
}

func parseDescription(r io.Reader, loc *url.URL, gw net.IP) (*upnp, error) {
	var root struct {
		URLBase string     `xml:"URLBase"`
		Device  upnpDevice `xml:"device"`
	}
	if err := xml.NewDecoder(r).Decode(&root); err != nil {
		return nil, err
	}
	service, control := root.Device.find()
	if service == "" {
		return nil, errors.New("the router offers no port forwarding over UPnP")
	}
	base := loc
	if b, err := url.Parse(strings.TrimSpace(root.URLBase)); err == nil && root.URLBase != "" {
		base = b
	}
	c, err := base.Parse(control)
	if err != nil || !onRouter(c, gw) {
		return nil, errors.New("the router's UPnP address is not on the router")
	}
	return &upnp{gw: gw, control: c.String(), service: service, client: &http.Client{Timeout: 5 * time.Second}}, nil
}

// upnpFault is the error number in a refused request.
type upnpFault struct {
	code int
	text string
}

func (f *upnpFault) Error() string {
	if f.text != "" {
		return f.text
	}
	return "error " + strconv.Itoa(f.code)
}

func (u *upnp) soap(action string, args [][2]string) (map[string]string, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:` + action + ` xmlns:u="` + u.service + `">`)
	for _, a := range args {
		b.WriteString("<" + a[0] + ">")
		_ = xml.EscapeText(&b, []byte(a[1]))
		b.WriteString("</" + a[0] + ">")
	}
	b.WriteString(`</u:` + action + `></s:Body></s:Envelope>`)
	req, err := http.NewRequest("POST", u.control, strings.NewReader(b.String()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+u.service+"#"+action+`"`)
	res, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	out := soapValues(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		code, _ := strconv.Atoi(out["errorCode"])
		if code == 0 {
			return nil, errors.New(res.Status)
		}
		return nil, &upnpFault{code: code, text: out["errorDescription"]}
	}
	return out, nil
}

// soapValues collects the text of every innermost element by its name.
func soapValues(r io.Reader) map[string]string {
	out := map[string]string{}
	d := xml.NewDecoder(r)
	var name string
	var text strings.Builder
	for {
		t, err := d.Token()
		if err != nil {
			return out
		}
		switch t := t.(type) {
		case xml.StartElement:
			name = t.Name.Local
			text.Reset()
		case xml.CharData:
			text.Write(t)
		case xml.EndElement:
			if name == t.Name.Local {
				out[name] = strings.TrimSpace(text.String())
			}
			name = ""
		}
	}
}

func (u *upnp) externalIP() (net.IP, error) {
	v, err := u.soap("GetExternalIPAddress", nil)
	if err != nil {
		return nil, err
	}
	return net.ParseIP(v["NewExternalIPAddress"]), nil
}

func upnpProto(udp bool) string {
	if udp {
		return "UDP"
	}
	return "TCP"
}

func (u *upnp) add(port int, udp bool, desc string) (time.Duration, error) {
	p := strconv.Itoa(port)
	args := func(life time.Duration) [][2]string {
		return [][2]string{{"NewRemoteHost", ""}, {"NewExternalPort", p}, {"NewProtocol", upnpProto(udp)}, {"NewInternalPort", p},
			{"NewInternalClient", u.me.String()}, {"NewEnabled", "1"}, {"NewPortMappingDescription", desc},
			{"NewLeaseDuration", strconv.Itoa(int(life / time.Second))}}
	}
	_, err := u.soap("AddPortMapping", args(leaseTime))
	var f *upnpFault
	if errors.As(err, &f) && f.code == 725 { // only permanent forwards; renewing keeps it in step anyway
		_, err = u.soap("AddPortMapping", args(0))
		if err == nil {
			return leaseTime, nil
		}
	}
	if errors.As(err, &f) && f.code == 718 {
		return 0, errPortTaken
	}
	return leaseTime, err
}

func (u *upnp) remove(port int, udp bool) error {
	_, err := u.soap("DeletePortMapping", [][2]string{{"NewRemoteHost", ""}, {"NewExternalPort", strconv.Itoa(port)}, {"NewProtocol", upnpProto(udp)}})
	return err
}
