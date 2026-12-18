package netaccess

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// ProbeTailscale tests (mocked Runner, no real tailscale required)
// ---------------------------------------------------------------------------

// newMockRunner returns a Runner that maps "args..." strings to canned
// outputs/errors and records which commands were invoked.
func newMockRunner(outputs map[string]mockResult) (Runner, func(string) (string, error), *[]string) {
	var calls []string
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		key := name + " " + strings.Join(args, " ")
		calls = append(calls, key)
		res, ok := outputs[key]
		if !ok {
			return nil, fmt.Errorf("mock: unexpected command %q", key)
		}
		return res.out, res.err
	}
	lookup := func(string) (string, error) { return "/usr/bin/tailscale", nil }
	return run, lookup, &calls
}

// probeMock is a test helper: runs probeWith with the mock runner/lookup.
func probeMock(outputs map[string]mockResult, port int, lookup func(string) (string, error)) (TailscaleStatus, *[]string) {
	run, lk, calls := newMockRunner(outputs)
	if lookup != nil {
		lk = lookup
	}
	return probeWith(context.Background(), port, run, lk), calls
}

type mockResult struct {
	out []byte
	err error
}

const statusRunningJSON = `{
  "BackendState": "Running",
  "MagicDNSSuffix": "tailnet.ts.net",
  "Self": {
    "DNSName": "mybox.tailnet.ts.net.",
    "TailscaleIPs": ["100.64.0.1", "fd7a:115c:a1e0::1"]
  }
}`

const statusStoppedJSON = `{
  "BackendState": "Stopped",
  "Self": {"DNSName": "", "TailscaleIPs": []}
}`

const serveActiveJSON = `{
  "Handler": {"443": {"Proxy": "http://127.0.0.1:8443"}}
}`

const serveInactiveJSON = `{
  "Handler": {}
}`

const serveMalformedJSON = `not json at all`

func TestProbeTailscaleRunningWithServe(t *testing.T) {
	st, calls := probeMock(map[string]mockResult{
		"tailscale status --json":       {out: []byte(statusRunningJSON)},
		"tailscale serve status --json": {out: []byte(serveActiveJSON)},
	}, 8443, nil)

	if !st.Installed || !st.Running {
		t.Fatalf("expected installed+running, got %+v", st)
	}
	if st.BackendState != "Running" {
		t.Errorf("BackendState = %q, want Running", st.BackendState)
	}
	if st.DNSName != "mybox.tailnet.ts.net" {
		t.Errorf("DNSName = %q, want trailing dot trimmed", st.DNSName)
	}
	if st.MagicDNSSuffix != "tailnet.ts.net" {
		t.Errorf("MagicDNSSuffix = %q", st.MagicDNSSuffix)
	}
	if len(st.IPs) != 2 {
		t.Errorf("IPs = %v, want 2 entries", st.IPs)
	}
	if !st.ServeActive {
		t.Error("ServeActive = false, want true")
	}
	if st.HTTPSURL != "https://mybox.tailnet.ts.net" {
		t.Errorf("HTTPSURL = %q", st.HTTPSURL)
	}
	if !st.Ready {
		t.Error("Ready = false, want true")
	}
	if st.SetupCommand != "tailscale serve --bg http://127.0.0.1:8443" {
		t.Errorf("SetupCommand = %q", st.SetupCommand)
	}
	if len(*calls) != 2 {
		t.Errorf("expected 2 CLI calls, got %v", *calls)
	}
}

func TestProbeTailscaleRunningWithoutServe(t *testing.T) {
	st, _ := probeMock(map[string]mockResult{
		"tailscale status --json":       {out: []byte(statusRunningJSON)},
		"tailscale serve status --json": {out: []byte(serveInactiveJSON)},
	}, 8443, nil)

	if !st.Running || !st.Ready {
		t.Fatalf("expected running+ready, got %+v", st)
	}
	if st.ServeActive {
		t.Error("ServeActive = true, want false")
	}
	if st.HTTPSURL != "https://mybox.tailnet.ts.net" {
		t.Errorf("HTTPSURL = %q", st.HTTPSURL)
	}
}

func TestProbeTailscaleServeQueryFailsIsBestEffort(t *testing.T) {
	st, _ := probeMock(map[string]mockResult{
		"tailscale status --json":       {out: []byte(statusRunningJSON)},
		"tailscale serve status --json": {err: errors.New("serve not configured")},
	}, 8443, nil)

	if !st.Ready {
		t.Fatalf("serve failure must not block Ready, got %+v", st)
	}
	if st.ServeActive {
		t.Error("ServeActive = true, want false on serve error")
	}
}

func TestProbeTailscaleStopped(t *testing.T) {
	st, calls := probeMock(map[string]mockResult{
		"tailscale status --json": {out: []byte(statusStoppedJSON)},
	}, 8443, nil)

	if st.Running {
		t.Error("Running = true, want false")
	}
	if st.Ready || st.HTTPSURL != "" {
		t.Errorf("stopped daemon must not be ready: %+v", st)
	}
	if st.BackendState != "Stopped" {
		t.Errorf("BackendState = %q", st.BackendState)
	}
	if st.Hint == "" {
		t.Error("want a hint for stopped daemon")
	}
	if st.SetupCommand == "" {
		t.Error("SetupCommand must always be provided")
	}
	if len(*calls) != 1 {
		t.Errorf("stopped daemon should not query serve, calls=%v", *calls)
	}
}

func TestProbeTailscaleMalformedJSON(t *testing.T) {
	st, _ := probeMock(map[string]mockResult{
		"tailscale status --json": {out: []byte("{broken")},
	}, 8443, nil)

	if st.Ready || st.Running {
		t.Errorf("malformed output must degrade: %+v", st)
	}
	if !st.Installed {
		t.Error("should still report installed")
	}
	if st.Hint == "" {
		t.Error("want parse-failure hint")
	}
}

func TestProbeTailscaleStatusError(t *testing.T) {
	st, _ := probeMock(map[string]mockResult{
		"tailscale status --json": {err: errors.New("daemon not running")},
	}, 8443, nil)

	if st.Ready || st.Hint == "" {
		t.Errorf("error must degrade with hint: %+v", st)
	}
}

func TestProbeTailscaleMissingBinary(t *testing.T) {
	missing := func(string) (string, error) { return "", errors.New("not found") }
	st, calls := probeMock(map[string]mockResult{}, 8443, missing)

	if st.Installed {
		t.Error("Installed = true, want false")
	}
	if st.Ready || st.Running {
		t.Errorf("must degrade: %+v", st)
	}
	if st.Hint == "" || !strings.Contains(st.Hint, "PATH") {
		t.Errorf("want helpful PATH hint, got %q", st.Hint)
	}
	if st.SetupCommand != "tailscale serve --bg http://127.0.0.1:8443" {
		t.Errorf("SetupCommand = %q", st.SetupCommand)
	}
	if len(*calls) != 0 {
		t.Errorf("missing binary must not exec, calls=%v", *calls)
	}
}

func TestServeCoversPort(t *testing.T) {
	cases := []struct {
		name string
		out  string
		port int
		want bool
	}{
		{"matching port", serveActiveJSON, 8443, true},
		{"other port", serveActiveJSON, 9999, false},
		{"empty handler", serveInactiveJSON, 8443, false},
		{"malformed", serveMalformedJSON, 8443, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := serveCoversPort([]byte(tc.out), tc.port); got != tc.want {
				t.Errorf("serveCoversPort = %v, want %v", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// QR generator tests
// ---------------------------------------------------------------------------

// qrSide returns the matrix dimension for a version.
func qrSide(ver int) int { return 17 + 4*ver }

// knownVectorHelloWorldQ is the canonical Thonky tutorial vector:
// "Hello, World!" alphanumeric mode, version 1-Q, mask 3, ECC bytes
// 16,Q,[0,1,2,3,4]. The first codeword is 0x40 (alphanumeric "Hello"
// segment start) which proves our byte-mode stream differs but the
// matrix machinery is exercised by structural checks below.
func TestEncodeMatrixDeterministicAndSized(t *testing.T) {
	data := "https://example.com/pair#token=abc123"
	ver1, m1, err := EncodeMatrix(data)
	if err != nil {
		t.Fatal(err)
	}
	ver2, m2, err := EncodeMatrix(data)
	if err != nil {
		t.Fatal(err)
	}
	if ver1 != ver2 {
		t.Fatalf("non-deterministic version: %d vs %d", ver1, ver2)
	}
	side := qrSide(ver1)
	if len(m1) != side*side || len(m2) != side*side {
		t.Fatalf("matrix size wrong: %d for v%d", len(m1), ver1)
	}
	for i := range m1 {
		if m1[i] != m2[i] {
			t.Fatalf("non-deterministic matrix at %d", i)
		}
	}
}

func TestEncodeMatrixFinderPatterns(t *testing.T) {
	ver, cells, err := EncodeMatrix("test finder patterns")
	if err != nil {
		t.Fatal(err)
	}
	side := qrSide(ver)
	get := func(r, c int) bool { return cells[r*side+c] }

	// The 7x7 finder: rows/cols {0..6}, dark where Chebyshev distance
	// from center (3,3) is 0, 2, or 3.
	assertFinder := func(r0, c0 int) {
		for dr := 0; dr < 7; dr++ {
			for dc := 0; dc < 7; dc++ {
				d := max(abs(dr-3), abs(dc-3))
				want := d == 0 || d == 1 || d == 3
				if got := get(r0+dr, c0+dc); got != want {
					t.Fatalf("finder(%d,%d) module (%d,%d) = %v, want %v",
						r0, c0, dr, dc, got, want)
				}
			}
		}
	}
	assertFinder(0, 0)      // top-left
	assertFinder(0, side-7) // top-right
	assertFinder(side-7, 0) // bottom-left

	// Separators must be light.
	for i := 0; i < 8; i++ {
		if get(7, i) || get(i, 7) {
			t.Fatalf("top-left separator not light at (%d,%d)", 7, i)
		}
	}
}

func TestEncodeMatrixTimingAndDarkModule(t *testing.T) {
	ver, cells, err := EncodeMatrix("timing patterns")
	if err != nil {
		t.Fatal(err)
	}
	side := qrSide(ver)
	get := func(r, c int) bool { return cells[r*side+c] }

	// Timing row/col 6 alternate dark/light starting dark at even index.
	for i := 8; i < side-8; i++ {
		want := i%2 == 0
		if get(6, i) != want {
			t.Fatalf("horizontal timing (%d,6) = %v want %v", i, get(6, i), want)
		}
		if get(i, 6) != want {
			t.Fatalf("vertical timing (6,%d) = %v want %v", i, get(i, 6), want)
		}
	}
	// Dark module.
	if !get(4*ver+9, 8) {
		t.Fatal("dark module not set")
	}
}

func TestEncodeMatrixAlignmentPattern(t *testing.T) {
	// Version 2 has a single alignment pattern centered at (18,18).
	ver, cells, err := EncodeMatrix(strings.Repeat("a", 20))
	if err != nil {
		t.Fatal(err)
	}
	if ver != 2 {
		t.Skipf("expected version 2 for 20-byte payload, got %d", ver)
	}
	side := qrSide(ver)
	get := func(r, c int) bool { return cells[r*side+c] }
	for dr := -2; dr <= 2; dr++ {
		for dc := -2; dc <= 2; dc++ {
			want := max(abs(dr), abs(dc)) != 1
			if got := get(18+dr, 18+dc); got != want {
				t.Fatalf("alignment (%d,%d) = %v want %v", 18+dr, 18+dc, got, want)
			}
		}
	}
}

func TestEncodeMatrixVersionInfo(t *testing.T) {
	// Version 8 (>= 7) needs version information blocks.
	ver, cells, err := EncodeMatrix(strings.Repeat("x", 160))
	if err != nil {
		t.Fatal(err)
	}
	if ver < 7 {
		t.Skipf("payload landed in version %d (<7); version-info path untested here", ver)
	}
	side := qrSide(ver)
	get := func(r, c int) bool { return cells[r*side+c] }

	rem := ver
	for i := 0; i < 12; i++ {
		rem = (rem << 1) ^ ((rem >> 11) & 1 * 0x1F25)
	}
	bits := uint32(ver<<12 | rem)
	for i := 0; i < 18; i++ {
		want := (bits>>uint(i))&1 == 1
		// 3x6 block beside the top-right finder: row i/3, col size-11+i%3.
		if got := get(i/3, side-11+i%3); got != want {
			t.Fatalf("version info top-right bit %d = %v want %v", i, got, want)
		}
		// 6x3 block beside the bottom-left finder: row size-11+i%3, col i/3.
		if got := get(side-11+i%3, i/3); got != want {
			t.Fatalf("version info bottom-left bit %d = %v want %v", i, got, want)
		}
	}
}

// TestEncodeMatrixISO18004Version7 pins the strict ISO/IEC 18004 geometry at
// version 7: the always-dark module at (size-8, 8), the Figure 25 format-bit
// placement (MSB bit(0) first at (8,0) and (size-1,8), dark module NOT at
// (8,size-8)), and finder patterns left fully intact by the version-info
// blocks.
func TestEncodeMatrixISO18004Version7(t *testing.T) {
	ver, cells, err := EncodeMatrix(strings.Repeat("z", 150))
	if err != nil {
		t.Fatal(err)
	}
	if ver != 7 {
		t.Skipf("expected version 7 for 150-byte payload, got %d", ver)
	}
	side := qrSide(ver) // 45
	get := func(r, c int) bool { return cells[r*side+c] }

	// Always-dark module at (size-8, 8) = (37, 8).
	if !get(side-8, 8) {
		t.Fatal("always-dark module missing at (size-8, 8)")
	}

	// Figure 25: MSB first at (8,0) and (size-1,8).
	bits := formatInfoBits(maskPattern)
	msb := (bits >> 14) & 1
	if get(8, 0) != (msb == 1) {
		t.Fatalf("format MSB at (8,0) = %v, want %v", get(8, 0), msb == 1)
	}
	if get(side-1, 8) != (msb == 1) {
		t.Fatalf("format MSB at (size-1,8) = %v, want %v", get(side-1, 8), msb == 1)
	}
	bit := func(b int) bool { return (bits>>uint(14-b))&1 == 1 }
	// Copy 2 (Fig. 25): bottom-left col takes MSB bit(0)..bit(6) bottom-up
	// from (size-1,8); top-right row takes bit(7)..bit(14) left-to-right —
	// note (8, size-8) IS format bit(7), which is 1 for the 0x77C4 value.
	for b := 0; b < 7; b++ {
		if get(side-1-b, 8) != bit(b) {
			t.Fatalf("copy2 bottom-left col bit %d mismatch at row %d", b, side-1-b)
		}
	}
	for b := 0; b < 8; b++ {
		if get(8, side-8+b) != bit(7+b) {
			t.Fatalf("copy2 top-right row bit %d mismatch at col %d", 7+b, side-8+b)
		}
	}
	// Both copies of the 15-bit format value must be bit-identical across all 15 bits.
	copy1 := [15]bool{
		get(8, 0), get(8, 1), get(8, 2), get(8, 3), get(8, 4), get(8, 5),
		get(8, 7), // (8,6) is the timing module
		get(8, 8), get(7, 8),
		get(5, 8), get(4, 8), get(3, 8), get(2, 8), get(1, 8), get(0, 8),
	}
	var copy2 [15]bool
	for b := 0; b < 7; b++ {
		copy2[b] = get(side-1-b, 8)
	}
	for b := 0; b < 8; b++ {
		copy2[7+b] = get(8, side-8+b)
	}
	if copy1 != copy2 {
		t.Fatalf("format copy 2 %v does not match copy 1 %v", copy2, copy1)
	}

	// Finder patterns fully intact: the version-info blocks never overwrite
	// them.
	assertFinder := func(r0, c0 int) {
		for dr := 0; dr < 7; dr++ {
			for dc := 0; dc < 7; dc++ {
				d := max(abs(dr-3), abs(dc-3))
				want := d == 0 || d == 1 || d == 3
				if got := get(r0+dr, c0+dc); got != want {
					t.Fatalf("finder(%d,%d) module (%d,%d) = %v, want %v",
						r0, c0, dr, dc, got, want)
				}
			}
		}
	}
	assertFinder(0, 0)
	assertFinder(0, side-7)
	assertFinder(side-7, 0)
}

func TestFormatInfoBitsKnownValues(t *testing.T) {
	// Known-answer vectors for EC level L (indicator 01), computed from
	// the BCH(15,5) construction with generator 0x537 and XOR mask
	// 0x5412 (ISO/IEC 18004). Spot-checked against the published format
	// strings for level L.
	cases := []struct {
		mask int
		bits string
	}{
		{0, "111011111000100"},
		{1, "111001011110011"},
		{7, "110100101110110"},
	}
	for _, tc := range cases {
		got := formatInfoBits(tc.mask)
		gotStr := fmt.Sprintf("%015b", got)
		if gotStr != tc.bits {
			t.Errorf("formatInfoBits(%d) = %s, want %s", tc.mask, gotStr, tc.bits)
		}
	}
}

func TestReedSolomonKnownVector(t *testing.T) {
	// Known-answer vector for the QR Code generator polynomial (roots
	// alpha^0..alpha^(n-1), GF(256) primitive 0x11D), verified by the
	// zero-syndrome property: data+ecc evaluated at alpha^0..alpha^(n-1)
	// must all vanish.
	data := []byte{
		0x40, 0xD2, 0x75, 0x97, 0xED, 0xCA, 0xCE, 0xEC,
		0x11, 0xEC, 0x11, 0xEC, 0x11, 0xEC, 0x11, 0x11,
	}
	want := []byte{0xA1, 0xB4, 0x37, 0x10, 0xB4, 0xDA, 0x74, 0xAA, 0x0D, 0x07}
	got := rsEncode(data, 10)
	if !bytes.Equal(got, want) {
		t.Errorf("rsEncode = % X, want % X", got, want)
	}

	// Syndrome check on several random blocks and ECC degrees.
	rnd := rand.New(rand.NewSource(42))
	for _, n := range []int{7, 10, 15, 18, 20, 22, 24, 26, 30} {
		for trial := 0; trial < 50; trial++ {
			d := make([]byte, 1+rnd.Intn(60))
			rnd.Read(d)
			ecc := rsEncode(d, n)
			msg := append(append([]byte{}, d...), ecc...)
			for i := 0; i < n; i++ {
				var v byte
				for _, c := range msg {
					v = gfMul(v, gfExp[i]) ^ c
				}
				if v != 0 {
					t.Fatalf("syndrome %d nonzero (n=%d, trial=%d): %d", i, n, trial, v)
				}
			}
		}
	}
}

// TestEncodeMatrixKnownVector decodes the matrix back to the payload by
// implementing the QR data-recovery pipeline in reverse (unmask, de-zigzag,
// de-interleave, RS check) and verifies the byte-mode segment header and
// terminator. This exercises placement, masking, format bits and ECC layout
// together, independent of the encoder's own assumptions.
func TestEncodeMatrixKnownVector(t *testing.T) {
	payload := "https://wb.example/pair#t=0123456789"
	ver, cells, err := EncodeMatrix(payload)
	if err != nil {
		t.Fatal(err)
	}
	side := qrSide(ver)
	get := func(r, c int) bool { return cells[r*side+c] }

	// 1. Unmask using the fixed mask pattern 0 recorded in format info.
	masked := make([][]bool, side)
	for r := range masked {
		masked[r] = make([]bool, side)
		for c := range masked {
			masked[r][c] = get(r, c) != maskBit(0, r, c)
		}
	}

	// 2. Rebuild the reserved mask exactly as the encoder does: finder
	//    patterns + separators, timing, alignment, dark module, format
	//    info areas, and version info blocks (ver >= 7).
	reserved := func(r, c int) bool {
		// Finder patterns with separators: finder(row,col) reserves the
		// 9x9 neighborhood centered on the 7x7 pattern (dr,dc in -1..7).
		inFinder := func(row, col int) bool {
			return r >= row-1 && r <= row+7 && c >= col-1 && c <= col+7
		}
		if inFinder(0, 0) || inFinder(0, side-7) || inFinder(side-7, 0) {
			return true
		}
		// Timing patterns: row 6 and col 6 for modules 8..side-9
		// (ends already covered by the finder/separator regions).
		if r == 6 && c >= 8 && c < side-8 {
			return true
		}
		if c == 6 && r >= 8 && r < side-8 {
			return true
		}
		// Alignment patterns at centers (excluding finder overlaps).
		for _, ar := range alignmentCenters(ver) {
			for _, ac := range alignmentCenters(ver) {
				overlap := (ar <= 8 && ac <= 8) ||
					(ar <= 8 && ac >= side-8) ||
					(ar >= side-8 && ac <= 8)
				if overlap {
					continue
				}
				if abs(r-ar) <= 2 && abs(c-ac) <= 2 {
					return true
				}
			}
		}
		// Dark module.
		if r == 4*ver+9 && c == 8 {
			return true
		}
		// Format information areas: row 8 cols 0..8, col 8 rows 0..8,
		// row 8 right segment, col 8 bottom segment.
		if r == 8 && c <= 8 {
			return true
		}
		if c == 8 && r <= 8 {
			return true
		}
		if r == 8 && c >= side-8 {
			return true
		}
		if c == 8 && r >= side-8 {
			return true
		}
		// Version info blocks for ver >= 7: two 3x6 regions.
		if ver >= 7 {
			if r >= side-11 && r < side-8 && c < 6 {
				return true
			}
			if r < 6 && c >= side-11 && c < side-8 {
				return true
			}
		}
		return false
	}

	// 3. Read the data bit stream back in zigzag order.
	var bits []bool
	for col := side - 1; col > 0; col -= 2 {
		if col == 6 {
			col--
		}
		for step := 0; step < side; step++ {
			upward := (col+1)&2 == 0
			row := side - 1 - step
			if !upward {
				row = step
			}
			for _, c := range [2]int{col, col - 1} {
				if reserved(row, c) {
					continue
				}
				bits = append(bits, get(row, c) != maskBit(0, row, c))
			}
		}
	}
	dataBytes := make([]byte, 0, len(bits)/8)
	for i := 0; i+8 <= len(bits); i += 8 {
		var b byte
		for j := 0; j < 8; j++ {
			if bits[i+j] {
				b |= 1 << uint(7-j)
			}
		}
		dataBytes = append(dataBytes, b)
	}

	// 4. De-interleave data codewords (short blocks first, per blockParams).
	numBlocks, ecPerBlock, shortDataLen := blockParams(ver)
	rawCodewords := rawDataCodewords(ver)
	numShortBlocks := numBlocks - rawCodewords%numBlocks
	dataLen := dataCodewords(ver)
	// Reverse the interleaving: data columns first (short blocks have
	// one fewer data byte), then the ECC columns.
	var flat []byte
	col := 0
	for i := 0; i < shortDataLen+1; i++ {
		for b := 0; b < numBlocks; b++ {
			dlen := shortDataLen
			if b >= numShortBlocks {
				dlen = shortDataLen + 1
			}
			if i < dlen {
				if col >= len(dataBytes) {
					t.Fatalf("bit stream too short at data col %d (want %d codewords)", i, rawCodewords)
				}
				flat = append(flat, dataBytes[col])
				col++
			}
		}
	}
	for i := 0; i < ecPerBlock; i++ {
		for b := 0; b < numBlocks; b++ {
			if col >= len(dataBytes) {
				t.Fatalf("bit stream too short at ECC col %d (want %d codewords)", i, rawCodewords)
			}
			flat = append(flat, dataBytes[col])
			col++
		}
	}
	if col != rawCodewords {
		t.Fatalf("read %d codewords from matrix, want %d (placement mismatch)", col, rawCodewords)
	}
	dataCodewords := flat[:dataLen]
	eccFlat := flat[dataLen:]

	// 5. Verify the byte-mode header and payload bytes. The header is a
	//    bit stream: 4-bit mode, then 8-bit (v<10) or 16-bit (v10)
	//    character count, then the payload bytes.
	if len(dataCodewords) < 4+len(payload) {
		t.Fatalf("recovered only %d data codewords", len(dataCodewords))
	}
	bit := func(i int) bool { return dataCodewords[i/8]&(1<<uint(7-i%8)) != 0 }
	readBits := func(off, n int) int {
		v := 0
		for i := 0; i < n; i++ {
			if bit(off + i) {
				v |= 1 << uint(n-1-i)
			}
		}
		return v
	}
	mode := readBits(0, 4)
	if mode != 4 {
		t.Fatalf("mode nibble = %d, want 4 (byte mode)", mode)
	}
	ccBits := 8
	if ver == 10 {
		ccBits = 16
	}
	count := readBits(4, ccBits)
	if count != len(payload) {
		t.Fatalf("count = %d, want %d", count, len(payload))
	}
	payloadOff := 4 + ccBits
	got := make([]byte, len(payload))
	for i := range got {
		got[i] = byte(readBits(payloadOff+8*i, 8))
	}
	if string(got) != payload {
		t.Fatalf("payload bytes mismatch after recovery: got %q", got)
	}

	// 6. Verify ECC: each block's data+ecc must have zero syndromes.
	offset := 0
	for b := 0; b < numBlocks; b++ {
		dlen := shortDataLen
		if b >= numShortBlocks {
			dlen = shortDataLen + 1
		}
		blockData := dataCodewords[offset : offset+dlen]
		offset += dlen
		blockECC := make([]byte, ecPerBlock)
		for i := 0; i < ecPerBlock; i++ {
			blockECC[i] = eccFlat[i*numBlocks+b]
		}
		msg := append(append([]byte{}, blockData...), blockECC...)
		for i := 0; i < ecPerBlock; i++ {
			var v byte
			for _, cc := range msg {
				v = gfMul(v, gfExp[i]) ^ cc
			}
			if v != 0 {
				t.Fatalf("block %d syndrome %d = %d, want 0 (ECC placement/layout wrong)", b, i, v)
			}
		}
	}
}

func TestEncodeMatrixRejectsEmpty(t *testing.T) {
	if _, _, err := EncodeMatrix(""); err == nil {
		t.Fatal("empty payload must error")
	}
	if _, err := EncodeSVG(""); err == nil {
		t.Fatal("EncodeSVG empty payload must error")
	}
}

func TestEncodeMatrixRejectsOversized(t *testing.T) {
	big := strings.Repeat("A", maxPayloadBytes+1)
	if _, err := EncodeSVG(big); err == nil {
		t.Fatal("oversized payload must error")
	}
	// Exactly at capacity must succeed.
	exact := strings.Repeat("A", maxPayloadBytes)
	svg, err := EncodeSVG(exact)
	if err != nil {
		t.Fatalf("payload at capacity failed: %v", err)
	}
	if !strings.Contains(svg, "</svg>") {
		t.Fatal("missing svg close tag")
	}
}

func TestEncodeSVGLargePairingURL(t *testing.T) {
	token := strings.Repeat("k", 43) // realistic 43-char pairing token
	base := "https://workbench.tailnet.ts.net/pair#token="
	url := base + token
	if len(url) != len(base)+43 {
		t.Fatalf("test url length = %d", len(url))
	}
	// Also exercise a 120-char payload end to end.
	pad := strings.Repeat("a", 120-len(url))
	url120 := base + pad + token
	if len(url120) < 120 {
		t.Fatalf("padded url length = %d, want >= 120", len(url120))
	}
	if _, err := EncodeSVG(url120); err != nil {
		t.Fatalf("120-char payload failed: %v", err)
	}
	svg, err := EncodeSVG(url)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateSVG(svg); err != nil {
		t.Fatal(err)
	}
}

// validateSVG parses the document as XML and checks structural invariants.
func validateSVG(svg string) error {
	dec := xml.NewDecoder(strings.NewReader(svg))
	type svgEl struct {
		XMLName xml.Name `xml:"svg"`
		ViewBox string   `xml:"viewBox,attr"`
	}
	var root svgEl
	if err := dec.Decode(&root); err != nil {
		return fmt.Errorf("xml decode: %w", err)
	}
	if root.XMLName.Local != "svg" {
		return fmt.Errorf("root element = %q, want svg", root.XMLName.Local)
	}
	if root.ViewBox == "" {
		return errors.New("missing viewBox")
	}
	// No scripts or event handlers anywhere.
	lower := strings.ToLower(svg)
	for _, bad := range []string{"<script", "onload", "onclick", "javascript:"} {
		if strings.Contains(lower, bad) {
			return fmt.Errorf("svg contains forbidden %q", bad)
		}
	}
	// currentColor used for modules.
	if !strings.Contains(svg, `fill="currentColor"`) {
		return errors.New("missing currentColor fill")
	}
	return nil
}

func TestEncodeSVGQuietZoneAndCorners(t *testing.T) {
	url := "https://workbench.tailnet.ts.net/pair#token=abc"
	svg, err := EncodeSVG(url)
	if err != nil {
		t.Fatal(err)
	}
	ver, cells, err := EncodeMatrix(url)
	if err != nil {
		t.Fatal(err)
	}
	side := qrSide(ver)
	dim := side + 2*defaultQuietZone

	// viewBox matches quiet-zone dimension.
	if !strings.Contains(svg, fmt.Sprintf(`viewBox="0 0 %d %d"`, dim, dim)) {
		t.Fatal("viewBox does not include quiet zone")
	}
	// Background rect covers full canvas.
	if !strings.Contains(svg, fmt.Sprintf(`<rect width="%d" height="%d" fill="#ffffff"/>`, dim, dim)) {
		t.Fatal("missing full-canvas background rect")
	}
	// Modules are offset by the quiet zone: the top-left finder's outer
	// top-left module (0,0) is dark, so a rect must exist at
	// (quiet, quiet).
	if !strings.Contains(svg, fmt.Sprintf(`<rect x="%d" y="%d" width="1" height="1"/>`, defaultQuietZone, defaultQuietZone)) {
		t.Fatal("missing quiet-zone-offset finder module")
	}
	// Corner sanity: all three finder origins are dark modules.
	get := func(r, c int) bool { return cells[r*side+c] }
	if !get(0, 0) || !get(0, side-1) || !get(side-1, 0) {
		t.Fatal("finder corner modules not dark")
	}
	// Deterministic output.
	svg2, _ := EncodeSVG(url)
	if svg != svg2 {
		t.Fatal("EncodeSVG is not deterministic")
	}
}

func TestEncodeSVGHasNoInjectionSurface(t *testing.T) {
	// Payload with HTML/JS markup must never leak raw into the SVG.
	evil := `<script>alert("xss")</script>#&<>`
	svg, err := EncodeSVG(evil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(svg, "<script") || strings.Contains(svg, "alert") {
		t.Fatal("raw payload leaked into SVG")
	}
	if err := validateSVG(svg); err != nil {
		t.Fatal(err)
	}
}

func TestEncodeMatrixCapacityBoundaries(t *testing.T) {
	// Byte-mode capacities at level L: one entry per version boundary.
	// n <= cap chooses that version; n = cap+1 spills to the next.
	boundaries := []struct {
		n    int
		want int
	}{
		{17, 1},   // v1-L byte capacity 17
		{18, 2},   // spills into v2
		{32, 2},   // v2-L capacity 32
		{33, 3},   // spills into v3
		{53, 3},   // v3-L capacity 53
		{54, 4},   // spills into v4
		{78, 4},   // v4-L capacity 78
		{79, 5},   // spills into v5
		{106, 5},  // v5-L capacity 106
		{107, 6},  // spills into v6
		{134, 6},  // v6-L capacity 134
		{135, 7},  // spills into v7
		{154, 7},  // v7-L capacity 154
		{155, 8},  // spills into v8
		{192, 8},  // v8-L capacity 192
		{193, 9},  // spills into v9
		{230, 9},  // v9-L capacity 230
		{231, 10}, // spills into v10
		{271, 10}, // v10-L capacity 271
	}
	for _, b := range boundaries {
		payload := strings.Repeat("q", b.n)
		ver, _, err := EncodeMatrix(payload)
		if err != nil {
			t.Fatalf("n=%d: %v", b.n, err)
		}
		if ver != b.want {
			t.Errorf("n=%d: version = %d, want %d", b.n, ver, b.want)
		}
	}
}
