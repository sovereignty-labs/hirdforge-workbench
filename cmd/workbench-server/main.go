// Command workbench-server is the v2 workbench server: a single Go binary
// serving the /api/v1 contract and the embedded web/ shell (spec
// §3; docs/specs/PHASE2_EXECUTION_SPEC_v2.md, Task 2.0). Task 2.0 ships the
// skeleton — config, the D11 bind gate, /health, and the embedded shell
// placeholder; the API routes land with Tasks 2.2-2.5.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/sandbox"
)

func main() {
	// Before flags and config: the sandbox helper must not need a token,
	// a data dir, or TLS. It restricts itself and replaces this process.
	if len(os.Args) > 1 && os.Args[1] == "harness-exec" {
		if err := runHarnessExec(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "workbench-server harness-exec: %v\n", err)
			os.Exit(127)
		}
		return
	}
	sandbox.HardenParent()
	addrFlag := flag.String("addr", "", "listen address (host:port); overrides HIRDFORGE_WORKBENCH_HOST/PORT")
	openFlag := flag.Bool("open", false, "once the listener is bound, open the local URL in the default browser (env: HIRDFORGE_WORKBENCH_OPEN=1)")
	tlsCertFlag := flag.String("tls-cert", "", "TLS certificate file; overrides HIRDFORGE_WORKBENCH_TLS_CERT (Task 6.2: operator-supplied, both-or-neither with --tls-key)")
	tlsKeyFlag := flag.String("tls-key", "", "TLS key file; overrides HIRDFORGE_WORKBENCH_TLS_KEY")
	rotateFlag := flag.Bool("rotate-token", false, "rotate the stored bearer token (explicit operator action; prints the new token once) and exit")
	rememberFlag := flag.String("remember-gitea-token", "", "store a Gitea token in the OS keychain for a forge host (<host>=<token>) and exit (Task 6.4)")
	versionFlag := flag.Bool("version", false, "print the workbench-server version and exit")
	healthcheckFlag := flag.Bool("healthcheck", false, "probe GET /health on the configured port and exit 0 on HTTP 200, 1 otherwise")
	flag.Parse()

	// -version: release tooling (.github/workflows/release.yml) verifies the
	// packaged Windows binary with `workbench-server.exe -version` before
	// launch, so the flag must short-circuit before any config, keychain, or
	// store work. Prints Version (matching /health) with an optional short
	// commit suffix when buildCommit is injected.
	if *versionFlag {
		fmt.Printf("workbench-server %s\n", versionLine())
		return
	}
	// -healthcheck: a liveness probe for service managers and CI. Exits 0 only
	// on an HTTP 200 from /health within 4 seconds.
	if *healthcheckFlag {
		os.Exit(runHealthcheck(healthcheckPort(*addrFlag)))
	}

	cfg, err := ResolveConfig(*addrFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
		os.Exit(1)
	}
	if *tlsCertFlag != "" {
		cfg.TLSCert = *tlsCertFlag
	}
	if *tlsKeyFlag != "" {
		cfg.TLSKey = *tlsKeyFlag
	}

	kc, err := newKeychain(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
		os.Exit(1)
	}

	if *rotateFlag {
		tok, err := rotateToken(&cfg, kc)
		if err != nil {
			fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "workbench-server: bearer token rotated (stored in keychain, account %q); shown once, not printed again: %s\n", bearerAccount(cfg.DataDir), tok)
		return
	}

	if *rememberFlag != "" {
		account, err := rememberGiteaToken(kc, *rememberFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "workbench-server: gitea token for %s stored in keychain (account %q); the token is not printed\n", account, account)
		return
	}

	// Check multi-user / OIDC posture once before token resolution and bind
	// validation (read-only peek at existing state.sqlite without creating
	// dataDir or the DB file).
	multiUserAuth := cfg.multiUserAuthConfigured(hasExistingUsers(cfg.DataDir))

	// Task 6.1: the token stops being env-only — env wins, then multi-user /
	// OIDC mode stays cleanly tokenless (authMiddleware fails closed even
	// pre-setup), then the keychain (restart reads it), then a mint on a
	// non-loopback first start. A non-loopback bind without multi-user auth
	// that cannot obtain a token refuses to start.
	if err := resolveTokenWithMode(&cfg, kc, multiUserAuth); err != nil {
		fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
		os.Exit(1)
	}

	// D11 (generalized by Task 6.2): a non-loopback bind without a token or
	// multi-user/OIDC auth refuses to start; so does any non-loopback bind
	// without TLS (credentials over plaintext are a broadcast).
	if err := validateBindAddrAuth(cfg.Addr, cfg.Token, cfg.TLSCert != "" && cfg.TLSKey != "", multiUserAuth); err != nil {
		fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
		os.Exit(1)
	}

	// Task 6.2: the cert must exist and parse at startup — a broken cert is
	// a refuse-to-start, never a plaintext fallback. Before NewServer: a
	// refused config must not create the data dir or open the store.
	tlsCfg, err := loadTLSCert(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
		os.Exit(1)
	}

	srv, err := NewServer(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
		os.Exit(1)
	}
	// Task 9.4: the env inference URL is the migrated default endpoint
	// (installed once, when no endpoint row exists), and the picker's
	// initial state is a probe of every live endpoint (a failure is loud
	// in the picker, never a startup block).
	srv.migrateDefaultEndpoint()
	srv.probeAllEndpoints(context.Background())
	srv.startEndpointProbeRecovery()
	// Release the store's DB handle on the way out (WAL checkpoint on close).
	// closeServer is also called explicitly before every os.Exit below: a
	// deferred call is skipped by os.Exit, which would skip the session drain
	// and the WAL checkpoint exactly when run() failed. Close is idempotent.
	closeServer := func() {
		if err := srv.Close(); err != nil {
			log.Printf("workbench-server: close: %v", err)
		}
	}
	defer closeServer()
	log.Printf("workbench-server: data dir %s", srv.DataDir())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// --open (or HIRDFORGE_WORKBENCH_OPEN=1): once the listener is bound,
	// launch the default browser at the local URL — asynchronously, and only
	// for http/https URLs (browser_open.go refuses the rest). A failed
	// launch is a log line, never a server exit.
	openIt := *openFlag || envOpenRequested(os.Getenv("HIRDFORGE_WORKBENCH_OPEN"))
	var onListen []func(string)
	if openIt {
		onListen = []func(string){func(boundAddr string) {
			u, err := browserURL(boundAddr, tlsCfg != nil)
			if err != nil {
				log.Printf("workbench-server: --open: %v", err)
				return
			}
			if err := openBrowserAsync(u, runtime.GOOS); err != nil {
				log.Printf("workbench-server: --open: %v", err)
				return
			}
			log.Printf("workbench-server: opened %s in the default browser", u)
		}}
	}

	if err := run(ctx, cfg.Addr, srv.Handler(), tlsCfg, onListen...); err != nil {
		fmt.Fprintf(os.Stderr, "workbench-server: %v\n", err)
		closeServer()
		os.Exit(1)
	}
}

// versionLine returns the string -version prints: Version (the same value
// /health reports as "version") whenever it is set to a real version
// (non-empty and not "dev"), suffixed with the short build commit when
// buildCommit is also injected. When Version is empty or "dev", it falls back
// to buildCommit if present.
func versionLine() string {
	v := strings.TrimSpace(Version)
	c := strings.TrimSpace(buildCommit)
	if v != "" && v != "dev" {
		if c != "" {
			short := c
			if len(short) > 7 {
				short = short[:7]
			}
			return fmt.Sprintf("%s (%s)", v, short)
		}
		return v
	}
	if c != "" {
		return c
	}
	if v != "" {
		return v
	}
	return "dev"
}

// healthcheckPort resolves the port -healthcheck probes: the -addr flag wins
// (when it carries a host:port), then HIRDFORGE_WORKBENCH_PORT, then 7777 —
// Workbench's default listen port.
func healthcheckPort(addrFlag string) string {
	if addrFlag != "" {
		if _, portStr, err := net.SplitHostPort(addrFlag); err == nil {
			return portStr
		}
	}
	if p := os.Getenv("HIRDFORGE_WORKBENCH_PORT"); p != "" {
		return p
	}
	return "7777"
}

// runHealthcheck performs one GET against http://127.0.0.1:<port>/health with
// a 4-second budget and returns the process exit code: 0 on HTTP 200, 1 for
// any other status, connection error, or timeout.
func runHealthcheck(port string) int {
	url := fmt.Sprintf("http://127.0.0.1:%s/health", port)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return 0
	}
	return 1
}
