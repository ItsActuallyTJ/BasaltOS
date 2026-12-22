package main

// Bedrock players through BasaltOS Relay. Bedrock speaks RakNet over UDP, and
// its first packets name the IP address it dialled, not the address typed,
// so the relay can't tell servers apart by name as it does for Java. Each
// server that asks gets a UDP port of its own on the relay instead: players
// type the same address, and that port.
//
// The relay still carries only Minecraft. A player is let through only once
// they have sent RakNet's opening request with its fixed magic bytes, and
// everything else from an address it doesn't know is dropped. The server list
// ping is answered by the relay itself, from what the box last reported, so a
// list refreshing doesn't make the box open a connection each time. Between
// the relay and the box, a player's datagrams travel as length-prefixed
// frames inside a TLS connection, like a Java player's bytes.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// raknetMagic marks RakNet's messages from outside a connection.
var raknetMagic = []byte{0x00, 0xff, 0xff, 0x00, 0xfe, 0xfe, 0xfe, 0xfe, 0xfd, 0xfd, 0xfd, 0xfd, 0x12, 0x34, 0x56, 0x78}

const (
	raknetPing     = 0x01 // unconnected ping
	raknetPingOpen = 0x02 // the same, only from servers with room
	raknetOpen1    = 0x05 // open connection request 1
	raknetPong     = 0x1c // unconnected pong
	maxDatagram    = 2048 // Bedrock stays under 1500; anything far bigger isn't it
)

// udpIdle ends a Bedrock player's session when nothing has moved for this
// long; RakNet sends something every few seconds while a player is in.
var udpIdle = 30 * time.Second

// isRaknetPing reports whether b is a server list ping: id, time, magic,
// client id.
func isRaknetPing(b []byte) bool {
	return len(b) == 33 && (b[0] == raknetPing || b[0] == raknetPingOpen) && bytes.Equal(b[9:25], raknetMagic)
}

// isRaknetOpen reports whether b is how a Bedrock client starts joining: id,
// magic, protocol, then padding up to the size it is testing.
func isRaknetOpen(b []byte) bool {
	return len(b) >= 18 && len(b) <= maxDatagram && b[0] == raknetOpen1 && bytes.Equal(b[1:17], raknetMagic)
}

// raknetPongFor answers ping with the server's list entry.
func raknetPongFor(ping []byte, guid uint64, motd string) []byte {
	out := []byte{raknetPong}
	out = append(out, ping[1:9]...) // the client's time, echoed
	out = binary.BigEndian.AppendUint64(out, guid)
	out = append(out, raknetMagic...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(motd)))
	return append(out, motd...)
}

// parseRaknetPong reads a list entry from the game: the server's id and its
// text, "MCPE;motd;protocol;version;players;max;id;..." .
func parseRaknetPong(b []byte) (uint64, string, error) {
	if len(b) < 35 || b[0] != raknetPong || !bytes.Equal(b[17:33], raknetMagic) {
		return 0, "", errors.New("not a list entry")
	}
	n := int(binary.BigEndian.Uint16(b[33:35]))
	if len(b) != 35+n {
		return 0, "", errors.New("list entry has the wrong length")
	}
	return binary.BigEndian.Uint64(b[9:17]), string(b[35:]), nil
}

// cleanBedrockEntry checks a list entry a box reported and puts the relay's
// port in it, since clients may use the port it names. It returns "" for
// anything that doesn't look like one.
func cleanBedrockEntry(s string, port int) string {
	if len(s) > 1000 || !utf8.ValidString(s) || !(strings.HasPrefix(s, "MCPE;") || strings.HasPrefix(s, "MCEE;")) {
		return ""
	}
	for _, r := range s {
		if r < 0x20 && r != '\t' {
			return ""
		}
	}
	f := strings.Split(s, ";")
	if len(f) < 6 {
		return ""
	}
	if len(f) >= 12 {
		f[10], f[11] = strconv.Itoa(port), strconv.Itoa(port)
	}
	return strings.Join(f, ";")
}

// writeFrame sends one datagram on a stream: its length, then the bytes.
func writeFrame(w io.Writer, b []byte) error {
	if len(b) > maxDatagram {
		return nil // nothing Bedrock sends; drop it
	}
	frame := binary.BigEndian.AppendUint16(make([]byte, 0, 2+len(b)), uint16(len(b)))
	_, err := w.Write(append(frame, b...))
	return err
}

// readFrame reads one datagram from a stream into buf.
func readFrame(r *bufio.Reader, buf []byte) ([]byte, error) {
	var n [2]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, err
	}
	l := int(binary.BigEndian.Uint16(n[:]))
	if l > maxDatagram || l > len(buf) {
		return nil, errors.New("frame too large")
	}
	if _, err := io.ReadFull(r, buf[:l]); err != nil {
		return nil, err
	}
	return buf[:l], nil
}

// bedrockPing asks the game on this machine for its list entry, as a Bedrock
// client would.
func bedrockPing(ctx context.Context, port int) (string, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return "", err
	}
	defer c.Close()
	ping := []byte{raknetPing}
	ping = binary.BigEndian.AppendUint64(ping, uint64(time.Now().UnixMilli()))
	ping = append(ping, raknetMagic...)
	ping = binary.BigEndian.AppendUint64(ping, 0x42617361_6c744f53) // "BasaltOS"
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(ping); err != nil {
		return "", err
	}
	buf := make([]byte, maxDatagram)
	n, err := c.Read(buf)
	if err != nil {
		return "", err
	}
	_, entry, err := parseRaknetPong(buf[:n])
	return entry, err
}

// pumpDatagrams joins a player's frames on a stream to a datagram
// connection, until either side closes or nothing moves for udpIdle.
// count, if set, hears every datagram's size.
func pumpDatagrams(stream net.Conn, sr *bufio.Reader, dgram net.Conn, count func(int64)) {
	done := make(chan struct{}, 2)
	idle := time.NewTimer(udpIdle)
	moved := make(chan struct{}, 1)
	note := func(n int) {
		if count != nil {
			count(int64(n))
		}
		select {
		case moved <- struct{}{}:
		default:
		}
	}
	go func() {
		buf := make([]byte, maxDatagram)
		for {
			b, err := readFrame(sr, buf)
			if err != nil {
				break
			}
			note(len(b))
			if _, err := dgram.Write(b); err != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	go func() {
		buf := make([]byte, maxDatagram+1)
		for {
			n, err := dgram.Read(buf)
			if err != nil {
				break
			}
			note(n)
			if writeFrame(stream, buf[:n]) != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	for {
		select {
		case <-moved:
			idle.Reset(udpIdle)
			continue
		case <-idle.C:
		case <-done:
		}
		break
	}
	stream.Close()
	dgram.Close()
}
