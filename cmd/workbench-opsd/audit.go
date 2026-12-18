package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Audit is the hash-chained, append-only JSONL audit log (D57 §3.8). Each line
// carries prev_sha256 = hex(SHA-256(previous line bytes, without the newline)).
// Callers pass only explicit, non-secret fields: output text and secret values
// are never accepted by any call site (hashes and byte counts only).
type Audit struct {
	mu   sync.Mutex
	path string
	f    *os.File
	seq  int64
	prev string
	now  func() time.Time
}

// OpenAudit opens (creating if needed) the log and recovers seq/prev from its
// last line.
func OpenAudit(path string) (*Audit, error) {
	a := &Audit{path: path, now: time.Now}
	if err := a.open(true); err != nil {
		return nil, err
	}
	return a, nil
}

func lineHash(line []byte) string {
	sum := sha256.Sum256(line)
	return hex.EncodeToString(sum[:])
}

func (a *Audit) open(recover bool) error {
	f, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("open audit log: %w", err)
	}
	if recover {
		last, err := lastLine(a.path)
		if err != nil {
			f.Close()
			return err
		}
		if last != nil {
			var h struct {
				Seq int64 `json:"seq"`
			}
			if err := json.Unmarshal(last, &h); err != nil || h.Seq < 1 {
				f.Close()
				return errors.New("audit log tail is not a valid audit line; refusing to extend a broken chain")
			}
			a.seq = h.Seq
			a.prev = lineHash(last)
		}
	}
	a.f = f
	return nil
}

// lastLine returns the last non-empty line of the file (nil when empty).
func lastLine(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return nil, err
	}
	const max = 4 << 20
	n := st.Size()
	if n > max {
		n = max
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, st.Size()-n); err != nil && err != io.EOF {
		return nil, err
	}
	buf = bytes.TrimRight(buf, "\n")
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
		buf = buf[i+1:]
	}
	if len(buf) == 0 {
		return nil, nil
	}
	return buf, nil
}

var auditReserved = map[string]bool{"seq": true, "ts": true, "prev_sha256": true, "event": true}

// Append writes one event and returns its seq.
func (a *Audit) Append(event string, fields map[string]any) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.appendLocked(event, fields)
}

func (a *Audit) appendLocked(event string, fields map[string]any) (int64, error) {
	seq := a.seq + 1
	ts, _ := json.Marshal(a.now().UTC().Format(time.RFC3339Nano))
	prev, _ := json.Marshal(a.prev)
	ev, _ := json.Marshal(event)
	line := fmt.Sprintf(`{"seq":%d,"ts":%s,"prev_sha256":%s,"event":%s`, seq, ts, prev, ev)
	rest := map[string]any{}
	for k, v := range fields {
		if !auditReserved[k] {
			rest[k] = v
		}
	}
	if len(rest) > 0 {
		b, err := json.Marshal(rest)
		if err != nil {
			return 0, err
		}
		line += "," + string(b[1:len(b)-1])
	}
	line += "}"
	if _, err := a.f.Write([]byte(line + "\n")); err != nil {
		return 0, fmt.Errorf("audit write: %w", err)
	}
	if err := a.f.Sync(); err != nil {
		return 0, fmt.Errorf("audit sync: %w", err)
	}
	a.seq = seq
	a.prev = lineHash([]byte(line))
	return seq, nil
}

// Reopen is the SIGHUP handler: reopen the path (logrotate has renamed the
// old file) and chain a log.rotated line whose prev_sha256 is the hash of the
// last line of the previous file.
func (a *Audit) Reopen() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.f
	if err := a.open(false); err != nil {
		a.f = old
		return err
	}
	old.Close()
	_, err := a.appendLocked("log.rotated", nil)
	return err
}

func (a *Audit) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.f.Close()
}

// VerifyAuditFiles checks the chain across the given files (oldest first) and
// returns the number of lines verified. The first line's prev_sha256 is the
// anchor unless it is seq 1, which must have an empty prev. Per-line reads are
// bounded to maxAuditLineBytes: one oversized line is an explicit error, never
// a 200 MB ReadBytes buffer.
func VerifyAuditFiles(paths ...string) (int, error) {
	var lastSeq int64
	var lastHash string
	first := true
	total := 0
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return total, err
		}
		n, err := verifyAuditFile(f, p, maxAuditLineBytes, &lastSeq, &lastHash, &first, &total)
		f.Close()
		if err != nil {
			return total, err
		}
		_ = n // lines are already counted through the shared total pointer
	}
	return total, nil
}

// maxAuditLineBytes bounds how much one audit line may occupy in RAM.
const maxAuditLineBytes = 4 << 20 // 4 MiB

// verifyAuditFile walks one audit file's chain, refusing any single line over
// lineCap bytes instead of buffering it unboundedly. Counters are shared
// across files so the chain continues across rotations.
func verifyAuditFile(f *os.File, p string, lineCap int, lastSeq *int64, lastHash *string, first *bool, total *int) (int, error) {
	r := bufio.NewReaderSize(f, 1<<20)
	ln := 0
	n := 0
	for {
		line, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return n, fmt.Errorf("%s:%d: line exceeds %d bytes (oversized audit line refused)", p, ln+1, lineCap)
		}
		if len(line) > 0 {
			ln++
			raw := bytes.TrimRight(line, "\n")
			var h struct {
				Seq   int64  `json:"seq"`
				Prev  string `json:"prev_sha256"`
				Event string `json:"event"`
			}
			if jerr := json.Unmarshal(raw, &h); jerr != nil {
				return n, fmt.Errorf("%s:%d: not valid JSON", p, ln)
			}
			switch {
			case *first:
				if h.Seq == 1 && h.Prev != "" {
					return n, fmt.Errorf("%s:%d: seq 1 must have empty prev_sha256", p, ln)
				}
			default:
				if h.Seq != *lastSeq+1 {
					return n, fmt.Errorf("%s:%d: seq %d, want %d", p, ln, h.Seq, *lastSeq+1)
				}
				if h.Prev != *lastHash {
					return n, fmt.Errorf("%s:%d: prev_sha256 mismatch (chain broken or earlier line tampered)", p, ln)
				}
			}
			*first = false
			*lastSeq = h.Seq
			*lastHash = lineHash(raw)
			*total++
			n++
		}
		if err != nil {
			break
		}
	}
	return n, nil
}
