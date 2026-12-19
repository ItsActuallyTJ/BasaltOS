package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// twoAdapters answers like iwd on a PC with a built-in card (wlan0) and a USB
// stick (wlx...), and records which adapters get switched off.
func twoAdapters(builtIn, stick string) (*Wifi, *[]string) {
	const inside, usb = "/net/connman/iwd/0/4", "/net/connman/iwd/1/5"
	var off []string
	dev := func(name, state string) map[string]any {
		return map[string]any{
			iwd + ".Device":  map[string]any{"Name": v("s", name), "Powered": v("b", true)},
			iwd + ".Station": map[string]any{"State": v("s", state), "Scanning": v("b", false)},
		}
	}
	call := func(args ...string) ([]byte, error) {
		switch {
		case args[0] == "set-property" && args[3] == iwd+".Device" && args[6] == "false":
			off = append(off, args[2])
			return nil, nil
		case args[0] == "set-property":
			return nil, nil
		case args[4] == "GetManagedObjects":
			objs := map[string]any{inside: dev("wlan0", builtIn), usb: dev("wlxa047d7737385", stick)}
			return json.Marshal(map[string]any{"type": "a{oa{sa{sv}}}", "data": []any{objs}})
		case args[4] == "GetOrderedNetworks":
			return json.Marshal(map[string]any{"type": "a(on)", "data": []any{[]any{}}})
		}
		return json.Marshal(map[string]any{"type": "", "data": []any{}})
	}
	return &Wifi{call: call, adapter: func() bool { return true },
		usb: func(iface string) bool { return strings.HasPrefix(iface, "wlx") }}, &off
}

func TestWifiUsesOneAdapter(t *testing.T) {
	for _, c := range []struct {
		builtIn, stick, keep, off string
	}{
		// Both joined the network: the stalled-download case. Keep the built-in card.
		{"connected", "connected", "/net/connman/iwd/0/4", "/net/connman/iwd/1/5"},
		// Only the stick has a connection: don't drop it.
		{"disconnected", "connected", "/net/connman/iwd/1/5", "/net/connman/iwd/0/4"},
		// Neither yet: the built-in card.
		{"disconnected", "disconnected", "/net/connman/iwd/0/4", "/net/connman/iwd/1/5"},
	} {
		w, off := twoAdapters(c.builtIn, c.stick)
		st := w.status(false)
		if st.Problem != "" || st.station != c.keep {
			t.Errorf("built-in %s, stick %s: used %q (problem %q), want %s", c.builtIn, c.stick, st.station, st.Problem, c.keep)
		}
		if len(*off) != 1 || (*off)[0] != c.off {
			t.Errorf("built-in %s, stick %s: switched off %v, want %s", c.builtIn, c.stick, *off, c.off)
		}
	}
}
