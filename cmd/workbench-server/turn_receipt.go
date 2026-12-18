package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

const (
	turnReceiptMaxFiles               = 50
	turnReceiptGitTimeout             = 2 * time.Second
	turnReceiptGitMaxBytes            = 256 * 1024
	turnReceiptMaxCheckOutputLen      = 64 * 1024
	turnReceiptMaxUntrackedBytes      = 64 * 1024
	turnReceiptMaxUntrackedTotalBytes = 1024 * 1024 // 1 MiB aggregate untracked scan budget
	turnReceiptMaxUntrackedScanFiles  = 200         // max untracked files opened per snapshot
	turnReceiptMaxStatFiles           = 500         // max dirty entries fingerprinted per snapshot
)

type worktreeSnapshotState string

const (
	snapshotUnavailable worktreeSnapshotState = "unavailable"
	snapshotIncomplete  worktreeSnapshotState = "incomplete"
	snapshotUnborn      worktreeSnapshotState = "unborn"
	snapshotComplete    worktreeSnapshotState = "complete"
)

type worktreeSnapshotBudget struct {
	maxStatFiles           int
	maxUntrackedFiles      int
	maxUntrackedTotalBytes int
	maxPerFileBytes        int
}

var defaultSnapshotBudget = worktreeSnapshotBudget{
	maxStatFiles:           turnReceiptMaxStatFiles,
	maxUntrackedFiles:      turnReceiptMaxUntrackedScanFiles,
	maxUntrackedTotalBytes: turnReceiptMaxUntrackedTotalBytes,
	maxPerFileBytes:        turnReceiptMaxUntrackedBytes,
}

type worktreeFileState struct {
	path        string
	status      string
	additions   int
	deletions   int
	fingerprint string
}

type worktreeSnapshot struct {
	state      worktreeSnapshotState
	head       string
	revision   string
	files      map[string]worktreeFileState
	incomplete bool
}

func (s worktreeSnapshot) isUsable() bool {
	return s.state != "" && s.state != snapshotUnavailable
}

// recordedCheckToolCall keeps bounded raw output of a tool call so TurnReceipt
// check parsing can inspect full test summaries before excerpt truncation.
type recordedCheckToolCall struct {
	callID          string
	tool            string
	command         string
	ok              bool
	output          string
	outputTruncated bool
}

func captureWorktreeSnapshot(ctx context.Context, workDir string) worktreeSnapshot {
	return captureWorktreeSnapshotWithBudget(ctx, workDir, defaultSnapshotBudget)
}

func captureWorktreeSnapshotWithBudget(ctx context.Context, workDir string, budget worktreeSnapshotBudget) worktreeSnapshot {
	if strings.TrimSpace(workDir) == "" {
		return worktreeSnapshot{state: snapshotUnavailable}
	}
	if ctx.Err() != nil {
		return worktreeSnapshot{state: snapshotUnavailable, incomplete: true}
	}
	snapCtx, cancel := context.WithTimeout(ctx, turnReceiptGitTimeout)
	defer cancel()

	// Confirm workDir is a valid git worktree cleanly; never fail or slow down
	// a turn when git is unavailable or workDir is non-git.
	topOut, _, err := applyGitStdoutBounded(snapCtx, workDir, 4096, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(string(topOut)) != "true" {
		return worktreeSnapshot{state: snapshotUnavailable}
	}

	head := ""
	unborn := false
	if hOut, _, herr := applyGitStdoutBounded(snapCtx, workDir, 256, "rev-parse", "--verify", "--quiet", "HEAD"); herr == nil {
		head = strings.TrimSpace(string(hOut))
	} else {
		if snapCtx.Err() != nil {
			return worktreeSnapshot{state: snapshotUnavailable, incomplete: true}
		}
		// Only classify as genuinely unborn when symbolic-ref HEAD resolves
		// (an initialized repo with zero commits yet).
		if symOut, _, serr := applyGitStdoutBounded(snapCtx, workDir, 256, "symbolic-ref", "--quiet", "HEAD"); serr == nil && strings.TrimSpace(string(symOut)) != "" {
			unborn = true
		} else {
			return worktreeSnapshot{state: snapshotUnavailable}
		}
	}

	// A failed `git status` MUST mark the snapshot unavailable — never a valid
	// empty snapshot that would silently misattribute changes!
	porcelainOut, porcelainTrunc, err := applyGitStdoutBounded(snapCtx, workDir, turnReceiptGitMaxBytes, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return worktreeSnapshot{state: snapshotUnavailable, head: head, incomplete: true}
	}
	incomplete := porcelainTrunc

	files := map[string]worktreeFileState{}
	entries := parsePorcelainZ(porcelainOut)
	for _, entry := range entries {
		if snapCtx.Err() != nil {
			incomplete = true
			break
		}
		status := normalizePorcelainStatus(entry.xy)
		files[entry.path] = worktreeFileState{
			path:   entry.path,
			status: status,
		}
	}

	// Collect staged and unstaged numstat counts for tracked dirty files,
	// preserving truncation and error signals honestly.
	if snapCtx.Err() != nil {
		incomplete = true
	} else if head != "" {
		numOut, numTrunc, nerr := applyGitStdoutBounded(snapCtx, workDir, turnReceiptGitMaxBytes, "diff", "--numstat", "-z", head)
		if nerr != nil || numTrunc {
			incomplete = true
		}
		if nerr == nil {
			for p, st := range receiptParseNumstatZ(numOut) {
				cur, exists := files[p]
				if !exists {
					cur = worktreeFileState{path: p, status: "M"}
				}
				cur.additions = st.additions
				cur.deletions = st.deletions
				files[p] = cur
			}
		}
	} else {
		// Unborn branch: read staged + unstaged numstat separately.
		numOut, numTrunc, nerr := applyGitStdoutBounded(snapCtx, workDir, turnReceiptGitMaxBytes, "diff", "--cached", "--numstat", "-z")
		if nerr != nil || numTrunc {
			incomplete = true
		}
		if nerr == nil {
			for p, st := range receiptParseNumstatZ(numOut) {
				cur, exists := files[p]
				if !exists {
					cur = worktreeFileState{path: p, status: "A"}
				}
				cur.additions += st.additions
				cur.deletions += st.deletions
				files[p] = cur
			}
		}
		if snapCtx.Err() == nil {
			numOut2, numTrunc2, nerr2 := applyGitStdoutBounded(snapCtx, workDir, turnReceiptGitMaxBytes, "diff", "--numstat", "-z")
			if nerr2 != nil || numTrunc2 {
				incomplete = true
			}
			if nerr2 == nil {
				for p, st := range receiptParseNumstatZ(numOut2) {
					cur, exists := files[p]
					if !exists {
						cur = worktreeFileState{path: p, status: "M"}
					}
					cur.additions += st.additions
					cur.deletions += st.deletions
					files[p] = cur
				}
			}
		} else {
			incomplete = true
		}
	}

	// Stamp lightweight stat/line fingerprints under strict context deadline
	// and aggregate file + byte budgets so huge untracked trees never stall.
	keys := make([]string, 0, len(files))
	for p := range files {
		keys = append(keys, p)
	}
	sort.Strings(keys)

	statCount := 0
	untrackedOpened := 0
	untrackedBytesRemaining := budget.maxUntrackedTotalBytes
	if untrackedBytesRemaining <= 0 {
		untrackedBytesRemaining = turnReceiptMaxUntrackedTotalBytes
	}
	maxStat := budget.maxStatFiles
	if maxStat <= 0 {
		maxStat = turnReceiptMaxStatFiles
	}
	maxUntracked := budget.maxUntrackedFiles
	if maxUntracked <= 0 {
		maxUntracked = turnReceiptMaxUntrackedScanFiles
	}
	perFileMax := budget.maxPerFileBytes
	if perFileMax <= 0 {
		perFileMax = turnReceiptMaxUntrackedBytes
	}

	for _, p := range keys {
		if snapCtx.Err() != nil {
			incomplete = true
			break
		}
		if statCount >= maxStat {
			incomplete = true
			break
		}
		statCount++
		f := files[p]
		fullPath := filepath.Join(workDir, filepath.FromSlash(p))
		fp := statFingerprint(fullPath)
		if f.status == "?" {
			if untrackedOpened >= maxUntracked || untrackedBytesRemaining <= 0 {
				incomplete = true
			} else {
				lines, readBytes, opened, hitCap := countUntrackedLinesBounded(snapCtx, fullPath, perFileMax, untrackedBytesRemaining)
				if opened {
					untrackedOpened++
					untrackedBytesRemaining -= readBytes
					if untrackedBytesRemaining < 0 {
						untrackedBytesRemaining = 0
					}
				}
				if hitCap {
					incomplete = true
				}
				f.additions = lines
			}
		}
		f.fingerprint = fmt.Sprintf("%s|%d|%d|%s", f.status, f.additions, f.deletions, fp)
		files[p] = f
	}

	revision := head
	if len(keys) > 0 {
		h := sha256.New()
		for _, k := range keys {
			_, _ = io.WriteString(h, k)
			_, _ = io.WriteString(h, "\x00")
			_, _ = io.WriteString(h, files[k].fingerprint)
			_, _ = io.WriteString(h, "\n")
		}
		if incomplete {
			_, _ = io.WriteString(h, "incomplete\n")
		}
		digest := hex.EncodeToString(h.Sum(nil))[:12]
		if head != "" {
			revision = head + "+dirty:" + digest
		} else {
			revision = "unborn+dirty:" + digest
		}
	}

	state := snapshotComplete
	switch {
	case incomplete:
		state = snapshotIncomplete
	case unborn:
		state = snapshotUnborn
	}

	return worktreeSnapshot{
		state:      state,
		head:       head,
		revision:   revision,
		files:      files,
		incomplete: incomplete,
	}
}

// captureWorktreeRevision returns the lightweight revision identity matching
// TurnReceipt.WorktreeHead so the UI can detect worktree edits after a receipt.
func captureWorktreeRevision(ctx context.Context, workDir string) string {
	snap := captureWorktreeSnapshot(ctx, workDir)
	if !snap.isUsable() {
		return ""
	}
	return snap.revision
}

type porcelainEntry struct {
	xy   string
	path string
}

func parsePorcelainZ(raw []byte) []porcelainEntry {
	var out []porcelainEntry
	i := 0
	for i < len(raw) {
		end := bytes.IndexByte(raw[i:], 0)
		if end < 0 {
			break
		}
		rec := string(raw[i : i+end])
		i += end + 1
		if len(rec) < 4 {
			continue
		}
		xy := rec[:2]
		p := rec[3:]
		// Renamed/copied records carry a second NUL-terminated source path.
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			if nextEnd := bytes.IndexByte(raw[i:], 0); nextEnd >= 0 {
				i += nextEnd + 1
			}
		}
		if p != "" {
			out = append(out, porcelainEntry{xy: xy, path: filepath.ToSlash(p)})
		}
	}
	return out
}

func normalizePorcelainStatus(xy string) string {
	if xy == "??" {
		return "?"
	}
	for _, c := range []byte(xy) {
		switch c {
		case 'R':
			return "R"
		case 'A':
			return "A"
		case 'D':
			return "D"
		case 'M', 'T', 'U':
			return "M"
		}
	}
	return "M"
}

type numstatPair struct {
	additions int
	deletions int
}

func receiptParseNumstatZ(raw []byte) map[string]numstatPair {
	out := map[string]numstatPair{}
	i := 0
	for i < len(raw) {
		end := bytes.IndexByte(raw[i:], 0)
		if end < 0 {
			break
		}
		rec := string(raw[i : i+end])
		i += end + 1
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		add, _ := strconv.Atoi(parts[0])
		del, _ := strconv.Atoi(parts[1])
		p := parts[2]
		// For renames in `git diff --numstat -z`, path is empty and followed by
		// two NUL-terminated paths: oldPath and newPath.
		if p == "" {
			if oldEnd := bytes.IndexByte(raw[i:], 0); oldEnd >= 0 {
				i += oldEnd + 1
				if newEnd := bytes.IndexByte(raw[i:], 0); newEnd >= 0 {
					p = string(raw[i : i+newEnd])
					i += newEnd + 1
				}
			}
		}
		if p != "" {
			p = filepath.ToSlash(p)
			prev := out[p]
			prev.additions += add
			prev.deletions += del
			out[p] = prev
		}
	}
	return out
}

func receiptParseNameStatusZ(raw []byte) map[string]string {
	out := map[string]string{}
	i := 0
	for i < len(raw) {
		end := bytes.IndexByte(raw[i:], 0)
		if end < 0 {
			break
		}
		statusToken := string(raw[i : i+end])
		i += end + 1
		if statusToken == "" {
			continue
		}
		code := statusToken[:1]
		if code == "R" || code == "C" {
			// Skip old path, keep new path.
			if oldEnd := bytes.IndexByte(raw[i:], 0); oldEnd >= 0 {
				i += oldEnd + 1
			}
		}
		pathEnd := bytes.IndexByte(raw[i:], 0)
		if pathEnd < 0 {
			break
		}
		p := filepath.ToSlash(string(raw[i : i+pathEnd]))
		i += pathEnd + 1
		if p != "" {
			switch code {
			case "A", "D", "R":
				out[p] = code
			default:
				out[p] = "M"
			}
		}
	}
	return out
}

func statFingerprint(fullPath string) string {
	info, err := os.Lstat(fullPath)
	if err != nil {
		return "missing"
	}
	return fmt.Sprintf("%d:%d:%o:%s", info.Size(), info.ModTime().UnixNano(), info.Mode().Perm(), info.Mode().Type().String())
}

// countUntrackedLinesBounded checks os.Lstat FIRST and skips non-regular files
// (symlinks, FIFOs, Unix sockets, device nodes) without ever calling os.Open.
// Respects context cancellation and both per-file and aggregate byte budgets
// strictly (total bytes read across all calls never exceeds maxUntrackedTotalBytes),
// and marks hitCap/incomplete=true on stat, open, or read errors rather than
// pretending 0 additions.
func countUntrackedLinesBounded(ctx context.Context, fullPath string, perFileMax, remainingBudget int) (lines int, readBytes int, opened bool, hitCap bool) {
	if ctx.Err() != nil {
		return 0, 0, false, true
	}
	info, err := os.Lstat(fullPath)
	if err != nil {
		// B3: Stat failure on an untracked file must mark the snapshot incomplete
		// instead of silently pretending 0 additions.
		return 0, 0, false, true
	}
	if !info.Mode().IsRegular() {
		return 0, 0, false, false
	}
	limit := perFileMax
	if remainingBudget < limit {
		limit = remainingBudget
	}
	if limit <= 0 {
		return 0, 0, false, true
	}
	f, err := os.Open(fullPath)
	if err != nil {
		// B3: Open failure (e.g. permission denied) must mark incomplete.
		return 0, 0, false, true
	}
	defer f.Close()
	// B2: Never read more than remainingBudget bytes. Only read an extra +1
	// probe byte when it stays strictly within remainingBudget; otherwise use
	// file size metadata to detect truncation without exceeding the budget.
	readCap := limit
	if limit < remainingBudget {
		readCap = limit + 1
	}
	buf, err := io.ReadAll(io.LimitReader(f, int64(readCap)))
	rawRead := len(buf)
	if err != nil {
		// B3: Read failure must mark incomplete and charge bytes actually read.
		return 0, rawRead, true, true
	}
	if rawRead > limit {
		buf = buf[:limit]
		hitCap = true
	} else if rawRead == limit {
		if info.Size() > int64(limit) {
			hitCap = true
		} else if limit == remainingBudget {
			if finfo, ferr := f.Stat(); ferr != nil || finfo.Size() > int64(limit) {
				hitCap = true
			}
		}
	}
	if len(buf) == 0 {
		return 0, rawRead, true, hitCap
	}
	if bytes.IndexByte(buf, 0) >= 0 {
		return 0, rawRead, true, hitCap // binary file
	}
	n := bytes.Count(buf, []byte{'\n'})
	if buf[len(buf)-1] != '\n' {
		n++
	}
	return n, rawRead, true, hitCap
}

func computeTurnReceiptFiles(
	ctx context.Context,
	workDir string,
	before worktreeSnapshot,
	after worktreeSnapshot,
	sharedWorkspace bool,
) (files []storepkg.TurnReceiptFile, totalFiles int, totalAdd int, totalDel int, attribution string, incomplete bool) {
	if !after.isUsable() {
		return []storepkg.TurnReceiptFile{}, 0, 0, 0, "worktree_changes", true
	}

	diffCtx, cancel := context.WithTimeout(ctx, turnReceiptGitTimeout)
	defer cancel()

	merged := map[string]storepkg.TurnReceiptFile{}
	preexistingOverlap := false
	incomplete = before.incomplete || after.incomplete || before.state == snapshotUnavailable || before.state == snapshotIncomplete || after.state == snapshotIncomplete

	// 1. Committed changes during the turn (before.head -> after.head).
	// NEVER diff against the empty tree unless before was genuinely unborn!
	if after.head != "" && after.head != before.head {
		baseRef := ""
		switch {
		case before.head != "":
			baseRef = before.head
		case before.state == snapshotUnborn:
			baseRef = gitEmptyTreeHash(diffCtx, workDir)
		default:
			// before snapshot was unavailable; cannot compute an honest
			// committed delta against an unknown baseline.
			incomplete = true
		}
		if baseRef != "" {
			nsMap := map[string]string{}
			nsOut, nsTrunc, nsErr := applyGitStdoutBounded(diffCtx, workDir, turnReceiptGitMaxBytes, "diff", "--name-status", "-z", baseRef, after.head)
			if nsErr != nil || nsTrunc {
				incomplete = true
			}
			if nsErr == nil {
				nsMap = receiptParseNameStatusZ(nsOut)
			}
			numOut, numTrunc, numErr := applyGitStdoutBounded(diffCtx, workDir, turnReceiptGitMaxBytes, "diff", "--numstat", "-z", baseRef, after.head)
			if numErr != nil || numTrunc {
				incomplete = true
			}
			if numErr == nil {
				for p, st := range receiptParseNumstatZ(numOut) {
					status := nsMap[p]
					if status == "" {
						status = "M"
					}
					merged[p] = storepkg.TurnReceiptFile{
						Path:      p,
						Additions: st.additions,
						Deletions: st.deletions,
						Status:    status,
					}
				}
			}
			for p, status := range nsMap {
				if _, ok := merged[p]; !ok {
					merged[p] = storepkg.TurnReceiptFile{Path: p, Status: status}
				}
			}
		}
	}

	// 2. Working-tree delta since before snapshot.
	for p, af := range after.files {
		bf, existedBefore := before.files[p]
		if !before.isUsable() || !existedBefore || bf.fingerprint != af.fingerprint {
			if existedBefore {
				preexistingOverlap = true
			}
			cur, ok := merged[p]
			if !ok {
				merged[p] = storepkg.TurnReceiptFile{
					Path:      p,
					Additions: af.additions,
					Deletions: af.deletions,
					Status:    af.status,
				}
			} else {
				cur.Additions += af.additions
				cur.Deletions += af.deletions
				if cur.Status == "" {
					cur.Status = af.status
				}
				merged[p] = cur
			}
		}
	}

	all := make([]storepkg.TurnReceiptFile, 0, len(merged))
	for _, f := range merged {
		all = append(all, f)
		totalAdd += f.Additions
		totalDel += f.Deletions
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Path < all[j].Path })

	totalFiles = len(all)
	if len(all) > turnReceiptMaxFiles {
		all = all[:turnReceiptMaxFiles]
	}

	attribution = "turn_delta"
	if sharedWorkspace || incomplete || preexistingOverlap {
		attribution = "worktree_changes"
	}
	// When snapshot/diff was truncated or unavailable, zero out unverifiable
	// aggregate line totals so the UI never displays fabricated sums.
	if incomplete {
		totalAdd = 0
		totalDel = 0
	}
	return all, totalFiles, totalAdd, totalDel, attribution, incomplete
}

// --- Verifiable test/check command parsing (strict honesty rule) -------------

var (
	reNodeTapTests      = regexp.MustCompile(`(?m)^(?:#|ℹ)\s+tests\s+(\d+)\s*$`)
	reNodeTapPass       = regexp.MustCompile(`(?m)^(?:#|ℹ)\s+pass\s+(\d+)\s*$`)
	reNodeTapFail       = regexp.MustCompile(`(?m)^(?:#|ℹ)\s+fail\s+(\d+)\s*$`)
	reVitestTestsFull   = regexp.MustCompile(`(?m)^\s*Tests\s+(?:(\d+)\s+failed\s*\|\s*)?(\d+)\s+passed(?:\s*\|\s*\d+\s+[a-zA-Z]+)*\s*\(\d+\)\s*$`)
	reVitestFailFull    = regexp.MustCompile(`(?m)^\s*Tests\s+(\d+)\s+failed(?:\s*\|\s*\d+\s+[a-zA-Z]+)*\s*\(\d+\)\s*$`)
	reJestTestsFull     = regexp.MustCompile(`(?m)^\s*Tests:\s+(?:(\d+)\s+failed,\s*)?(?:(\d+)\s+skipped,\s*)?(\d+)\s+passed,\s*\d+\s+total\s*$`)
	reJestFailFull      = regexp.MustCompile(`(?m)^\s*Tests:\s+(\d+)\s+failed,\s*(?:\d+\s+skipped,\s*)?\d+\s+total\s*$`)
	rePytestSummaryFull = regexp.MustCompile(`(?m)^=+\s*(?:(\d+)\s+failed,\s*)?(\d+)\s+passed\b.*in\s+[\d.]+s\s*=+\s*$`)
	rePytestFailFull    = regexp.MustCompile(`(?m)^=+\s*(\d+)\s+failed\b.*in\s+[\d.]+s\s*=+\s*$`)
	reCargoTestFull     = regexp.MustCompile(`(?m)^test result:\s+(ok|FAILED)\.\s+(\d+)\s+passed;\s+(\d+)\s+failed;.*finished in\s+[\d.]+s\s*$`)
	reGoPassLine        = regexp.MustCompile(`(?m)^--- PASS:\s+`)
	reGoFailLine        = regexp.MustCompile(`(?m)^--- FAIL:\s+`)
	reGoTerminalSummary = regexp.MustCompile(`(?m)^(?:PASS|FAIL|ok\s+\S+|FAIL\s+\S+)\b`)
	reCmdSplit          = regexp.MustCompile(`\s*(?:&&|\|\||;|\n)\s*`)
)

func isCheckToolName(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "exec", "shell", "bash", "run_command", "terminal":
		return true
	default:
		return false
	}
}

func isCheckCommand(command string) bool {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return false
	}
	for _, segment := range reCmdSplit.Split(cmd, -1) {
		if isCheckCommandSegment(segment) {
			return true
		}
	}
	return false
}

func normalizeCheckCommand(command string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(command)), " ")
}

func isCheckCommandSegment(seg string) bool {
	tokens := strings.Fields(strings.TrimSpace(seg))
	// Skip leading ENV=val assignments.
	for len(tokens) > 0 && strings.Contains(tokens[0], "=") && !strings.HasPrefix(tokens[0], "-") {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return false
	}
	cmd0 := strings.ToLower(filepath.Base(tokens[0]))
	arg1 := ""
	if len(tokens) > 1 {
		arg1 = strings.ToLower(tokens[1])
	}
	joined := strings.ToLower(strings.Join(tokens, " "))

	switch cmd0 {
	case "vitest", "jest", "pytest", "mocha", "ava", "eslint", "ruff", "mypy":
		return true
	case "go":
		return arg1 == "test" || arg1 == "vet"
	case "cargo":
		return arg1 == "test" || arg1 == "check" || arg1 == "clippy"
	case "node":
		return strings.Contains(joined, " --test")
	case "npm", "pnpm", "yarn", "bun":
		if arg1 == "test" {
			return true
		}
		if arg1 == "run" && len(tokens) > 2 {
			script := strings.ToLower(tokens[2])
			return script == "test" || script == "check" || script == "lint" || script == "typecheck" || strings.HasPrefix(script, "test:")
		}
		if arg1 == "--prefix" && len(tokens) > 3 {
			sub := strings.ToLower(tokens[3])
			return sub == "test" || (sub == "run" && len(tokens) > 4 && (tokens[4] == "test" || tokens[4] == "check" || tokens[4] == "lint"))
		}
	case "npx":
		return arg1 == "vitest" || arg1 == "jest" || arg1 == "tsc" || arg1 == "eslint"
	case "tsc":
		return strings.Contains(joined, "--noemit")
	case "python", "python3":
		return strings.Contains(joined, "-m pytest") || strings.Contains(joined, "-m unittest")
	case "make":
		return arg1 == "test" || arg1 == "check"
	}
	return false
}

// hasExecTruncationMarker detects both host exec's head+tail elision marker
// (pkg/tools/exec.go:167 `head+tail kept;`), sandbox exec's elision marker
// (sandbox_wiring.go:154 `head+tail kept]`), and host exec's capture-limit
// drop notice (pkg/tools/exec.go:399) so line-summing parsers (e.g. Go verbose
// -v, Cargo multi-crate) never report partial counts as exact totals.
func hasExecTruncationMarker(output string) bool {
	if strings.Contains(output, "...[truncated ") &&
		(strings.Contains(output, "bytes — head+tail kept;") ||
			strings.Contains(output, "bytes — head+tail kept]")) {
		return true
	}
	if strings.Contains(output, "[exec: output past the first ") && strings.Contains(output, "bytes dropped)]") {
		return true
	}
	return false
}

// parseStructuredTestCounts parses exact test counts ONLY from unmistakable,
// COMPLETE runner summary lines. Never parses partial/truncated summaries.
func parseStructuredTestCounts(output string, outputTruncated bool) (passed int, failed int, hasCounts bool) {
	if strings.TrimSpace(output) == "" {
		return 0, 0, false
	}
	norm := strings.ReplaceAll(output, "\r\n", "\n")
	if !outputTruncated && hasExecTruncationMarker(norm) {
		outputTruncated = true
	}

	// 1. Node native test runner: requires complete tests + pass + fail lines.
	if mTests := reNodeTapTests.FindAllStringSubmatch(norm, -1); len(mTests) > 0 {
		mPass := reNodeTapPass.FindAllStringSubmatch(norm, -1)
		mFail := reNodeTapFail.FindAllStringSubmatch(norm, -1)
		if len(mPass) > 0 && len(mFail) > 0 {
			p, _ := strconv.Atoi(mPass[len(mPass)-1][1])
			f, _ := strconv.Atoi(mFail[len(mFail)-1][1])
			if p > 0 || f > 0 {
				return p, f, true
			}
		}
	}

	// 2. Vitest complete summary line (includes "(total)" terminator).
	if ms := reVitestTestsFull.FindAllStringSubmatch(norm, -1); len(ms) > 0 {
		last := ms[len(ms)-1]
		f, _ := strconv.Atoi(last[1])
		p, _ := strconv.Atoi(last[2])
		if p > 0 || f > 0 {
			return p, f, true
		}
	}
	if ms := reVitestFailFull.FindAllStringSubmatch(norm, -1); len(ms) > 0 {
		f, _ := strconv.Atoi(ms[len(ms)-1][1])
		if f > 0 {
			return 0, f, true
		}
	}

	// 3. Jest complete summary line (includes ", N total" terminator).
	if ms := reJestTestsFull.FindAllStringSubmatch(norm, -1); len(ms) > 0 {
		last := ms[len(ms)-1]
		f, _ := strconv.Atoi(last[1])
		p, _ := strconv.Atoi(last[3])
		if p > 0 || f > 0 {
			return p, f, true
		}
	}
	if ms := reJestFailFull.FindAllStringSubmatch(norm, -1); len(ms) > 0 {
		f, _ := strconv.Atoi(ms[len(ms)-1][1])
		if f > 0 {
			return 0, f, true
		}
	}

	// 4. Cargo test complete summary line (includes "finished in Xs").
	if !outputTruncated {
		if ms := reCargoTestFull.FindAllStringSubmatch(norm, -1); len(ms) > 0 {
			var p, f int
			for _, m := range ms {
				pi, _ := strconv.Atoi(m[2])
				fi, _ := strconv.Atoi(m[3])
				p += pi
				f += fi
			}
			if p > 0 || f > 0 {
				return p, f, true
			}
		}
	}

	// 5. Pytest complete summary banner ("=== ... in Xs ===").
	if ms := rePytestSummaryFull.FindAllStringSubmatch(norm, -1); len(ms) > 0 {
		last := ms[len(ms)-1]
		f, _ := strconv.Atoi(last[1])
		p, _ := strconv.Atoi(last[2])
		if p > 0 || f > 0 {
			return p, f, true
		}
	}
	if ms := rePytestFailFull.FindAllStringSubmatch(norm, -1); len(ms) > 0 {
		f, _ := strconv.Atoi(ms[len(ms)-1][1])
		if f > 0 {
			return 0, f, true
		}
	}

	// 6. Go verbose test output: count explicit "--- PASS:" / "--- FAIL:" lines
	// ONLY when output was NOT truncated AND a terminal summary line is present.
	if !outputTruncated && reGoTerminalSummary.MatchString(norm) {
		goPass := len(reGoPassLine.FindAllStringIndex(norm, -1))
		goFail := len(reGoFailLine.FindAllStringIndex(norm, -1))
		if goPass > 0 || goFail > 0 {
			return goPass, goFail, true
		}
	}

	return 0, 0, false
}

func pluralTest(n int) string {
	if n == 1 {
		return "test"
	}
	return "tests"
}

type evaluatedCheck struct {
	normCmd   string
	callID    string
	failed    bool
	passed    int
	failCount int
	hasCounts bool
}

func summarizeTurnChecks(calls []recordedCheckToolCall) storepkg.TurnReceiptChecks {
	// Track the latest outcome per distinct normalized check command in
	// execution order. Re-running the SAME normalized command resolves an
	// earlier failure for that command; running a different passing command
	// NEVER erases an unresolved failure from an earlier distinct check!
	order := make([]string, 0, len(calls))
	latestByCmd := map[string]evaluatedCheck{}

	for _, c := range calls {
		if !isCheckToolName(c.tool) || !isCheckCommand(c.command) {
			continue
		}
		normCmd := normalizeCheckCommand(c.command)
		passed, failed, hasCounts := parseStructuredTestCounts(c.output, c.outputTruncated)
		// Contradictory exit status: even if exit code was 0 (c.ok == true),
		// parsed test failures MUST be treated conservatively as failed!
		isFailed := !c.ok || (hasCounts && failed > 0)
		if _, seen := latestByCmd[normCmd]; !seen {
			order = append(order, normCmd)
		}
		latestByCmd[normCmd] = evaluatedCheck{
			normCmd:   normCmd,
			callID:    c.callID,
			failed:    isFailed,
			passed:    passed,
			failCount: failed,
			hasCounts: hasCounts,
		}
	}

	if len(order) == 0 {
		return storepkg.TurnReceiptChecks{
			Status:  "none",
			Summary: "No checks recorded",
		}
	}

	// If ANY distinct check command remains unresolved/failed, report failed
	// pointing at the latest unresolved failure's tool_call_id.
	var unresolved []evaluatedCheck
	for _, cmd := range order {
		ev := latestByCmd[cmd]
		if ev.failed {
			unresolved = append(unresolved, ev)
		}
	}
	if len(unresolved) > 0 {
		lastFail := unresolved[len(unresolved)-1]
		res := storepkg.TurnReceiptChecks{
			Status:     "failed",
			Summary:    "Checks failed",
			ToolCallID: lastFail.callID,
		}
		if len(unresolved) == 1 && lastFail.hasCounts && lastFail.failCount > 0 {
			f := lastFail.failCount
			res.FailedCount = &f
			if lastFail.passed > 0 {
				p := lastFail.passed
				res.PassedCount = &p
			}
			res.Summary = fmt.Sprintf("%d %s failed", f, pluralTest(f))
		}
		return res
	}

	// All distinct check commands passed. Only report numeric test counts when
	// unambiguous (exactly one distinct counted test command ran, avoiding any
	// risk of double-counting overlapping test commands).
	var counted []evaluatedCheck
	for _, cmd := range order {
		ev := latestByCmd[cmd]
		if ev.hasCounts && ev.passed > 0 && ev.failCount == 0 {
			counted = append(counted, ev)
		}
	}
	lastCmd := latestByCmd[order[len(order)-1]]
	res := storepkg.TurnReceiptChecks{
		Status:     "passed",
		Summary:    "Test command passed",
		ToolCallID: lastCmd.callID,
	}
	if len(counted) == 1 {
		p := counted[0].passed
		res.PassedCount = &p
		res.ToolCallID = counted[0].callID
		res.Summary = fmt.Sprintf("%d %s passed", p, pluralTest(p))
	}
	return res
}

func receiptEndpointLabel(harnessID string, ep resolvedEndpoint) string {
	if harnessID != "" && harnessID != "native" {
		return harnessID
	}
	if ep.BaseURL != "" {
		if u, err := url.Parse(ep.BaseURL); err == nil {
			host := strings.ToLower(u.Hostname())
			if host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0" {
				return "local"
			}
		}
	}
	if name := strings.TrimSpace(ep.Name); name != "" && !strings.EqualFold(name, "default") {
		return name
	}
	if ep.BaseURL != "" {
		return "local"
	}
	return ""
}
