package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"time"
)

// PingResult is what the game's multiplayer list shows about a server.
type PingResult struct {
	Online int      `json:"online"`
	Max    int      `json:"max"`
	Names  []string `json:"names"`
}

func writeVarInt(b *bytes.Buffer, v int32) {
	u := uint32(v)
	for u >= 0x80 {
		b.WriteByte(byte(u) | 0x80)
		u >>= 7
	}
	b.WriteByte(byte(u))
}

func readVarInt(r io.ByteReader) (int32, error) {
	var v uint32
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		v |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return int32(v), nil
		}
	}
	return 0, errors.New("number too long")
}

func packet(body []byte) []byte {
	var b bytes.Buffer
	writeVarInt(&b, int32(len(body)))
	b.Write(body)
	return b.Bytes()
}

// pingServer speaks the game's "server list ping" to a server on this machine.
func pingServer(port int) (*PingResult, error) {
	const host = "127.0.0.1"
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(4 * time.Second))

	var hs bytes.Buffer
	writeVarInt(&hs, 0)  // handshake
	writeVarInt(&hs, -1) // protocol version: "just asking"
	writeVarInt(&hs, int32(len(host)))
	hs.WriteString(host)
	_ = binary.Write(&hs, binary.BigEndian, uint16(port))
	writeVarInt(&hs, 1) // next: status
	if _, err := c.Write(append(packet(hs.Bytes()), packet([]byte{0})...)); err != nil {
		return nil, err
	}

	r := bufio.NewReader(c)
	if _, err := readVarInt(r); err != nil { // packet length
		return nil, err
	}
	if id, err := readVarInt(r); err != nil || id != 0 {
		return nil, errors.New("unexpected answer")
	}
	n, err := readVarInt(r)
	if err != nil || n < 0 || n > 1<<20 {
		return nil, errors.New("unexpected answer")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	var a struct {
		Players struct {
			Online, Max int
			Sample      []struct{ Name string }
		}
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, err
	}
	res := &PingResult{Online: a.Players.Online, Max: a.Players.Max, Names: []string{}}
	for _, p := range a.Players.Sample {
		res.Names = append(res.Names, p.Name)
	}
	return res, nil
}
