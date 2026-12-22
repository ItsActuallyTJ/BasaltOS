package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

// The status screen on the attached monitor. It stands where other systems
// show a login prompt, so it draws with plain terminal codes and needs nothing
// but the kernel's own text console.

const (
	cReset = "\x1b[0m"
	cBold  = "\x1b[1m"
	cDim   = "\x1b[90m"
	cGold  = "\x1b[33m"
	cTeal  = "\x1b[36m"
	cRed   = "\x1b[31m"
	cWhite = "\x1b[97m"
)

// The kernel console lets a program redefine its 16 colours.
var palette = map[int]string{0: "1f2628", 1: "d9694a", 3: "d6b13c", 6: "5fb3b3", 7: "c3cccd", 8: "7d8a8e",
	// bold text uses the bright set
	9: "e88468", 11: "ecc94f", 14: "7fcaca", 15: "f2f5f5"}

var wordmark = []string{
	"█▀▄ ▄▀▄ ▄▀▀ ▄▀▄ █   ▀█▀ ▄▀▄ ▄▀▀",
	"█▀▄ █▀█ ▀▀▄ █▀█ █    █  █ █ ▀▀▄",
	"▀▀  ▀ ▀ ▀▀  ▀ ▀ ▀▀▀  ▀   ▀  ▀▀ ",
}

type screen struct {
	cfg     Config
	http    *http.Client
	mode    string // "", or the action waiting for a yes
	note    string
	noteEnd time.Time
	lastOK  time.Time
	last    ConsoleStatus
	esc     bool    // an Esc came in, and might start an arrow key
	csi     bool    // inside an arrow key's sequence
	wifi    *wifiUI // the Wi-Fi screen, while it is open
}

// Keys that arrive as more than one byte.
const (
	keyEsc = 1000 + iota
	keyUp
	keyDown
)

func ioctl(fd, req uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

func termSize() (cols, rows int) {
	var ws struct{ Row, Col, X, Y uint16 }
	if ioctl(1, syscall.TIOCGWINSZ, unsafe.Pointer(&ws)) != nil || ws.Col == 0 || ws.Row == 0 {
		return 80, 25
	}
	return int(ws.Col), int(ws.Row)
}

// openScreen takes over the terminal: no echo, one key at a time, our colours.
// restore puts everything back.
func openScreen() (keys chan byte, restore func(), err error) {
	var old syscall.Termios
	if err := ioctl(0, syscall.TCGETS, unsafe.Pointer(&old)); err != nil {
		return nil, nil, errors.New("this needs a terminal")
	}
	raw := old
	raw.Lflag &^= syscall.ICANON | syscall.ECHO | syscall.ISIG
	raw.Iflag &^= syscall.IXON
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 1, 0
	if err := ioctl(0, syscall.TCSETS, unsafe.Pointer(&raw)); err != nil {
		return nil, nil, err
	}
	if os.Getenv("TERM") == "linux" {
		for i, rgb := range palette {
			fmt.Printf("\x1b]P%X%s", i, rgb)
		}
	}
	fmt.Print("\x1b[?25l\x1b[2J")
	keys = make(chan byte)
	go func() {
		b := make([]byte, 1)
		for {
			if n, err := os.Stdin.Read(b); err != nil || n == 0 {
				close(keys)
				return
			}
			keys <- b[0]
		}
	}()
	return keys, func() {
		ioctl(0, syscall.TCSETS, unsafe.Pointer(&old))
		fmt.Print(cReset + "\x1b[?25h\x1b[2J\x1b[H")
	}, nil
}

func runConsole(cfg Config) error {
	keys, restore, err := openScreen()
	if err != nil {
		return err
	}
	defer restore()
	s := &screen{cfg: cfg, http: consoleClient(cfg), lastOK: time.Now()}
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	for {
		s.draw()
		wait := 2 * time.Second
		if s.last.Screen != "" {
			wait = 400 * time.Millisecond // close enough to live
		} else if s.wifi != nil {
			wait = time.Second
		}
		if s.esc {
			wait = 60 * time.Millisecond
		}
		tick := time.After(wait)
		select {
		case <-quit:
			return nil
		case k, ok := <-keys:
			if !ok {
				return nil
			}
			if k == 3 && cfg.Dev { // Ctrl-C, when trying it on a normal PC
				return nil
			}
			s.input(k)
		case <-tick:
			if s.esc {
				s.esc = false
				s.key(keyEsc)
			}
		}
	}
}

// input turns bytes into keys. An arrow key arrives as Esc [ A, so a lone
// Esc only counts once nothing follows it straight away.
func (s *screen) input(b byte) {
	switch {
	case s.csi:
		if b >= 0x40 && b <= 0x7e {
			s.csi = false
			switch b {
			case 'A':
				s.key(keyUp)
			case 'B':
				s.key(keyDown)
			}
		}
		return
	case s.esc:
		s.esc = false
		if b == '[' || b == 'O' {
			s.csi = true
			return
		}
		s.key(keyEsc)
	}
	if b == 0x1b {
		s.esc = true
		return
	}
	s.key(int(b))
}

func (s *screen) key(k int) {
	if s.wifi != nil {
		s.wifiKey(k)
		return
	}
	if s.mode != "" {
		action := s.mode
		s.mode = ""
		if k == 'y' || k == 'Y' {
			s.do(action)
		}
		return
	}
	switch k {
	case 'r', 'R':
		s.mode = "reboot"
	case 's', 'S':
		s.mode = "poweroff"
	case 'p', 'P':
		s.mode = "reset-password"
	case 'w', 'W':
		if s.last.System.Wifi && s.last.Screen == "" {
			s.wifi = &wifiUI{stage: "list"}
		} else if !s.last.System.Wifi {
			s.note, s.noteEnd = "No Wi-Fi adapter was found on this machine.", time.Now().Add(6*time.Second)
		}
	case 'c', 'C':
		if s.last.Screen != "" {
			s.show("")
		} else if len(s.last.Servers) > 0 {
			s.show(firstBusy(s.last.Servers))
		} else {
			s.note, s.noteEnd = "Create a server first, then its console can be shown here.", time.Now().Add(6*time.Second)
		}
	case '\t':
		for i, v := range s.last.Servers {
			if v.ID == s.last.Screen {
				s.show(s.last.Servers[(i+1)%len(s.last.Servers)].ID)
				break
			}
		}
	}
}

// firstBusy picks the console most likely to be wanted: a running server's.
func firstBusy(l []ServerView) string {
	for _, v := range l {
		if v.Status.alive() {
			return v.ID
		}
	}
	return l[0].ID
}

func (s *screen) show(id string) {
	b, _ := json.Marshal(map[string]string{"server": id})
	if res, err := s.http.Post("http://basalt/screen", "application/json", bytes.NewReader(b)); err == nil {
		res.Body.Close()
	}
}

func (s *screen) do(action string) {
	path, note := "/power/"+action, "Saving worlds, then restarting."
	switch action {
	case "poweroff":
		note = "Saving worlds, then shutting down."
	case "reset-password":
		path, note = "/reset-password", "Everyone is signed out. Use the code above to set a new owner password."
	}
	res, err := s.http.Post("http://basalt"+path, "application/json", nil)
	if err != nil && action != "reset-password" && !s.cfg.Dev {
		// The control service is down, so nothing is left to save politely.
		err = exec.Command("systemctl", action).Run()
		if err == nil {
			return
		}
	}
	if err != nil {
		note = "That did not work: " + err.Error()
	} else {
		if res.StatusCode != 200 {
			var e struct{ Error string }
			json.NewDecoder(res.Body).Decode(&e)
			note = "That did not work: " + e.Error
		}
		res.Body.Close()
	}
	s.note, s.noteEnd = note, time.Now().Add(20*time.Second)
}

var errNotComing = errors.New("control service is not answering")

func (s *screen) draw() {
	cols, rows := termSize()
	var st ConsoleStatus
	res, err := s.http.Get("http://basalt/status")
	if err == nil {
		err = json.NewDecoder(res.Body).Decode(&st)
		res.Body.Close()
	}
	if err == nil {
		s.lastOK = time.Now()
	} else if time.Since(s.lastOK) > 90*time.Second {
		err = errNotComing
	}
	if time.Now().After(s.noteEnd) {
		s.note = ""
	}
	s.last = st
	if s.wifi != nil && err == nil {
		s.drawWifi(cols, rows)
		return
	}
	if err == nil && st.Screen != "" {
		fmt.Print(renderConsole(st, cols, rows, s.mode, s.note))
		return
	}
	fmt.Print(render(st, err, cols, rows, s.mode, s.note))
}

// render returns one full frame. Each line clears to its end, and the rest of
// the screen is cleared at the bottom, so the picture updates without flicker.
func render(st ConsoleStatus, err error, cols, rows int, mode, note string) string {
	const margin = "   "
	var out []string
	add := func(l string) { out = append(out, margin+l) }
	add("")
	for _, l := range wordmark {
		add(cGold + l + cReset)
	}
	add("")

	if err != nil {
		if err == errNotComing {
			add(cRed + "BasaltOS could not start its control service." + cReset)
			add("Press R to restart. If this keeps happening, check that the disk is healthy.")
		} else {
			add(cWhite + "Starting up..." + cReset)
		}
		return frame(out, menu(mode, note, false), margin, cols, rows)
	}
	sys := st.System

	if len(sys.Addresses) == 0 && sys.Wifi {
		add(cRed + "No network. Press W to join Wi-Fi, or plug in an Ethernet cable." + cReset)
		add(cDim + "The address to open will appear here." + cReset)
	} else if len(sys.Addresses) == 0 {
		add(cRed + "No network. Plug in an Ethernet cable." + cReset)
		add(cDim + "The address to open will appear here." + cReset)
	} else {
		a := sys.Addresses[0]
		if strings.Contains(a, ":") {
			a = "[" + a + "]"
		}
		switch {
		case sys.Address != "":
			add("Open this address in a browser on the computer running this virtual machine:")
			add("")
			add(cBold + cWhite + "http://" + sys.Address + cReset)
		case sys.BehindNAT:
			add("This virtual machine has a private network, so its own address won't open.")
			add("Forward a port to its port 80, then open that, for example:")
			add("")
			add(cBold + cWhite + "http://localhost:8080" + cReset)
		default:
			add("Open this address in a browser on the same network:")
			add("")
			add(cBold + cWhite + "http://" + a + cReset + cDim + "   or   " + cReset + "http://" + sys.Hostname + ".local")
		}
	}
	if st.SetupCode != "" {
		add("")
		if st.Resetting {
			add("Reset code:  " + cBold + cGold + st.SetupCode + cReset)
			add(cDim + "The web page asks for this to set a new owner password." + cReset)
		} else {
			add("Setup code:  " + cBold + cGold + st.SetupCode + cReset)
			add(cDim + "The web page asks for this the first time." + cReset)
		}
	}
	add("")

	reserved := sys.ReserveMB
	for _, v := range st.Servers {
		reserved += v.ReservedMB
	}
	bar := min(40, max(10, cols-40))
	add(fmt.Sprintf("Memory   %s  %s of %s set aside", meter(reserved, sys.MemTotalMB, bar), gb(reserved), gb(sys.MemTotalMB)))
	add(fmt.Sprintf("Storage  %s  %s free", meter(sys.DiskTotalMB-sys.DiskFreeMB, sys.DiskTotalMB, bar), gb(sys.DiskFreeMB)))
	add("")

	if len(st.Servers) == 0 {
		add(cDim + "No game servers yet. Create one from the web page." + cReset)
	}
	// Leave room for the menu, and say so if some servers do not fit.
	room := max(1, rows-len(out)-5)
	for i, v := range st.Servers {
		if i == room-1 && len(st.Servers) > room {
			add(cDim + fmt.Sprintf("and %d more", len(st.Servers)-i) + cReset)
			break
		}
		add(serverLine(v, sys, cols-len(margin)*2))
	}
	return frame(out, menu(mode, note, sys.Wifi), margin, cols, rows)
}

// renderConsole fills the screen with one server's output.
func renderConsole(st ConsoleStatus, cols, rows int, mode, note string) string {
	const margin = " "
	var v ServerView
	for _, s := range st.Servers {
		if s.ID == st.Screen {
			v = s
		}
	}
	width := cols - 1 - len(margin)
	head := serverLine(v, st.System, width)
	var lines []string
	for _, l := range st.Lines {
		color := ""
		switch {
		case strings.HasPrefix(l, "[BasaltOS]"):
			color = cTeal
		case strings.HasPrefix(l, "> "):
			color = cWhite
		case strings.Contains(l, " WARN]"):
			color = cGold
		case strings.Contains(l, " ERROR]"), strings.Contains(l, " FATAL]"):
			color = cRed
		}
		r := []rune(strings.ReplaceAll(l, "\t", "    "))
		for len(r) > width {
			lines = append(lines, color+string(r[:width]))
			r = r[width:]
		}
		lines = append(lines, color+string(r))
	}
	room := max(1, rows-5) // the heading, a gap above and below, and the menu
	out := []string{margin + head, ""}
	for _, l := range lines[max(0, len(lines)-room):] {
		out = append(out, margin+l)
	}
	keys := menu(mode, note, false)
	if mode == "" && note == "" {
		keys = cWhite + "C" + cReset + " Back to status"
		if len(st.Servers) > 1 {
			keys += "    " + cWhite + "Tab" + cReset + " Next server"
		}
	}
	return frame(out, keys, margin, cols, rows)
}

func serverLine(v ServerView, sys SystemView, width int) string {
	color, mark, state := cDim, "■", string(v.Status)
	switch v.Status {
	case Running:
		color = cTeal
		if v.Players != nil {
			state = fmt.Sprintf("%d of %d playing", v.Players.Online, v.Players.Max)
		}
	case Installing:
		color, state = cGold, fmt.Sprintf("downloading %d%%", v.Progress)
	case Starting, Stopping:
		color = cGold
	case Failed, Crashed:
		color = cRed
	}
	join := ""
	if v.Status == Running && len(sys.Addresses) > 0 {
		host := sys.Addresses[0]
		if h, _, err := net.SplitHostPort(sys.Address); err == nil {
			host = h
		} else if sys.BehindNAT {
			host = "localhost"
		}
		join = joinAddress(host, v.Port)
	}
	nameW := max(12, min(32, width-46))
	return color + mark + cReset + " " + cWhite + pad(v.Name, nameW) + cReset + "  " + color + pad(state, 18) + cReset + "  " + join
}

func joinAddress(ip string, port int) string {
	if strings.Contains(ip, ":") {
		ip = "[" + ip + "]"
	}
	if port == firstPort { // the game's default, so players can leave it off
		return ip
	}
	return fmt.Sprintf("%s:%d", ip, port)
}

func menu(mode, note string, wifi bool) string {
	ask := map[string]string{
		"reboot":         "Restart this machine? Players will be disconnected.",
		"poweroff":       "Shut down this machine? Players will be disconnected.",
		"reset-password": "Show a code for a new owner password, and sign everyone out?",
	}
	if q := ask[mode]; q != "" {
		return cGold + q + cReset + "  " + cWhite + "Y" + cReset + " yes   " + cWhite + "N" + cReset + " no"
	}
	if note != "" {
		return cGold + note + cReset
	}
	k := func(key, label string) string { return cWhite + key + cReset + " " + label }
	if wifi { // a little tighter, to fit 80 columns
		return k("W", "Wi-Fi") + "   " + k("C", "Show console") + "   " + k("R", "Restart") + "   " + k("S", "Shut down") + "   " + k("P", "Reset owner password")
	}
	return k("C", "Show console") + "    " + k("R", "Restart") + "    " + k("S", "Shut down") + "    " + k("P", "Reset owner password")
}

func frame(out []string, menu, margin string, cols, rows int) string {
	if len(out) > rows-2 {
		out = out[:max(0, rows-2)]
	}
	var b strings.Builder
	b.WriteString("\x1b[H")
	for _, l := range out {
		b.WriteString(clip(l, cols-1) + cReset + "\x1b[K\r\n")
	}
	b.WriteString("\x1b[J")
	fmt.Fprintf(&b, "\x1b[%d;1H%s%s\x1b[K", rows-1, clip(margin+menu, cols-1), cReset)
	return b.String()
}

func meter(used, total, width int) string {
	n := 0
	if total > 0 {
		n = min(width, max(0, used*width/total))
	}
	return cTeal + strings.Repeat("█", n) + cDim + strings.Repeat("░", width-n) + cReset
}

func gb(mb int) string {
	if mb < 1024 {
		return fmt.Sprintf("%d MB", mb)
	}
	return fmt.Sprintf("%.1f GB", float64(mb)/1024)
}

func pad(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s + strings.Repeat(" ", n-len(r))
}

// clip shortens a line to width visible characters, skipping colour codes.
func clip(s string, width int) string {
	var b strings.Builder
	n := 0
	for i := 0; i < len(s); {
		if loc := ansi.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
			b.WriteString(s[i : i+loc[1]])
			i += loc[1]
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if n < width {
			b.WriteRune(r)
			n++
		}
		i += size
	}
	return b.String()
}
