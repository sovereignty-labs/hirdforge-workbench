// workbench-opsd — privilege-separated elevated host execution (D57).
//
// Linux-only: the daemon relies on SO_PEERCRED, cgroup v2 delegation, and
// POSIX process hardening. Non-Linux builds compile a stub main (see
// main_unsupported.go) so `GOOS=windows go build ./...` stays green.
//
// Subcommands: serve | enroll | credentials list|revoke | approve | audit verify.
//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// buildCommit is set with -ldflags "-X main.buildCommit=<sha>".
var buildCommit = "dev"

const defaultConfig = "/etc/workbench-opsd/config.json"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "enroll":
		err = cmdEnroll(os.Args[2:])
	case "credentials":
		err = cmdCredentials(os.Args[2:])
	case "approve":
		err = cmdApprove(os.Args[2:], os.Stdin, os.Stdout)
	case "audit":
		err = cmdAudit(os.Args[2:])
	case "version":
		fmt.Println(buildCommit)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "workbench-opsd:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: workbench-opsd <command>
  serve [--config F]               run the daemon
  enroll --label NAME [--config F] mint an enrollment URL (root)
  credentials list|revoke <id>     manage enrolled security keys (root)
  approve [--config F] <id>        break-glass approval over admin.sock (root)
  audit verify [file...]           verify the audit hash chain`)
}

func loadCfg(fs *flag.FlagSet, args []string) (*Config, []string, error) {
	path := fs.String("config", defaultConfig, "config file")
	if err := fs.Parse(args); err != nil {
		return nil, nil, err
	}
	c, _, err := LoadConfig(*path)
	return c, fs.Args(), err
}

func listen(spec string, mode os.FileMode) (net.Listener, error) {
	if strings.HasPrefix(spec, "tcp:") {
		addr, err := loopbackAddr(strings.TrimPrefix(spec, "tcp:"))
		if err != nil {
			return nil, err
		}
		return net.Listen("tcp", addr)
	}
	path := strings.TrimPrefix(spec, "unix:")
	_ = os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, mode); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	path := fs.String("config", defaultConfig, "config file")
	fs.Parse(args)
	cfg, raw, err := LoadConfig(*path)
	if err != nil {
		return err
	}
	if err := ApplyRunAsEnv(cfg); err != nil {
		return err
	}
	if err := hardenProcess(); err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	ids, err := PinIdentities(cfg, sysLookup())
	if err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	cg, err := SetupCgroups(cfg.cgroupMount(), "/proc/self/cgroup")
	if err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	if err := os.MkdirAll(cfg.stateDir(), 0o700); err != nil {
		return err
	}
	creds, err := LoadCredStore(cfg.credentialsPath())
	if err != nil {
		return err
	}
	audit, err := OpenAudit(cfg.auditPath())
	if err != nil {
		return err
	}
	defer audit.Close()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	o := NewOpsd(ctx, cfg, ids, audit, creds, &ExecRunner{cg: cg, cwd: &cwdChecker{denyUIDs: cfg.DenyCwdOwnerUIDs, denyPrefixes: cfg.DenyCwdPrefixes, agentGroups: systemAgentGroups(cfg.DenyCwdOwnerUIDs)}}, buildCommit)

	auditFn := func(e string, f map[string]any) { o.auditf(e, f) }
	cl, err := listen("unix:"+cfg.ControlSocket, 0o600)
	if err != nil {
		return err
	}
	gid := cfg.ControlPeerUID
	if cfg.ControlPeerGID != nil {
		gid = *cfg.ControlPeerGID
	}
	if err := os.Chown(cfg.ControlSocket, cfg.ControlPeerUID, gid); err != nil {
		return fmt.Errorf("chown control socket: %w", err)
	}
	al, err := listen("unix:"+cfg.AdminSocket, 0o600)
	if err != nil {
		return err
	}
	if strings.HasPrefix(cfg.WebListen, "unix:") {
		_ = os.Chmod(filepath.Dir(strings.TrimPrefix(cfg.WebListen, "unix:")), 0o750)
	}
	wl, err := listen(cfg.WebListen, 0o600)
	if err != nil {
		return err
	}

	ctlL := &peerListener{Listener: cl, allowUID: cfg.ControlPeerUID, peerFn: getPeerCred, audit: auditFn, listener: "control"}
	admL := &peerListener{Listener: al, allowUID: 0, peerFn: getPeerCred, audit: auditFn, listener: "admin"}
	servers := []*http.Server{
		{Handler: o.ControlHandler(), ConnContext: connContext},
		{Handler: o.AdminHandler(), ConnContext: connContext},
		{Handler: o.WebHandler(), ReadHeaderTimeout: 10 * time.Second},
	}
	lns := []net.Listener{ctlL, admL, wl}
	for i, s := range servers {
		go func() {
			if err := s.Serve(lns[i]); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("serve %d: %v", i, err)
				cancel()
			}
		}()
	}
	sum := sha256.Sum256(raw)
	o.auditf("opsd.started", map[string]any{"version": buildCommit, "config_sha256": fmt.Sprintf("%x", sum)})
	log.Printf("workbench-opsd %s serving (origin %s, %d credential(s))", buildCommit, cfg.Origin, len(creds.Active()))

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-hup:
			if err := audit.Reopen(); err != nil {
				log.Printf("audit reopen failed: %v", err)
			}
		case <-tick.C:
			o.Sweep()
		case <-ctx.Done():
			o.auditf("opsd.stopping", nil)
			sctx, c := context.WithTimeout(context.Background(), 10*time.Second)
			for _, s := range servers {
				_ = s.Shutdown(sctx)
			}
			c()
			return nil
		}
	}
}

// ---- admin-socket client ----

func adminClient(cfg *Config) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", cfg.AdminSocket)
	}}, Timeout: 15 * time.Second}
}

func adminDo(cfg *Config, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://opsd"+path, rd)
	req.Header.Set("Content-Type", "application/json")
	resp, err := adminClient(cfg).Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach the daemon on %s (is workbench-opsd running, and are you root?): %w", cfg.AdminSocket, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		var eb struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(b, &eb)
		return fmt.Errorf("%s: %s", eb.Error.Code, eb.Error.Message)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func cmdEnroll(args []string) error {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	label := fs.String("label", "", "name for this security key")
	cfg, _, err := loadCfg(fs, args)
	if err != nil {
		return err
	}
	var out struct{ URL string }
	if err := adminDo(cfg, "POST", "/admin/enroll", map[string]string{"label": *label}, &out); err != nil {
		return err
	}
	fmt.Println("Open this URL in a desktop browser with your security key (valid 10 minutes):")
	fmt.Println(out.URL)
	return nil
}

func cmdCredentials(args []string) error {
	if len(args) == 0 {
		return errors.New("credentials: want list|revoke <id>")
	}
	sub := args[0]
	fs := flag.NewFlagSet("credentials", flag.ExitOnError)
	cfg, rest, err := loadCfg(fs, args[1:])
	if err != nil {
		return err
	}
	switch sub {
	case "list":
		cs, err := LoadCredStore(cfg.credentialsPath())
		if err != nil {
			return err
		}
		for _, c := range cs.All() {
			state := "active"
			if c.Revoked {
				state = "REVOKED"
			}
			fmt.Printf("%s\t%s\talg=%d\tsign_count=%d\t%s\t%s\n", c.ID, c.Label, c.Alg, c.SignCount, c.CreatedAt, state)
		}
		return nil
	case "revoke":
		if len(rest) != 1 {
			return errors.New("credentials revoke <id>")
		}
		return adminDo(cfg, "POST", "/admin/credentials/"+rest[0]+"/revoke", map[string]string{}, nil)
	}
	return fmt.Errorf("unknown credentials subcommand %q", sub)
}

func cmdApprove(args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("approve", flag.ExitOnError)
	cfg, rest, err := loadCfg(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return errors.New("approve <id>")
	}
	var v adminRequestView
	if err := adminDo(cfg, "GET", "/admin/requests/"+rest[0], nil, &v); err != nil {
		return err
	}
	fmt.Fprintf(out, "request  %s  [%s]\nstate    %s\nrun_as   %s\ncwd      %s\ntimeout  %dms\nsecrets  %s\nexpires  %s\ncommand:\n%s\n",
		v.ID, v.Short, v.State, v.RunAs, v.Cwd, v.TimeoutMS, strings.Join(v.SecretEnvKeys, ","), v.ExpiresAt, v.Command)
	for _, p := range v.Provenance {
		fmt.Fprintln(out, p)
	}
	fmt.Fprint(out, "approve? [y/N] ")
	ans, _ := bufio.NewReader(in).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		fmt.Fprintln(out, "not approved")
		return nil
	}
	if err := adminDo(cfg, "POST", "/admin/requests/"+rest[0]+"/approve", map[string]string{}, nil); err != nil {
		return err
	}
	fmt.Fprintln(out, "confirmed (audited via=cli)")
	return nil
}

func cmdAudit(args []string) error {
	if len(args) == 0 || args[0] != "verify" {
		return errors.New("audit verify [file...]")
	}
	files := args[1:]
	if len(files) == 0 {
		files = []string{"/var/log/workbench-opsd/audit.jsonl"}
	}
	n, err := VerifyAuditFiles(files...)
	if err != nil {
		return fmt.Errorf("AUDIT CHAIN BROKEN after %d verified line(s): %w", n, err)
	}
	fmt.Printf("ok: %d line(s) verified across %d file(s)\n", n, len(files))
	return nil
}
