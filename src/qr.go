package main

import "errors"

// qrEncode makes a QR code for a short text, so an authenticator app can take
// its secret from the screen. Byte mode, error correction level M, versions 1
// to 10 (up to 213 bytes), which covers any otpauth link we make. Each string
// in the result is one row, '1' for a dark module. Written here rather than
// added as a dependency; the steps follow the QR code standard (ISO 18004).
func qrEncode(data []byte) ([]string, error) {
	ver := 0
	for v := 1; v <= 10; v++ {
		if 4+qrCountBits(v)+8*len(data) <= qrDataCodewords(v)*8 {
			ver = v
			break
		}
	}
	if ver == 0 {
		return nil, errors.New("too long for a QR code")
	}

	// The data bits, then the terminator and padding.
	var bits []bool
	put := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, val>>i&1 == 1)
		}
	}
	put(0b0100, 4)
	put(len(data), qrCountBits(ver))
	for _, b := range data {
		put(int(b), 8)
	}
	capBits := qrDataCodewords(ver) * 8
	put(0, min(4, capBits-len(bits)))
	put(0, (8-len(bits)%8)%8)
	for pad := 0xEC; len(bits) < capBits; pad ^= 0xEC ^ 0x11 {
		put(pad, 8)
	}
	codewords := make([]byte, len(bits)/8)
	for i, b := range bits {
		if b {
			codewords[i/8] |= 1 << (7 - i%8)
		}
	}

	q := newQR(ver)
	q.drawFunctionPatterns()
	q.drawCodewords(q.addECC(codewords))

	// Pick the mask with the lowest penalty, as readers like best.
	best, bestScore := 0, -1
	for m := range 8 {
		q.applyMask(m)
		q.drawFormat(m)
		if s := q.penalty(); bestScore < 0 || s < bestScore {
			best, bestScore = m, s
		}
		q.applyMask(m) // masking twice undoes it
	}
	q.applyMask(best)
	q.drawFormat(best)

	out := make([]string, q.size)
	for y := range q.size {
		row := make([]byte, q.size)
		for x := range q.size {
			row[x] = '0'
			if q.mod[y][x] {
				row[x] = '1'
			}
		}
		out[y] = string(row)
	}
	return out, nil
}

// Error correction per block, and number of blocks, at level M.
var (
	qrECCPerBlock = [11]int{0, 10, 16, 26, 18, 24, 16, 18, 22, 22, 26}
	qrBlocks      = [11]int{0, 1, 1, 1, 2, 2, 4, 4, 4, 5, 5}
)

func qrCountBits(ver int) int {
	if ver < 10 {
		return 8
	}
	return 16
}

// qrRawModules is how many modules carry data or error correction.
func qrRawModules(ver int) int {
	n := (16*ver+128)*ver + 64
	if ver >= 2 {
		align := ver/7 + 2
		n -= (25*align-10)*align - 55
		if ver >= 7 {
			n -= 36
		}
	}
	return n
}

func qrDataCodewords(ver int) int {
	return qrRawModules(ver)/8 - qrECCPerBlock[ver]*qrBlocks[ver]
}

type qrCode struct {
	ver, size int
	mod, fn   [][]bool // dark modules, and which are fixed patterns
}

func newQR(ver int) *qrCode {
	size := ver*4 + 17
	q := &qrCode{ver: ver, size: size}
	q.mod, q.fn = make([][]bool, size), make([][]bool, size)
	for i := range size {
		q.mod[i], q.fn[i] = make([]bool, size), make([]bool, size)
	}
	return q
}

func (q *qrCode) set(x, y int, dark bool) {
	q.mod[y][x] = dark
	q.fn[y][x] = true
}

func (q *qrCode) alignment() []int {
	if q.ver == 1 {
		return nil
	}
	n := q.ver/7 + 2
	step := (q.ver*8 + n*3 + 5) / (n*4 - 4) * 2
	out := make([]int, n)
	out[0] = 6
	for i, pos := n-1, q.size-7; i >= 1; i, pos = i-1, pos-step {
		out[i] = pos
	}
	return out
}

func (q *qrCode) drawFunctionPatterns() {
	for i := range q.size {
		q.set(6, i, i%2 == 0)
		q.set(i, 6, i%2 == 0)
	}
	for _, c := range [][2]int{{3, 3}, {q.size - 4, 3}, {3, q.size - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y := c[0]+dx, c[1]+dy
				if x >= 0 && x < q.size && y >= 0 && y < q.size {
					d := max(abs(dx), abs(dy))
					q.set(x, y, d != 2 && d != 4)
				}
			}
		}
	}
	al := q.alignment()
	for i, ay := range al {
		for j, ax := range al {
			last := len(al) - 1
			if (i == 0 && j == 0) || (i == 0 && j == last) || (i == last && j == 0) {
				continue // the finder patterns are there
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					q.set(ax+dx, ay+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	q.drawFormat(0) // reserves the space; drawn for real once the mask is known
	if q.ver >= 7 {
		rem := q.ver
		for range 12 {
			rem = rem<<1 ^ (rem>>11)*0x1F25
		}
		v := q.ver<<12 | rem
		for i := range 18 {
			dark := v>>i&1 == 1
			a, b := q.size-11+i%3, i/3
			q.set(a, b, dark)
			q.set(b, a, dark)
		}
	}
}

func (q *qrCode) drawFormat(mask int) {
	data := 0<<3 | mask // level M is 00
	rem := data
	for range 10 {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	f := (data<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return f>>i&1 == 1 }
	for i := 0; i <= 5; i++ {
		q.set(8, i, bit(i))
	}
	q.set(8, 7, bit(6))
	q.set(8, 8, bit(7))
	q.set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		q.set(14-i, 8, bit(i))
	}
	for i := range 8 {
		q.set(q.size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		q.set(8, q.size-15+i, bit(i))
	}
	q.set(8, q.size-8, true)
}

// addECC splits the data into blocks, adds Reed-Solomon error correction to
// each and interleaves them.
func (q *qrCode) addECC(data []byte) []byte {
	nb, ecc := qrBlocks[q.ver], qrECCPerBlock[q.ver]
	raw := qrRawModules(q.ver) / 8
	short := nb - raw%nb
	shortLen := raw / nb
	div := rsDivisor(ecc)
	var blocks [][]byte
	k := 0
	for i := range nb {
		n := shortLen - ecc
		if i >= short {
			n++
		}
		dat := append([]byte{}, data[k:k+n]...)
		k += n
		e := rsRemainder(dat, div)
		if i < short {
			dat = append(dat, 0) // a gap, so short and long blocks line up
		}
		blocks = append(blocks, append(dat, e...))
	}
	var out []byte
	for i := range len(blocks[0]) {
		for j, b := range blocks {
			if i != shortLen-ecc || j >= short {
				out = append(out, b[i])
			}
		}
	}
	return out
}

func (q *qrCode) drawCodewords(data []byte) {
	i := 0
	for right := q.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := range q.size {
			for j := range 2 {
				x := right - j
				y := vert
				if (right+1)&2 == 0 {
					y = q.size - 1 - vert
				}
				if !q.fn[y][x] && i < len(data)*8 {
					q.mod[y][x] = data[i>>3]>>(7-i&7)&1 == 1
					i++
				}
			}
		}
	}
}

func (q *qrCode) applyMask(m int) {
	for y := range q.size {
		for x := range q.size {
			var flip bool
			switch m {
			case 0:
				flip = (x+y)%2 == 0
			case 1:
				flip = y%2 == 0
			case 2:
				flip = x%3 == 0
			case 3:
				flip = (x+y)%3 == 0
			case 4:
				flip = (x/3+y/2)%2 == 0
			case 5:
				flip = x*y%2+x*y%3 == 0
			case 6:
				flip = (x*y%2+x*y%3)%2 == 0
			case 7:
				flip = ((x+y)%2+x*y%3)%2 == 0
			}
			if flip && !q.fn[y][x] {
				q.mod[y][x] = !q.mod[y][x]
			}
		}
	}
}

// penalty scores long runs, 2x2 blocks, finder-like patterns and an uneven
// share of dark modules, the four rules of the standard.
func (q *qrCode) penalty() int {
	n := q.size
	score := 0
	at := func(x, y int, across bool) bool {
		if across {
			return q.mod[y][x]
		}
		return q.mod[x][y]
	}
	for _, across := range []bool{true, false} {
		for y := range n {
			run := 1
			for x := 1; x <= n; x++ {
				if x < n && at(x, y, across) == at(x-1, y, across) {
					run++
					continue
				}
				if run >= 5 {
					score += run - 2
				}
				run = 1
			}
			for x := 0; x+11 <= n; x++ {
				p := 0
				for k := range 11 {
					if at(x+k, y, across) {
						p |= 1 << (10 - k)
					}
				}
				if p == 0b10111010000 || p == 0b00001011101 {
					score += 40
				}
			}
		}
	}
	dark := 0
	for y := range n {
		for x := range n {
			if q.mod[y][x] {
				dark++
			}
			if x+1 < n && y+1 < n {
				c := q.mod[y][x]
				if q.mod[y][x+1] == c && q.mod[y+1][x] == c && q.mod[y+1][x+1] == c {
					score += 3
				}
			}
		}
	}
	total := n * n
	k := (abs(dark*20-total*10)+total-1)/total - 1
	return score + max(k, 0)*10
}

func rsMul(x, y byte) byte {
	var z int
	for i := 7; i >= 0; i-- {
		z = z<<1 ^ (z>>7)*0x11D
		z ^= int(y>>i&1) * int(x)
	}
	return byte(z)
}

func rsDivisor(degree int) []byte {
	out := make([]byte, degree)
	out[degree-1] = 1
	root := byte(1)
	for range degree {
		for j := range out {
			out[j] = rsMul(out[j], root)
			if j+1 < len(out) {
				out[j] ^= out[j+1]
			}
		}
		root = rsMul(root, 2)
	}
	return out
}

func rsRemainder(data, div []byte) []byte {
	out := make([]byte, len(div))
	for _, b := range data {
		f := b ^ out[0]
		copy(out, out[1:])
		out[len(out)-1] = 0
		for i := range out {
			out[i] ^= rsMul(div[i], f)
		}
	}
	return out
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
