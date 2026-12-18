package main

import (
	"compress/flate"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// wsDeltaCoalesceWindow bounds the added latency of server-side delta
// coalescing (NBR N2): a pending delta group is flushed at most this long
// after the last delta of the group (25ms ≈ 40fps — imperceptible in the UI).
const wsDeltaCoalesceWindow = 25 * time.Millisecond

// wsDeltaCoalesceMaxBytes is the accumulated-delta flush trigger (NBR N2):
// once a pending group's merged text exceeds this many bytes it goes out at
// once, bounding the pump's memory and the client's render backlog.
const wsDeltaCoalesceMaxBytes = 4096

// wsPingInterval sends periodic WebSocket control pings so idle /events
// streams stay open through reverse proxies (nginx, Caddy, K8s Ingress,
// Tailscale Serve) whose default proxy_read_timeout is 60s.
const wsPingInterval = 25 * time.Second

// normalizeOriginHost lowercases host and strips the default port for scheme
// (:80 for http, :443 for https) so "workbench.example.test" and
// "workbench.example.test:443" compare equal under https.
func normalizeOriginHost(host, scheme string) string {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "" {
		return ""
	}
	if hn, port, err := net.SplitHostPort(h); err == nil {
		if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
			if strings.Contains(hn, ":") {
				return "[" + hn + "]"
			}
			return hn
		}
		return h
	}
	return h
}

// parseForwardedHost extracts the first host=... parameter from an RFC 7239
// Forwarded header (e.g. `for=1.2.3.4;proto=https;host="workbench.example.test"`).
func parseForwardedHost(hdr string) string {
	first := hdr
	if idx := strings.IndexByte(first, ','); idx >= 0 {
		first = first[:idx]
	}
	for _, part := range strings.Split(first, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "host") {
			continue
		}
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"`)
		return v
	}
	return ""
}

// isDesktopWebViewOrigin reports whether origin is one of the unforgeable
// built-in desktop WebView origins (Tauri). Remote web pages in a browser can
// never send these origins.
func isDesktopWebViewOrigin(origin string) bool {
	switch strings.ToLower(strings.TrimSpace(origin)) {
	case "tauri://localhost", "http://tauri.localhost", "https://tauri.localhost":
		return true
	default:
		return false
	}
}

// checkWSOrigin enforces same-origin on browser-initiated WebSocket upgrades
// (CSWSH defense) while supporting:
//   - non-browser clients that omit Origin,
//   - direct HTTP/HTTPS and TLS-terminating reverse proxies (where r.TLS == nil
//     but Origin is https://<host> matching Host, X-Forwarded-Host, Forwarded
//     host=, or configured PublicURL, with default :80/:443 ports normalized),
//   - built-in desktop WebView origins (tauri://localhost, http(s)://tauri.localhost).
//
// Cross-origin browser pages (e.g. Origin: https://evil.example) are strictly
// rejected with 403 regardless of whether an Authorization header is present.
func (s *Server) checkWSOrigin(r *http.Request) bool {
	pub := ""
	if s != nil {
		pub = s.cfg.PublicURL
	}
	return checkWSOriginWithPublicURL(r, pub)
}

func checkWSOriginWithPublicURL(r *http.Request, publicURL string) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	if isDesktopWebViewOrigin(origin) {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	originHost := normalizeOriginHost(u.Host, scheme)
	if originHost == "" {
		return false
	}
	if reqHost := normalizeOriginHost(r.Host, scheme); reqHost != "" && originHost == reqHost {
		return true
	}
	if xfh := r.Header.Get("X-Forwarded-Host"); xfh != "" {
		first := xfh
		if idx := strings.IndexByte(first, ','); idx >= 0 {
			first = first[:idx]
		}
		if fh := normalizeOriginHost(first, scheme); fh != "" && originHost == fh {
			return true
		}
	}
	if fwd := r.Header.Get("Forwarded"); fwd != "" {
		if fh := normalizeOriginHost(parseForwardedHost(fwd), scheme); fh != "" && originHost == fh {
			return true
		}
	}
	if publicURL != "" {
		if pu, perr := url.Parse(strings.TrimSpace(publicURL)); perr == nil && pu.Host != "" {
			if ph := normalizeOriginHost(pu.Host, scheme); ph != "" && originHost == ph {
				return true
			}
		}
	}
	return false
}

// parseLastSeq reads the O16 reconnect parameter: ?last_seq=N, the client's
// last-seen per-thread sequence. Absent = 0 (a fresh connect); a malformed
// value is a loud 400, never a silent 0.
func parseLastSeq(r *http.Request) (int64, error) {
	v := r.URL.Query().Get("last_seq")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, errInvalid("last_seq must be a non-negative integer, got " + v)
	}
	return n, nil
}

// Per-thread WS endpoint (contract): GET /api/v1/threads/{id}/events.
//
// Reconnect semantics — snapshot first, no silent holes: the first frame is
// always a `snapshot` of the thread's current state (thread + live session,
// null while none runs). O16 (Phase 6, Task 6.3) makes the hole bounded and
// explicit: every envelope carries a monotonic per-thread seq; a redial with
// ?last_seq=N gets the ring's frames after N replayed before the live stream
// resumes, and when the ring has rolled past the gap the snapshot carries
// replay_truncated so the client renders the marker. Server→client only
// (control is REST).
func (s *Server) handleThreadEvents(w http.ResponseWriter, r *http.Request) {
	th, ok := s.store.GetThread(r.PathValue("id"))
	if !ok {
		// A WS handshake against an unknown thread must fail as a plain HTTP
		// 404 with the contract's JSON error shape, before the upgrade.
		mapAPIError(w, errNotFound("thread "+r.PathValue("id")))
		return
	}

	// The client's last-seen sequence (O16). Absent = 0 (a fresh connect
	// takes whatever the ring holds); malformed = a loud 400, never a
	// silent 0.
	lastSeq, err := parseLastSeq(r)
	if err != nil {
		mapAPIError(w, err)
		return
	}

	upgrader := websocket.Upgrader{
		// Strict same-origin (CSWSH defense) with TLS reverse-proxy &
		// desktop WebView support — see Server.checkWSOrigin.
		CheckOrigin: s.checkWSOrigin,
		// NBR N2: negotiate RFC 7692 permessage-deflate. Remote/browser
		// clients that offer the extension get every snapshot, tool output,
		// and delta frame compressed on the wire (65–85% for typical JSON
		// event streams); clients that do not offer it (e.g. the
		// desktop-local uncompressed WebView) keep the plain path —
		// gorilla negotiates per connection, never globally.
		EnableCompression: true,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // the upgrader already wrote the HTTP error
	}
	defer conn.Close()
	// BestSpeed compression: deltas are latency-sensitive and the coalesced
	// frames are small, so throughput beats ratio. No-op when the client did
	// not negotiate compression. Set once here, on the single write goroutine
	// (every write below runs on it; the read pump only reads and closes), so
	// the compressor state is never touched concurrently — race-free under
	// -race.
	_ = conn.SetCompressionLevel(flate.BestSpeed)

	// Subscribe + read the replay batch under one lock (no duplication, no
	// loss): frames published before are in the batch, after are in the
	// live queue.
	seq, replay, truncated, subID, ch := s.events.connect(th.ID, lastSeq)
	defer s.events.unsubscribe(th.ID, subID)

	// Snapshot first (approved design), carrying the current seq and — when
	// the client's gap has rolled past the ring — the O16 marker flag.
	current, _ := s.store.GetThread(th.ID)
	current = s.reconcileThreadSession(current)
	var currentSession *Session
	if current.Session != nil {
		if stored, ok := s.store.GetSession(current.Session.ID); ok && !isTerminalSessionStatus(stored.Status) {
			currentSession = &stored
		}
	}
	snap, err := mustEnvelope(th.ID, nil, "snapshot", payloadSnapshot{Thread: current, Session: currentSession, ReplayTruncated: truncated})
	if err != nil {
		return
	}
	snap.Seq = seq
	if err := conn.WriteJSON(snap); err != nil {
		return
	}
	for _, f := range replay {
		if err := conn.WriteJSON(f); err != nil {
			return
		}
	}

	// The upgraded connection's request context is not cancelled when the
	// client goes away, so a read pump is the client-disconnect detector:
	// it drains (and ignores — client→server control is REST in Phase 2)
	// and closes the socket on the client's end. The write loop below then
	// fails on its next WriteJSON and tears down the subscription.
	go func() {
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	var dg deltaGroup
	// deltaFlush arms while a delta group is pending, so the 25ms window
	// flushes even when the deltas stop arriving (nil channel = disabled).
	var deltaFlush <-chan time.Time
	var flushTimer *time.Timer
	ping := time.NewTicker(wsPingInterval)
	defer ping.Stop()
	for {
		select {
		case env, ok := <-ch:
			if !ok {
				// Channel closed: never strand a pending delta group —
				// flush it before leaving so the client's last text lands.
				if flushTimer != nil {
					flushTimer.Stop()
				}
				writeDeltaGroup(conn, &dg)
				return
			}
			wasActive := dg.active
			if absorbDeltaFrame(conn, &dg, env) {
				if !wasActive && dg.active {
					// Group just opened: arm the window's one-shot flush.
					flushTimer = time.NewTimer(wsDeltaCoalesceWindow)
					deltaFlush = flushTimer.C
				}
				continue
			}
			if flushTimer != nil {
				flushTimer.Stop()
				flushTimer = nil
				deltaFlush = nil
			}
			if err := conn.WriteJSON(env); err != nil {
				return
			}
		case <-deltaFlush:
			// Window expired with a pending group: flush it now.
			flushTimer = nil
			deltaFlush = nil
			if !writeDeltaGroup(conn, &dg) {
				return
			}
		case <-ping.C:
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
				return
			}
		}
	}
}

// --- NBR N2: server-side delta coalescing ------------------------------------
//
// Streaming text arrives as many tiny text_delta frames whose WS envelope
// overhead (ts/thread_id/session_id/seq/kind + JSON braces) dominates the
// payload. The per-client write pump merges consecutive delta frames of the
// same kind into one frame, cutting frame count and envelope overhead 60–85%
// even with zero wire compression. The invariants:
//   - the concatenated delta text the client sees is byte-identical to the
//     unmerged stream (groups are appended FIFO, never reordered);
//   - ordering relative to every non-delta event is preserved exactly: any
//     non-delta frame (tool_start, tool_end, held_step, done,
//     session_stopped, error, …) flushes the pending group before it goes
//     out, and the channel close flushes too;
//   - added latency is bounded at wsDeltaCoalesceWindow (25ms), and the
//     group's size at wsDeltaCoalesceMaxBytes (4 KiB) — either trigger flushes
//     immediately;
//   - the merged frame carries the LAST merged frame's ts/session_id/seq, so
//     per-client seq stays monotonic. The bus ring still holds every original
//     frame: replay, persistence, and the durable log are untouched.
//
// Serialization: all socket writes happen on this one pump goroutine (the
// read pump only reads and closes; gorilla permits one concurrent reader and
// one writer, and WriteControl is concurrency-safe), so the pending-group
// state needs no locking and stays 100% race-free under -race.

// isWSDeltaKind reports whether an envelope kind is a streaming text delta
// the write pump may coalesce. thinking_delta is included for forward
// compatibility: the current contract folds thought into the turn-end aside,
// but any harness emitting it gets identical treatment.
func isWSDeltaKind(kind string) bool {
	return kind == "text_delta" || kind == "thinking_delta"
}

// deltaGroup is the pending merged-delta state of one client's write pump.
type deltaGroup struct {
	active  bool
	kind    string
	text    strings.Builder
	firstAt time.Time     // when the pending group opened (window trigger)
	env     eventEnvelope // template: thread_id/session_id/kind; ts+seq track the last merged frame
}

// writeDeltaGroup writes the pending merged group (if any) as one frame and
// clears the group. It returns false when the write failed and the pump must
// tear down.
func writeDeltaGroup(conn *websocket.Conn, g *deltaGroup) bool {
	if !g.active {
		return true
	}
	g.active = false
	merged := eventEnvelope{
		TS:        g.env.TS,
		ThreadID:  g.env.ThreadID,
		SessionID: g.env.SessionID,
		Seq:       g.env.Seq,
		Kind:      g.kind,
	}
	g.env = eventEnvelope{}
	g.kind = ""
	// Capture the text before Reset: String() locks the builder until the
	// next Reset, and the copy keeps the frame's payload independent of the
	// buffer the group reuses.
	delta := g.text.String()
	g.text.Reset()
	raw, err := envPayload(payloadTextDelta{Delta: delta})
	if err == nil {
		merged.Payload = raw
	} else {
		// Unreachable for a string delta; belt-and-braces so a marshal
		// failure never strands the pump.
		merged.Payload = json.RawMessage(`{"delta":""}`)
	}
	if err := conn.WriteJSON(merged); err != nil {
		return false
	}
	return true
}

// absorbDeltaFrame folds env into the pending group when it is a coalescible
// delta frame, flushing the group first when the window elapsed, the size cap
// tripped, or the kind changed (the caller arms the window timer when a group
// opens — see handleThreadEvents). It returns true when env was absorbed (no
// frame went out for it yet); false means the caller must write env as-is (a
// non-delta kind, or a delta frame whose payload failed to parse — never
// drop, never corrupt).
func absorbDeltaFrame(conn *websocket.Conn, g *deltaGroup, env eventEnvelope) bool {
	if !isWSDeltaKind(env.Kind) {
		// Ordering invariant: every non-delta frame goes out strictly after
		// the group it interrupts — then it goes out itself (false = caller
		// writes it). Never "absorb" it, even with no group pending.
		if !writeDeltaGroup(conn, g) {
			return false
		}
		return false
	}
	var pl payloadTextDelta
	if err := json.Unmarshal(env.Payload, &pl); err != nil {
		// Malformed payload on a known kind: flush and let the caller write
		// the frame untouched (the client may still handle it).
		if !writeDeltaGroup(conn, g) {
			return false
		}
		return false
	}
	if g.active && (g.kind != env.Kind || time.Since(g.firstAt) >= wsDeltaCoalesceWindow || g.text.Len()+len(pl.Delta) > wsDeltaCoalesceMaxBytes) {
		if !writeDeltaGroup(conn, g) {
			return false
		}
	}
	if !g.active {
		g.kind = env.Kind
		g.active = true
		g.firstAt = time.Now()
	}
	g.text.WriteString(pl.Delta)
	g.env = env // latest ts/session_id/seq: the merged frame's identity
	return true
}
