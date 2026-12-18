package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// The Wi-Fi screen on the attached monitor. A box without a cable can't show
// its web page to anyone, so this is where it first gets online.

type wifiUI struct {
	stage   string // list, name, password or joining
	sel     int
	name    string // the network picked or typed
	hidden  bool
	text    []byte // what is being typed
	show    bool   // show the password as it is typed
	problem string
	st      WifiStatus
}

func (s *screen) drawWifi(cols, rows int) {
	u := s.wifi
	res, err := s.http.Get("http://basalt/wifi")
	if err == nil {
		var st WifiStatus
		if json.NewDecoder(res.Body).Decode(&st) == nil {
			u.st = st
		}
		res.Body.Close()
	} else {
		u.st.Problem = "BasaltOS isn't answering. Press Esc and try again in a moment."
	}
	if u.stage == "joining" && u.st.Joining == "" {
		if u.st.Connected == u.name {
			s.wifi = nil
			s.note, s.noteEnd = "Connected to "+u.name+". The address to open appears above.", time.Now().Add(30*time.Second)
			fmt.Print(render(s.last, nil, cols, rows, s.mode, s.note))
			return
		}
		u.stage, u.text, u.problem = "password", nil, u.st.Error
		if u.problem == "" {
			u.problem = "Couldn't join " + u.name + "."
		}
		if !u.hidden && !needsPassword(u.st.Networks, u.name) {
			u.stage = "list"
		}
	}
	u.sel = max(0, min(u.sel, len(u.st.Networks)-1))
	fmt.Print(renderWifi(u, cols, rows))
}

func needsPassword(nets []WifiNetwork, name string) bool {
	for _, n := range nets {
		if n.Name == name {
			return n.Security == "psk"
		}
	}
	return true
}

func (s *screen) wifiKey(k int) {
	u := s.wifi
	switch u.stage {
	case "list":
		nets := u.st.Networks
		switch {
		case k == keyEsc || k == 'q' || k == 'Q' || k == 127 || k == 8:
			s.wifi = nil
		case k == keyUp:
			u.sel = max(0, u.sel-1)
		case k == keyDown:
			u.sel = max(0, min(len(nets)-1, u.sel+1))
		case k >= '1' && k <= '9':
			if i := k - '1'; i < len(nets) {
				u.sel = i
				s.pick(nets[i])
			}
		case k == '\r' || k == '\n':
			if u.sel < len(nets) {
				s.pick(nets[u.sel])
			}
		case k == 'h' || k == 'H':
			u.stage, u.name, u.hidden, u.text, u.problem = "name", "", true, nil, ""
		}
	case "name", "password":
		switch {
		case k == keyEsc:
			u.stage, u.text, u.problem, u.show = "list", nil, "", false
		case k == '\t' && u.stage == "password":
			u.show = !u.show
		case k == 127 || k == 8: // Backspace takes off a whole character
			if len(u.text) > 0 {
				_, n := utf8.DecodeLastRune(u.text)
				u.text = u.text[:len(u.text)-n]
			}
		case k == 21: // Ctrl-U clears the line, as in a terminal
			u.text = nil
		case k == '\r' || k == '\n':
			if u.stage == "name" {
				name := string(u.text)
				if err := checkNetworkName(name); err != nil {
					u.problem = err.Error()
					return
				}
				u.stage, u.name, u.text, u.problem = "password", name, nil, ""
				return
			}
			s.wifiJoin(u.name, string(u.text), u.hidden)
		case k >= 32 && k <= 126, u.stage == "name" && k >= 0x80 && k <= 0xff:
			if limit := map[string]int{"name": 32, "password": 63}[u.stage]; len(u.text) < limit {
				u.text = append(u.text, byte(k))
			}
		}
	case "joining":
		if k == keyEsc { // joining carries on, and the status screen shows the result
			s.wifi = nil
		}
	}
}

// pick asks for a password only when the machine doesn't have one already.
func (s *screen) pick(n WifiNetwork) {
	u := s.wifi
	if n.Security == "psk" && !n.Known {
		u.stage, u.name, u.hidden, u.text, u.problem = "password", n.Name, false, nil, ""
		return
	}
	s.wifiJoin(n.Name, "", false) // the control service explains anything it can't join
}

func (s *screen) wifiJoin(name, password string, hidden bool) {
	u := s.wifi
	b, _ := json.Marshal(map[string]any{"name": name, "password": password, "hidden": hidden})
	res, err := s.http.Post("http://basalt/wifi/join", "application/json", bytes.NewReader(b))
	if err != nil {
		u.problem = "BasaltOS isn't answering. Try again in a moment."
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		var e struct{ Error string }
		json.NewDecoder(res.Body).Decode(&e)
		u.problem = e.Error
		return
	}
	u.stage, u.name, u.hidden, u.text, u.problem, u.show = "joining", name, hidden, nil, "", false
}

func signalBars(n int) string {
	n = max(0, min(4, n))
	return cTeal + strings.Repeat("█", n) + cDim + strings.Repeat("░", 4-n) + cReset
}

func renderWifi(u *wifiUI, cols, rows int) string {
	const margin = "   "
	var out []string
	add := func(l string) { out = append(out, margin+l) }
	add("")
	for _, l := range wordmark {
		add(cGold + l + cReset)
	}
	add("")
	add(cBold + cWhite + "Wi-Fi" + cReset)
	add("")
	k := func(key, label string) string { return cWhite + key + cReset + " " + label }
	keys := k("Esc", "Back")
	problem := func() {
		if u.problem != "" {
			add("")
			add(cRed + u.problem + cReset)
		}
	}

	if u.st.Problem != "" {
		add(cRed + u.st.Problem + cReset)
		return frame(out, keys, margin, cols, rows)
	}
	switch u.stage {
	case "list":
		if u.st.Connected != "" {
			add("Connected to " + cTeal + u.st.Connected + cReset + ".")
		} else {
			add("Not connected. Pick a network:")
		}
		add("")
		nets := u.st.Networks
		if len(nets) == 0 {
			add(cDim + "Looking for networks..." + cReset)
		}
		room := max(1, rows-len(out)-6)
		top := max(0, min(u.sel-room+1, len(nets)-room))
		nameW := max(12, min(32, cols-36))
		for i := top; i < len(nets) && i < top+room; i++ {
			n := nets[i]
			num := "  "
			if i < 9 {
				num = fmt.Sprintf("%d ", i+1)
			}
			mark, color := "  ", cReset
			if i == u.sel {
				mark, color = cGold+"> "+cReset, cBold+cWhite
			}
			state := map[string]string{"open": "no password", "8021x": "not supported", "wep": "not supported"}[n.Security]
			if n.Known {
				state = "saved"
			}
			if n.Connected {
				state = cTeal + "connected" + cReset
			}
			add(mark + num + color + pad(n.Name, nameW) + cReset + "  " + signalBars(n.Signal) + "  " + cDim + state + cReset)
		}
		problem()
		keys = k("1-9", "Join") + "   " + k("Up/Down Enter", "Choose") + "   " + k("H", "Hidden network") + "   " + keys
	case "name":
		add("Name of the hidden network:")
		add("")
		add(cBold + cWhite + string(u.text) + cReset + cGold + "_" + cReset)
		problem()
		keys = k("Enter", "Next") + "   " + keys
	case "password":
		add("Password for " + cWhite + u.name + cReset + ":")
		add("")
		shown := strings.Repeat("*", len(u.text))
		if u.show {
			shown = string(u.text)
		}
		add(cBold + cWhite + shown + cReset + cGold + "_" + cReset)
		add("")
		add(cDim + "Keys follow the US keyboard layout. Tab shows what you typed." + cReset)
		if u.hidden {
			add(cDim + "Leave it empty if the network has no password." + cReset)
		}
		problem()
		keys = k("Enter", "Join") + "   " + k("Tab", "Show password") + "   " + keys
	case "joining":
		add("Joining " + cWhite + u.name + cReset + "...")
		add(cDim + "This can take up to half a minute." + cReset)
		keys = k("Esc", "Back to status, and keep joining")
	}
	return frame(out, keys, margin, cols, rows)
}
