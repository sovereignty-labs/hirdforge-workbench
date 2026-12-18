package netaccess

import (
	"errors"
	"fmt"
	"strings"
)

// EncodeSVG renders data as a deterministic, offline QR Code SVG document
// (byte mode, error correction level L, versions 1-10). The output uses
// only <rect> elements with fill="currentColor" plus a white background
// rect, so it inherits text color from the embedding page, needs no
// scripts, and contains no raw HTML injection surface.
//
// It accepts UTF-8 payloads up to 271 bytes at level L (enough for ~250
// character HTTPS pairing URLs). Empty or oversized inputs return errors.
func EncodeSVG(data string) (string, error) {
	ver, cells, err := EncodeMatrix(data)
	if err != nil {
		return "", err
	}
	return renderSVG(ver, cells, defaultQuietZone), nil
}

// EncodeMatrix produces the QR bit matrix for data (true = dark module)
// and its version number. It is exported so tests and callers can validate
// the finder/alignment/timing/format patterns.
func EncodeMatrix(data string) (int, []bool, error) {
	payload := []byte(data)
	if len(payload) == 0 {
		return 0, nil, errors.New("netaccess: empty QR payload")
	}
	ver, err := pickVersion(len(payload))
	if err != nil {
		return 0, nil, err
	}
	bits := buildCodewords(payload, ver)
	m := newMatrix(ver)
	m.placeData(bits)
	applyMask(m, maskPattern)
	m.placeFormatInfo()
	return ver, m.cells, nil
}

// defaultQuietZone is the mandatory 4-module light border.
const defaultQuietZone = 4

// maxPayloadBytes is the byte-mode capacity of version 10 at EC level L:
// 274 data codewords minus the 2.5-byte header (4-bit mode indicator +
// 16-bit character count) = 271 payload bytes.
const maxPayloadBytes = 271

// maskPattern is the fixed data mask used for deterministic output.
const maskPattern = 0

// ---------------------------------------------------------------------------
// Version / capacity selection (EC level M)
// ---------------------------------------------------------------------------

// rawDataCodewords returns the total codeword capacity (data + ECC) of a
// version, derived from the ISO/IEC 18004 raw-module formula.
func rawDataCodewords(ver int) int {
	result := (16*ver+128)*ver + 64
	if ver >= 2 {
		numAlign := ver/7 + 2
		result -= (25*numAlign-10)*numAlign - 55
		if ver >= 7 {
			result -= 36 // version information blocks
		}
	}
	return result / 8
}

// eccPerBlockL and numBlocksL are the ISO/IEC 18004 error-correction
// tables for level L, versions 1-10 (index 0 unused).
var eccPerBlockL = [11]int{0, 7, 10, 15, 20, 26, 18, 20, 24, 30, 18}
var numBlocksL = [11]int{0, 1, 1, 1, 1, 1, 2, 2, 2, 2, 4}

// dataCodewords returns the data-codeword capacity of a version at level L.
func dataCodewords(ver int) int {
	return rawDataCodewords(ver) - eccPerBlockL[ver]*numBlocksL[ver]
}

// blockParams returns (numBlocks, eccPerBlock, shortBlockDataLen) for the
// version at EC level L. Short blocks (data-only length) are the first
// numBlocks - raw%numBlocks blocks; the rest carry one extra data byte.
func blockParams(ver int) (numBlocks, ecPerBlock, shortDataLen int) {
	numBlocks = numBlocksL[ver]
	ecPerBlock = eccPerBlockL[ver]
	raw := rawDataCodewords(ver)
	return numBlocks, ecPerBlock, raw/numBlocks - ecPerBlock
}

// pickVersion selects the smallest version (1-10) whose level-L data
// capacity fits the payload including the byte-mode header overhead
// (4-bit mode indicator + 8/16-bit character count).
func pickVersion(n int) (int, error) {
	for v := 1; v <= 10; v++ {
		ccBits := 8
		if v == 10 {
			ccBits = 16
		}
		bits := 4 + ccBits + 8*n
		if bits <= dataCodewords(v)*8 {
			return v, nil
		}
	}
	return 0, fmt.Errorf("netaccess: payload of %d bytes exceeds QR capacity (max %d bytes, version 10, EC level L)", n, maxPayloadBytes)
}

// ---------------------------------------------------------------------------
// Bit stream construction and Reed-Solomon interleaving
// ---------------------------------------------------------------------------

type bitWriter struct {
	bits []byte
}

func (w *bitWriter) write(value, nBits int) {
	for i := nBits - 1; i >= 0; i-- {
		w.bits = append(w.bits, byte((value>>uint(i))&1))
	}
}

// buildCodewords returns the final interleaved codeword sequence (data +
// ECC blocks interleaved) for the payload at EC level M.
func buildCodewords(payload []byte, ver int) []byte {
	ccBits := 8
	if ver == 10 {
		ccBits = 16
	}
	w := &bitWriter{}
	w.write(4, 4) // byte mode indicator
	w.write(len(payload), ccBits)
	for _, b := range payload {
		w.write(int(b), 8)
	}

	dataCap := dataCodewords(ver)
	// Terminator (up to 4 zero bits) then pad to codeword boundary.
	for i := 0; i < 4 && len(w.bits) < dataCap*8; i++ {
		w.bits = append(w.bits, 0)
	}
	for len(w.bits)%8 != 0 {
		w.bits = append(w.bits, 0)
	}
	// Pad codewords 0xEC / 0x11 alternating to fill the data capacity.
	pad := [2]byte{0xEC, 0x11}
	for pi := 0; len(w.bits) < dataCap*8; pi++ {
		w.write(int(pad[pi%2]), 8)
	}

	data := make([]byte, dataCap)
	for i, b := range w.bits {
		if b == 1 {
			data[i/8] |= 1 << uint(7-i%8)
		}
	}

	numBlocks, blockEC, shortDataLen := blockParams(ver)
	rawCodewords := rawDataCodewords(ver)
	numShortBlocks := numBlocks - rawCodewords%numBlocks

	// Split data into blocks, compute ECC per block, then interleave the
	// data columns (skipping the short-block padding position) followed
	// by the ECC columns.
	blocks := make([][]byte, numBlocks)
	eccBlocks := make([][]byte, numBlocks)
	offset := 0
	for i := 0; i < numBlocks; i++ {
		dlen := shortDataLen
		if i >= numShortBlocks {
			dlen = shortDataLen + 1
		}
		blocks[i] = data[offset : offset+dlen]
		offset += dlen
		eccBlocks[i] = rsEncode(blocks[i], blockEC)
	}

	// Interleave data columns: for column i, take block b's i-th data
	// byte when it exists; short blocks end one byte earlier.
	var out []byte
	for i := 0; i < shortDataLen+1; i++ {
		for b := 0; b < numBlocks; b++ {
			if i < len(blocks[b]) {
				out = append(out, blocks[b][i])
			}
		}
	}
	// Interleave ECC columns.
	for i := 0; i < blockEC; i++ {
		for b := 0; b < numBlocks; b++ {
			out = append(out, eccBlocks[b][i])
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// GF(256) Reed-Solomon with primitive polynomial 0x11D
// ---------------------------------------------------------------------------

var (
	gfExp [512]byte
	gfLog [256]byte
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

// rsGenerator returns the coefficients of the generator polynomial of
// degree n over GF(256), highest degree first (poly[0] == 1). The product
// poly *= (x + alpha^i) shifts existing terms up (x multiply) and adds the
// alpha^i-scaled terms (constant multiply).
func rsGenerator(n int) []byte {
	poly := []byte{1}
	for i := 0; i < n; i++ {
		next := make([]byte, len(poly)+1)
		for j, c := range poly {
			next[j] ^= c
			next[j+1] ^= gfMul(c, gfExp[i])
		}
		poly = next
	}
	return poly
}

// rsEncode computes the n-byte Reed-Solomon remainder (ECC) for data.
func rsEncode(data []byte, n int) []byte {
	gen := rsGenerator(n) // len == n+1, gen[0] == 1
	rem := make([]byte, n)
	for _, d := range data {
		factor := d ^ rem[0]
		copy(rem, rem[1:])
		rem[n-1] = 0
		for i := 0; i < n; i++ {
			rem[i] ^= gfMul(gen[i+1], factor)
		}
	}
	return rem
}

// ---------------------------------------------------------------------------
// Matrix construction
// ---------------------------------------------------------------------------

type matrix struct {
	version int
	size    int
	cells   []bool
	// reserved marks cells owned by function patterns; data placement and
	// masking never touch them.
	reserved []bool
}

func newMatrix(ver int) *matrix {
	size := 17 + 4*ver
	m := &matrix{
		version:  ver,
		size:     size,
		cells:    make([]bool, size*size),
		reserved: make([]bool, size*size),
	}
	m.placeFunctionPatterns()
	return m
}

func (m *matrix) at(row, col int) int { return row*m.size + col }

func (m *matrix) set(row, col int, v bool) {
	m.cells[m.at(row, col)] = v
	m.reserved[m.at(row, col)] = true
}

// alignmentCenters returns the alignment pattern center coordinates for
// the version (empty for version 1).
func alignmentCenters(ver int) []int {
	switch ver {
	case 1:
		return nil
	case 2:
		return []int{6, 18}
	case 3:
		return []int{6, 22}
	case 4:
		return []int{6, 26}
	case 5:
		return []int{6, 30}
	case 6:
		return []int{6, 34}
	case 7:
		return []int{6, 22, 38}
	case 8:
		return []int{6, 24, 42}
	case 9:
		return []int{6, 26, 46}
	case 10:
		return []int{6, 28, 50}
	}
	return nil
}

func (m *matrix) placeFunctionPatterns() {
	ver := m.version
	// Finder patterns with 1-module separators.
	m.finder(0, 0)
	m.finder(0, m.size-7)
	m.finder(m.size-7, 0)

	// Timing patterns: alternating dark/light on row 6 and column 6.
	for i := 8; i < m.size-8; i++ {
		v := i%2 == 0
		m.set(6, i, v)
		m.set(i, 6, v)
	}

	// Dark module always at (4*ver+9, 8).
	m.set(4*ver+9, 8, true)

	// Alignment patterns, skipping those overlapping finders.
	centers := alignmentCenters(ver)
	for _, r := range centers {
		for _, c := range centers {
			overlap := (r <= 8 && c <= 8) ||
				(r <= 8 && c >= m.size-8) ||
				(r >= m.size-8 && c <= 8)
			if overlap {
				continue
			}
			m.alignment(r, c)
		}
	}

	// Version information blocks (versions >= 7).
	if ver >= 7 {
		m.versionInfo(ver)
	}

	// Reserve format information areas so data placement skips them.
	for i := 0; i <= 8; i++ {
		m.reserved[m.at(8, i)] = true // row 8, cols 0-8 (incl. timing 6)
		m.reserved[m.at(i, 8)] = true // col 8, rows 0-8
	}
	for i := m.size - 8; i < m.size; i++ {
		m.reserved[m.at(8, i)] = true // row 8, right segment
		m.reserved[m.at(i, 8)] = true // col 8, bottom segment
	}
}

func (m *matrix) finder(row, col int) {
	for dr := -1; dr <= 7; dr++ {
		for dc := -1; dc <= 7; dc++ {
			r, c := row+dr, col+dc
			if r < 0 || r >= m.size || c < 0 || c >= m.size {
				continue
			}
			// Inside the 7x7 pattern: dark when Chebyshev distance from
			// center is 0 (center), 1 (inner ring), or 3 (outer ring);
			// distance 2 is the light ring and distance 4 (separator)
			// is light. ISO/IEC 18004 finder pattern.
			dist := max(abs(dr-3), abs(dc-3))
			v := dist == 0 || dist == 1 || dist == 3
			m.set(r, c, v)
		}
	}
}

func (m *matrix) alignment(row, col int) {
	for dr := -2; dr <= 2; dr++ {
		for dc := -2; dc <= 2; dc++ {
			dist := max(abs(dr), abs(dc))
			m.set(row+dr, col+dc, dist != 1) // dark ring + dark center
		}
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// versionInfo writes the 3x2 version information blocks (versions 7+)
// using the BCH(18,6) generator 0x1F25.
func (m *matrix) versionInfo(ver int) {
	rem := ver
	for i := 0; i < 12; i++ {
		rem = (rem << 1) ^ ((rem >> 11) & 1 * 0x1F25)
	}
	bits := uint32(ver<<12 | rem)

	// 3x6 block beside the top-right finder: bit i goes to row i/3,
	// col (m.size-11) + i%3.
	for i := 0; i < 18; i++ {
		v := (bits>>uint(i))&1 == 1
		m.set(i/3, m.size-11+i%3, v)
	}
	// 6x3 block beside the bottom-left finder: bit i goes to row
	// (m.size-11) + i%3, col i/3.
	for i := 0; i < 18; i++ {
		v := (bits>>uint(i))&1 == 1
		m.set(m.size-11+i%3, i/3, v)
	}
}

// ---------------------------------------------------------------------------
// Data placement
// ---------------------------------------------------------------------------

// placeData fills unreserved modules with the codeword bit stream in the
// standard zigzag order: two-column pairs scanned from the bottom-right,
// direction alternating upward/downward per ISO/IEC 18004 (the first pair
// is scanned bottom-to-top).
func (m *matrix) placeData(bits []byte) {
	bitIdx := 0
	totalBits := len(bits) * 8
	for col := m.size - 1; col > 0; col -= 2 {
		if col == 6 {
			col-- // skip vertical timing pattern column
		}
		for step := 0; step < m.size; step++ {
			// Per nayuki/ISO: upward when ((col+1)&2) == 0, starting at
			// the bottom-right column pair (size-1, size-2).
			upward := (col+1)&2 == 0
			row := m.size - 1 - step
			if !upward {
				row = step
			}
			for _, c := range [2]int{col, col - 1} {
				if m.reserved[m.at(row, c)] {
					continue
				}
				if bitIdx < totalBits {
					if bits[bitIdx/8]&(1<<uint(7-bitIdx%8)) != 0 {
						m.cells[m.at(row, c)] = true
					}
					bitIdx++
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Masking and format information
// ---------------------------------------------------------------------------

// maskBit reports whether module (row, col) is flipped for the mask.
func maskBit(mask, row, col int) bool {
	switch mask {
	case 0:
		return (row+col)%2 == 0
	case 1:
		return row%2 == 0
	case 2:
		return col%3 == 0
	case 3:
		return (row+col)%3 == 0
	case 4:
		return (row/2+col/3)%2 == 0
	case 5:
		return row*col%2+row*col%3 == 0
	case 6:
		return (row*col%2+row*col%3)%2 == 0
	case 7:
		return ((row+col)%2+row*col%3)%2 == 0
	}
	return false
}

func applyMask(m *matrix, mask int) {
	for r := 0; r < m.size; r++ {
		for c := 0; c < m.size; c++ {
			if m.reserved[m.at(r, c)] {
				continue
			}
			if maskBit(mask, r, c) {
				m.cells[m.at(r, c)] = !m.cells[m.at(r, c)]
			}
		}
	}
}

// formatInfoBits computes the 15-bit format information for EC level L
// (indicator bits 01) and the given mask: BCH(15,5) remainder with
// generator 0x537, then XOR mask 0x5412. Bit 14 is the MSB.
func formatInfoBits(mask int) uint32 {
	data := uint32(1<<3 | mask) // level L => 01
	rem := data
	for i := 0; i < 10; i++ {
		rem = (rem << 1) ^ ((rem >> 9) & 1 * 0x537)
	}
	return (data<<10 | rem&0x3FF) ^ 0x5412
}

// placeFormatInfo writes both copies of the 15-bit format information
// following ISO/IEC 18004 Figure 25 (bit 0 = MSB, bit 14 = LSB): the MSB
// lands first at (8,0) and (size-1,8); copy 1 then runs row 8 left and col 8
// down with the (8,6) timing module skipped, copy 2 covers the bottom-left
// column (bits 0..6) and the top-right row (bits 7..14). The always-dark
// module sits at (size-8, 8) directly above the bottom-left finder.
func (m *matrix) placeFormatInfo() {
	bits := formatInfoBits(maskPattern)
	// Bit b of the value, written in Figure 25 order (b=0 is the MSB).
	bit := func(b int) bool { return (bits>>uint(14-b))&1 == 1 }

	// Copy 1 around the top-left finder: MSB first at (8,0) and (size-1,8),
	// then row 8 (skipping the (8,6) timing module) and col 8 downward.
	m.set(8, 0, bit(0))
	m.set(8, 1, bit(1))
	m.set(8, 2, bit(2))
	m.set(8, 3, bit(3))
	m.set(8, 4, bit(4))
	m.set(8, 5, bit(5))
	m.set(8, 7, bit(6))
	m.set(8, 8, bit(7))
	m.set(7, 8, bit(8))
	for i := 0; i < 6; i++ {
		m.set(5-i, 8, bit(9+i))
	}

	// Copy 2 (ISO/IEC 18004 Fig. 25): bottom-left col takes MSB bit(0)..bit(6)
	// bottom-up from (size-1,8); top-right row takes bit(7)..bit(14) left-to-right.
	for b := 0; b < 7; b++ {
		m.set(m.size-1-b, 8, bit(b))
	}
	for b := 0; b < 8; b++ {
		m.set(8, m.size-8+b, bit(7+b))
	}
	// Always-dark module at (size-8, 8).
	m.set(m.size-8, 8, true)
}

// ---------------------------------------------------------------------------
// SVG rendering
// ---------------------------------------------------------------------------

const svgNamespace = "http://www.w3.org/2000/svg"

// renderSVG emits the self-contained SVG document: white background,
// currentColor module group, crispEdges rendering, 4-module quiet zone.
func renderSVG(ver int, cells []bool, quietSize int) string {
	side := 17 + 4*ver
	dim := side + 2*quietSize
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	fmt.Fprintf(&sb, `<svg xmlns="%s" viewBox="0 0 %d %d" width="%d" height="%d" shape-rendering="crispEdges">`+"\n",
		svgNamespace, dim, dim, dim, dim)
	fmt.Fprintf(&sb, `<rect width="%d" height="%d" fill="#ffffff"/>`+"\n", dim, dim)
	sb.WriteString(`<g fill="currentColor">`)
	for r := 0; r < side; r++ {
		for c := 0; c < side; c++ {
			if cells[r*side+c] {
				fmt.Fprintf(&sb, `<rect x="%d" y="%d" width="1" height="1"/>`, c+quietSize, r+quietSize)
			}
		}
	}
	sb.WriteString("</g>\n</svg>\n")
	return sb.String()
}
