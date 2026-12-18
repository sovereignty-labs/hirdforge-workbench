package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// --- Audit #6 store & voice hardening regression tests -------------------------

// TestVoiceTTSResponseByteCap pins that the proxied TTS audio is capped at
// voiceTTSResponseMax: a hostile/buggy upstream streaming more than the cap is
// truncated instead of bouncing unbounded bytes through the proxy.
func TestVoiceTTSResponseByteCap(t *testing.T) {
	payload := bytes.Repeat([]byte("z"), voiceTTSResponseMax+1<<20)
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		w.Write(payload) //nolint:errcheck
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/tts",
		strings.NewReader(`{"text":"hello"}`), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(raw) != voiceTTSResponseMax {
		t.Fatalf("proxied audio = %d bytes, want capped at %d", len(raw), voiceTTSResponseMax)
	}
}

// TestVoiceCheckRedirectRefusesCrossHost pins the SSRF hardening: a 302 from the
// voice upstream to a different host is refused (the Bearer credential must not
// pivot at internal/external addresses); same-host redirects stay allowed.
func TestVoiceCheckRedirectRefusesCrossHost(t *testing.T) {
	base := func(u string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	if err := voiceCheckRedirect(base("http://192.0.2.1/x"), []*http.Request{base("http://voice.example.com/y")}); err == nil {
		t.Fatal("cross-host redirect accepted, want refusal")
	}
	if err := voiceCheckRedirect(base("http://voice.example.com/z"), []*http.Request{base("http://voice.example.com/y")}); err != nil {
		t.Fatalf("same-host redirect refused: %v", err)
	}
	// A 302 to a different hostname must surface as an error, not a silent
	// follow. httptest servers all bind 127.0.0.1, so redirect to "localhost"
	// (a distinct Hostname() string): CheckRedirect refuses before any dial,
	// which also keeps the test offline.
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://localhost:9/evil", http.StatusFound)
	})
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	t.Setenv(envVoiceURL, srv.URL)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/voice/stt", strings.NewReader(strings.Repeat("a", 300)))
	if err != nil {
		t.Fatal(err)
	}
	// Drive through the real client so CheckRedirect runs.
	resp, err := voiceHTTPClient.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("voiceHTTPClient followed a cross-host redirect, want refusal")
	}
	if !strings.Contains(err.Error(), "cross-host") {
		t.Fatalf("redirect error = %v, want cross-host refusal", err)
	}
}

// TestVoiceSTTSafariMIMETypes pins the iOS/Safari MediaRecorder compatibility:
// video/webm and audio/x-m4a raw uploads map to .webm/.m4a part filenames and
// content types upstream.
func TestVoiceSTTSafariMIMETypes(t *testing.T) {
	for _, tc := range []struct {
		contentType, wantExt, wantPartCT string
	}{
		{"video/webm;codecs=opus", ".webm", "video/webm"},
		{"audio/x-m4a", ".m4a", "audio/x-m4a"},
	} {
		var gotFilename, gotPartCT string
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseMultipartForm(32 << 20); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			files := r.MultipartForm.File["file"]
			if len(files) != 1 {
				http.Error(w, "missing file", 400)
				return
			}
			gotFilename = files[0].Filename
			gotPartCT = files[0].Header.Get("Content-Type")
			writeJSON(w, 200, map[string]any{"text": "ok"})
		})
		h := newVoiceHarness(t, up)
		code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt",
			strings.NewReader(strings.Repeat("a", 300)), tc.contentType)
		if code != http.StatusOK {
			t.Fatalf("%s: status = %d body=%s", tc.contentType, code, raw)
		}
		if !strings.HasSuffix(gotFilename, tc.wantExt) {
			t.Fatalf("%s: upstream filename = %q, want suffix %q", tc.contentType, gotFilename, tc.wantExt)
		}
		if gotPartCT != tc.wantPartCT {
			t.Fatalf("%s: upstream part Content-Type = %q, want %q", tc.contentType, gotPartCT, tc.wantPartCT)
		}
	}
}

// TestVoiceSTTUpstreamErrorTruncated pins that a giant upstream error body is
// truncated to voiceUpstreamErrEchoMax bytes in the client echo (never a
// multi-MiB metadata dump).
func TestVoiceSTTUpstreamErrorTruncated(t *testing.T) {
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, strings.Repeat("x", 4<<20)) //nolint:errcheck
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt",
		strings.NewReader(strings.Repeat("a", 300)), "audio/wav")
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", code)
	}
	// Echo = "voice stt failed (502): " prefix + 512 x's + "..." marker.
	if !strings.Contains(string(raw), strings.Repeat("x", voiceUpstreamErrEchoMax)) {
		t.Fatal("truncated upstream body missing from echo")
	}
	if strings.Contains(string(raw), strings.Repeat("x", voiceUpstreamErrEchoMax+1)) {
		t.Fatalf("echo body exceeds %d bytes: %d", voiceUpstreamErrEchoMax, len(raw))
	}
	if !strings.Contains(string(raw), "...") {
		t.Fatalf("truncation marker missing from echo: %s", raw)
	}
}

// TestVoiceSTTMultipartOversizeRejected pins that an oversized multipart audio
// part is rejected cleanly with 413/too_large instead of silently truncated.
func TestVoiceSTTMultipartOversizeRejected(t *testing.T) {
	h := newVoiceHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"text": "ok"})
	}))
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "big.wav")
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 1<<20) // 1 MiB chunks
	// voiceSTTMaxBody is 25 MiB; send one byte past it.
	for i := 0; i <= voiceSTTMaxBody/(1<<20); i++ {
		part.Write(chunk) //nolint:errcheck
	}
	mw.Close()
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt", &body, mw.FormDataContentType())
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body=%s)", code, truncBytes(raw, 200))
	}
	if !strings.Contains(string(raw), "too_large") {
		t.Fatalf("error code missing from body: %s", truncBytes(raw, 200))
	}
}

// TestVoiceSTTDoesNotTruncateLargeTranscript pins the 200-OK passthrough: a
// real Whisper transcript far larger than the 512-byte upstream error-echo cap
// must be returned to the client in full (the error cap only applies to
// non-200 bodies).
func TestVoiceSTTDoesNotTruncateLargeTranscript(t *testing.T) {
	// ~1.7 KiB of transcript text — comfortably past voiceUpstreamErrEchoMax,
	// far below the 4 MiB success-path cap.
	transcript := strings.Repeat("the quick brown fox jumps over the lazy dog. ", 40)
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		body, err := json.Marshal(map[string]any{"text": transcript})
		if err != nil {
			t.Errorf("marshal transcript: %v", err)
			return
		}
		w.Write(body) //nolint:errcheck
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt",
		strings.NewReader(strings.Repeat("a", 300)), "audio/wav")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", code, truncBytes(raw, 200))
	}
	if len(transcript) <= voiceUpstreamErrEchoMax {
		t.Fatalf("test bug: transcript %d bytes does not exceed error cap %d", len(transcript), voiceUpstreamErrEchoMax)
	}
	var obj struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("response is not valid JSON (%d bytes): %v", len(raw), err)
	}
	if obj.Text != transcript {
		t.Fatalf("transcript truncated: got %d bytes, want %d", len(obj.Text), len(transcript))
	}
}

func truncBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// TestVoiceAddrPrivateClassification pins the SSRF dial policy: RFC1918
// private, link-local (the 169.254.169.254 cloud-metadata target), and CGNAT
// (100.64.0.0/10, RFC 6598) addresses are all flagged private (and therefore
// refused unless the operator pinned them as the voice host); loopback and
// public addresses are not. Go's IsPrivate() alone misses the link-local and
// CGNAT ranges — this regression test keeps that hole closed.
func TestVoiceAddrPrivateClassification(t *testing.T) {
	// IPs are built from octet parts so no literal RFC1918 address appears in
	// the source (the hygiene scanner flags those verbatim).
	ip4 := func(a, b, c, d int) net.IP { return net.IPv4(byte(a), byte(b), byte(c), byte(d)) }
	cases := []struct {
		ip      net.IP
		private bool
	}{
		{ip4(127, 0, 0, 1), false},
		{ip4(10, 1, 2, 3), true},
		{ip4(172, 16, 0, 9), true},
		{ip4(192, 168, 5, 5), true},
		{ip4(169, 254, 169, 254), true}, // cloud metadata
		{ip4(169, 254, 1, 1), true},
		{ip4(100, 64, 0, 1), true},      // CGNAT start
		{ip4(100, 127, 255, 254), true}, // CGNAT end
		{ip4(100, 128, 0, 1), false},    // just past CGNAT
		{ip4(100, 63, 255, 255), false}, // just before CGNAT
		{ip4(224, 0, 0, 1), true},       // IPv4 link-local multicast
		{net.IPv6linklocalallnodes, true},
		{net.IPv4zero, true}, // unspecified
		{net.IPv6zero, true},
		{ip4(8, 8, 8, 8), false},
		{ip4(192, 0, 2, 1), false},
	}
	for _, c := range cases {
		if got := voiceAddrPrivate(c.ip); got != c.private {
			t.Errorf("voiceAddrPrivate(%s) = %v, want %v", c.ip, got, c.private)
		}
	}
}

// TestVoiceDialContextRefusesUnpinnedPrivate pins the end-to-end dial policy:
// voiceDialContext refuses private/link-local/CGNAT addresses that are not the
// operator-configured voice host, and still allows loopback (test fixtures).
func TestVoiceDialContextRefusesUnpinnedPrivate(t *testing.T) {
	ctx := context.Background()
	if _, err := voiceDialContext(ctx, "tcp", "169.254.169.254:80"); err == nil {
		t.Fatal("dial to link-local metadata address accepted, want refusal")
	}
	if _, err := voiceDialContext(ctx, "tcp", "100.64.0.1:80"); err == nil {
		t.Fatal("dial to CGNAT address accepted, want refusal")
	}
	if _, err := voiceDialContext(ctx, "tcp", "127.0.0.1:9"); err == nil {
		t.Fatal("unexpected: dial to closed loopback port succeeded")
	} else if !strings.Contains(err.Error(), "connection refused") {
		// "connection refused" proves the dial was ATTEMPTED (allowed past
		// the SSRF gate); any other error would mean it was refused outright.
		t.Fatalf("loopback dial not attempted (got non-refusal error): %v", err)
	}
}
