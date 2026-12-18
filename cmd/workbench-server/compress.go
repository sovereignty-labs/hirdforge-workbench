package main

// NBR Track N1: HTTP gzip compression + weak ETag/304 revalidation.
//
// Two wins, one middleware:
//
//  1. gzip: text-shaped responses (JSON, text/*, JS, SVG, wasm) are
//     gzipped at BestSpeed — near-zero CPU, 70–85% wire-byte reduction —
//     for clients that say Accept-Encoding: gzip. WebSocket upgrades, SSE,
//     the voice speak route, audio/image binaries, 204/304/HEAD, and
//     responses that already carry a Content-Encoding (the opt-in
//     writeJSONCompressed routes) pass through untouched, and the wrapper
//     preserves http.Hijacker and http.Flusher so upgrades and streaming
//     handlers keep working.
//
//  2. weak ETag + If-None-Match -> 304: idempotent 200 OK GETs under /api/v1/
//     with a JSON body of at least 256 bytes (unless the handler set no-store)
//     get a weak ETag (W/"<first-16-hex-of-sha256>") and
//     Cache-Control: private, no-cache (so no shared proxy ever caches
//     authenticated JSON). A repeat poll carrying If-None-Match answers 304
//     with an empty body — 100% of the body bytes saved even when the client
//     said Accept-Encoding: identity, which gzip alone never does.
//
// The middleware never double-compresses: a handler that already set
// Content-Encoding is detected at WriteHeader and passed straight through.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
)

const (
	// minGzipBodyBytes is the floor below which gzipping costs more than it
	// saves: deflate framing alone is ~23 bytes, and tiny JSON bodies gain
	// little after it.
	minGzipBodyBytes = 512

	// minETagBodyBytes is the smallest JSON body worth an ETag: hashing and
	// the revalidation round trip must not cost more than the bytes they
	// save.
	minETagBodyBytes = 256
)

// gzipWriterPool recycles *gzip.Writer instances (Reset replaces their sink,
// Close flushes without releasing it), so a busy server allocates one writer
// per core instead of one per response.
var gzipWriterPool = sync.Pool{
	New: func() any {
		gz, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
		return gz
	},
}

// compressMiddleware wraps the root HTTP handler with gzip compression and
// weak-ETag revalidation. It is the outermost wrapper in newHandler.
func compressMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if skipCompressionRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		cw := newCompressWriter(w, r)
		next.ServeHTTP(cw, r)
		cw.finish()
	})
}

// skipCompressionRequest reports whether the request must never be wrapped
// in buffering at all: WebSocket upgrades (the hijacked connection bypasses
// any body machinery), SSE (text/event-stream Accept), the thread events
// route, and the voice speak route. Audio/* is caught later by content type.
func skipCompressionRequest(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return true
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		return true
	}
	if strings.HasSuffix(r.URL.Path, "/events") {
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/voice/speak") {
		return true
	}
	return false
}

// mediaTypeOf extracts the bare media type from a Content-Type header value.
func mediaTypeOf(contentType string) string {
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return strings.TrimSpace(strings.Split(contentType, ";")[0])
	}
	return media
}

// gzipEligibleContent reports whether a media type benefits from compression.
func gzipEligibleContent(media string) bool {
	switch media {
	case "application/json", "application/javascript", "image/svg+xml", "application/wasm":
		return true
	}
	if strings.HasPrefix(media, "text/") || strings.HasSuffix(media, "+json") {
		return true
	}
	return false
}

// gzipBlockedContent reports whether a media type must never be compressed:
// already-compressed images and all audio are incompressible or streamed.
func gzipBlockedContent(media string) bool {
	switch media {
	case "image/png", "image/jpeg", "image/webp":
		return true
	}
	return strings.HasPrefix(media, "audio/")
}

func isJSONContent(media string) bool {
	return media == "application/json" || strings.HasSuffix(media, "+json")
}

// compressWriter buffers compressible / ETag-eligible responses so the body
// size and gzip decision can be made before a single byte reaches the wire.
// Everything else passes straight through, including Hijack and Flush.
type compressWriter struct {
	http.ResponseWriter
	r            *http.Request
	wantGzip     bool // client accepts gzip
	etagEligible bool // GET under /api/v1/
	decided      bool // WriteHeader ran
	hijacked     bool // Hijack took over the connection
	compressible bool // decided content type is gzip-eligible
	compress     bool // deferred gzip decision (needs the body size)
	bufMode      bool // body is being buffered in buf
	status       int
	buf          bytes.Buffer
}

func newCompressWriter(w http.ResponseWriter, r *http.Request) *compressWriter {
	if skipCompressionRequest(r) {
		return &compressWriter{ResponseWriter: w, r: r}
	}
	return &compressWriter{
		ResponseWriter: w,
		r:              r,
		etagEligible:   r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/"),
		wantGzip:       acceptsGzip(r),
	}
}

func (cw *compressWriter) WriteHeader(status int) {
	if cw.decided {
		cw.ResponseWriter.WriteHeader(status)
		return
	}
	cw.decided = true
	cw.status = status

	// 204/304 never carry a body; HEAD never reaches one either.
	if status == http.StatusNoContent || status == http.StatusNotModified || cw.r.Method == http.MethodHead {
		cw.ResponseWriter.WriteHeader(status)
		return
	}
	if !cw.etagEligible && !cw.wantGzip {
		cw.ResponseWriter.WriteHeader(status)
		return
	}
	hdr := cw.Header()
	if hdr.Get("Content-Encoding") != "" {
		// Already compressed upstream (writeJSONCompressed routes): never
		// double-compress.
		cw.ResponseWriter.WriteHeader(status)
		return
	}
	media := mediaTypeOf(hdr.Get("Content-Type"))
	compressible := gzipEligibleContent(media) && !gzipBlockedContent(media)
	if compressible {
		cw.compressible = true
		cw.compress = cw.wantGzip
	}
	if !cw.compressible && !(cw.etagEligible && isJSONContent(media)) {
		cw.ResponseWriter.WriteHeader(status)
		return
	}
	// Buffer the body: the gzip decision needs the true size, and the ETag
	// needs the exact uncompressed bytes.
	cw.bufMode = true
}

func (cw *compressWriter) Write(p []byte) (int, error) {
	if !cw.decided {
		cw.WriteHeader(http.StatusOK)
	}
	if cw.bufMode {
		return cw.buf.Write(p)
	}
	return cw.ResponseWriter.Write(p)
}

// Flush preserves the streaming interface. Buffered bodies are already whole
// by flush time in practice (SSE is skipped at the request seam), so this
// only forwards the flush.
func (cw *compressWriter) Flush() {
	if f, ok := cw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack preserves the WebSocket interface: upgrade requests are skipped
// before wrapping, so this only ever delegates to an untouched sink.
func (cw *compressWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := cw.ResponseWriter.(http.Hijacker); ok {
		conn, rw, err := h.Hijack()
		if err == nil {
			cw.hijacked = true
		}
		return conn, rw, err
	}
	return nil, nil, http.ErrNotSupported
}

// finish emits whatever WriteHeader/Write deferred: the 304 revalidation,
// the pooled gzip body, or the buffered plain body.
func (cw *compressWriter) finish() {
	if cw.hijacked {
		return
	}
	if !cw.decided {
		cw.ResponseWriter.WriteHeader(http.StatusOK)
		return
	}
	if !cw.bufMode {
		return
	}
	body := cw.buf.Bytes()

	// Weak ETag + If-None-Match revalidation for idempotent 200 OK JSON GETs.
	// Respect explicit no-store headers from handlers (e.g. sensitive endpoints)
	// and always mark private so no shared proxy caches authenticated JSON.
	ccLower := strings.ToLower(cw.Header().Get("Cache-Control"))
	if cw.etagEligible && cw.status == http.StatusOK && !strings.Contains(ccLower, "no-store") &&
		len(body) >= minETagBodyBytes && isJSONContent(mediaTypeOf(cw.Header().Get("Content-Type"))) {
		sum := sha256.Sum256(body)
		etag := `W/"` + hex.EncodeToString(sum[:])[:16] + `"`
		cw.Header().Set("ETag", etag)
		cw.Header().Set("Cache-Control", "private, no-cache")
		if inm := strings.TrimSpace(cw.r.Header.Get("If-None-Match")); inm != "" && etagMatches(inm, etag) {
			cw.Header().Del("Content-Type")
			cw.Header().Del("Content-Length")
			cw.ResponseWriter.WriteHeader(http.StatusNotModified)
			return
		}
	}

	if cw.compress && cw.compressible && len(body) >= minGzipBodyBytes {
		hdr := cw.Header()
		hdr.Set("Content-Encoding", "gzip")
		hdr.Add("Vary", "Accept-Encoding")
		hdr.Del("Content-Length") // stale: the wire body is now a different length
		cw.ResponseWriter.WriteHeader(cw.status)
		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(cw.ResponseWriter)
		_, _ = gz.Write(body)
		_ = gz.Close()
		gzipWriterPool.Put(gz)
		return
	}

	hdr := cw.Header()
	if cw.compressible {
		hdr.Add("Vary", "Accept-Encoding")
	}
	cw.ResponseWriter.WriteHeader(cw.status)
	_, _ = cw.ResponseWriter.Write(body)
}

// etagMatches reports whether an If-None-Match header value (possibly a
// comma-separated list, possibly "*") matches the computed weak ETag. Weak
// comparison semantics: only the opaque tag matters, not the W/ prefix.
func etagMatches(inm, etag string) bool {
	tag := strings.TrimPrefix(etag, "W/")
	for _, cand := range strings.Split(inm, ",") {
		cand = strings.TrimSpace(cand)
		if cand == "*" {
			return true
		}
		if strings.TrimPrefix(cand, "W/") == tag {
			return true
		}
	}
	return false
}
