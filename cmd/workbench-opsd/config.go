package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"
)

// RunAsConfig pins an execution identity (D57 §2, §5.3).
type RunAsConfig struct {
	User        string   `json:"user"`
	UID         int      `json:"uid"`
	GID         int      `json:"gid"`
	ExtraGroups []string `json:"extra_groups"`
}

// Config is /etc/workbench-opsd/config.json (root:root 0600).
type Config struct {
	ControlSocket  string `json:"control_socket"`
	AdminSocket    string `json:"admin_socket"`
	ControlPeerUID int    `json:"control_peer_uid"`
	// ControlPeerGID is optional; the control socket is chowned to
	// control_peer_uid:control_peer_gid (default gid = uid).
	ControlPeerGID *int   `json:"control_peer_gid,omitempty"`
	WebListen      string `json:"web_listen"`
	RPID           string `json:"rp_id"`
	Origin         string `json:"origin"`

	RunAs map[string]RunAsConfig `json:"run_as"`

	DenyCwdOwnerUIDs []int    `json:"deny_cwd_owner_uids"`
	DenyCwdPrefixes  []string `json:"deny_cwd_prefixes"`

	ProposalTTL         string `json:"proposal_ttl"`
	ConfirmWindow       string `json:"confirm_window"`
	MaxPending          int    `json:"max_pending"`
	MaxRunning          int    `json:"max_running"`
	MaxProposalsPerHour int    `json:"max_proposals_per_hour"`

	// Optional path overrides (defaults are the systemd-managed locations).
	StateDir    string `json:"state_dir,omitempty"`
	AuditLog    string `json:"audit_log,omitempty"`
	CgroupMount string `json:"cgroup_mount,omitempty"`

	proposalTTL   time.Duration
	confirmWindow time.Duration
}

func (c *Config) stateDir() string {
	if c.StateDir != "" {
		return c.StateDir
	}
	return "/var/lib/workbench-opsd"
}

func (c *Config) auditPath() string {
	if c.AuditLog != "" {
		return c.AuditLog
	}
	return "/var/log/workbench-opsd/audit.jsonl"
}

func (c *Config) cgroupMount() string {
	if c.CgroupMount != "" {
		return c.CgroupMount
	}
	return "/sys/fs/cgroup"
}

func (c *Config) credentialsPath() string { return filepath.Join(c.stateDir(), "credentials.json") }
func (c *Config) enrollPendingPath() string {
	return filepath.Join(c.stateDir(), "enroll-pending.json")
}

// LoadConfig reads, strictly decodes and validates the config file. It also
// returns the SHA-256-able raw bytes via the second result for the
// opsd.started config digest.
func LoadConfig(path string) (*Config, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &c, raw, nil
}

// ApplyRunAsEnv applies the OSS environment override to a loaded config:
// WORKBENCH_OPSD_RUN_AS_USER selects the non-root execution identity's system
// user name (its uid/gid must then match the "kit" run_as entry — a renamed
// account is re-pointed by editing run_as directly). It lets every non-"kit"
// OSS deployment start without a per-host config edit, while "root" stays
// refused unless run_as.root was configured explicitly and uid/gid pinning is
// enforced either way.
func ApplyRunAsEnv(c *Config) error {
	name := strings.TrimSpace(os.Getenv("WORKBENCH_OPSD_RUN_AS_USER"))
	if name == "" {
		return nil
	}
	if name == "root" {
		return errors.New("WORKBENCH_OPSD_RUN_AS_USER must not be root (configure run_as.root explicitly)")
	}
	r, ok := c.RunAs["kit"]
	if !ok {
		return errors.New("WORKBENCH_OPSD_RUN_AS_USER set but run_as.kit is not configured")
	}
	u, err := user.Lookup(name)
	if err != nil {
		return fmt.Errorf("WORKBENCH_OPSD_RUN_AS_USER %q: %w", name, err)
	}
	if u.Uid != fmt.Sprint(r.UID) || u.Gid != fmt.Sprint(r.GID) {
		return fmt.Errorf("WORKBENCH_OPSD_RUN_AS_USER %q is uid=%s gid=%s but run_as.kit pins uid=%d gid=%d; edit the config instead", name, u.Uid, u.Gid, r.UID, r.GID)
	}
	r.User = name
	c.RunAs["kit"] = r
	return nil
}

// Validate checks required fields and fills defaults.
func (c *Config) Validate() error {
	if c.ControlSocket == "" || c.AdminSocket == "" || c.WebListen == "" {
		return errors.New("control_socket, admin_socket and web_listen are required")
	}
	if c.ControlPeerUID <= 0 {
		return errors.New("control_peer_uid must be a non-root uid")
	}
	u, err := url.Parse(c.Origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" {
		return errors.New("origin must be a bare https origin")
	}
	c.Origin = "https://" + u.Host
	if c.RPID == "" || c.RPID != u.Hostname() {
		return errors.New("rp_id must equal the origin's exact host")
	}
	for _, name := range []string{"kit", "root"} {
		r, ok := c.RunAs[name]
		if !ok {
			return fmt.Errorf("run_as.%s is required", name)
		}
		if r.User == "" {
			return fmt.Errorf("run_as.%s.user is required", name)
		}
	}
	if r := c.RunAs["root"]; r.UID != 0 || r.GID != 0 || len(r.ExtraGroups) != 0 {
		return errors.New("run_as.root must be uid 0, gid 0, no extra groups")
	}
	if k := c.RunAs["kit"]; k.UID == 0 || k.GID == 0 {
		return errors.New("run_as.kit must not be uid/gid 0")
	}
	if len(c.RunAs) != 2 {
		return errors.New("run_as may only define kit and root")
	}
	if c.proposalTTL, err = parsePositive("proposal_ttl", c.ProposalTTL, 10*time.Minute); err != nil {
		return err
	}
	if c.confirmWindow, err = parsePositive("confirm_window", c.ConfirmWindow, 120*time.Second); err != nil {
		return err
	}
	if c.MaxPending == 0 {
		c.MaxPending = 8
	}
	if c.MaxRunning == 0 {
		c.MaxRunning = 2
	}
	if c.MaxProposalsPerHour == 0 {
		c.MaxProposalsPerHour = 20
	}
	if c.MaxPending < 0 || c.MaxRunning < 0 || c.MaxProposalsPerHour < 0 {
		return errors.New("limits must be positive")
	}
	if strings.HasPrefix(c.WebListen, "tcp:") {
		if !isLoopbackAddr(strings.TrimPrefix(c.WebListen, "tcp:")) {
			return errors.New("web_listen tcp address must be a loopback IP (never LAN-reachable)")
		}
	} else if !strings.HasPrefix(c.WebListen, "unix:") {
		return errors.New("web_listen must be unix:<path> or tcp:127.0.0.1:<port>")
	}
	return nil
}

func parsePositive(name, s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: invalid duration %q", name, s)
	}
	return d, nil
}

// Identity is a pinned execution identity.
type Identity struct {
	Name       string
	UID, GID   uint32
	Groups     []uint32 // gid first, then extras
	GroupNames []string
	Home       string

	// skipCredential is set by tests only (no CAP_SETUID/CAP_SETGID).
	skipCredential bool
}

// userLookup abstracts os/user so pinning is testable.
type userLookup struct {
	userByName  func(string) (*user.User, error)
	groupByName func(string) (*user.Group, error)
	groupByID   func(string) (*user.Group, error)
}

func sysLookup() userLookup {
	return userLookup{user.Lookup, user.LookupGroup, user.LookupGroupId}
}

// privilegedGroups are refused as run_as extra groups (sudo/admin/wheel grant
// sudo on Debian/Ubuntu/RHEL; disk and shadow expose raw devices and password
// hashes). docker stays allowed by design (D57 §2: root-equivalent, stated).
var privilegedGroups = map[string]bool{
	"sudo": true, "admin": true, "wheel": true, "root": true, "disk": true, "shadow": true,
}

// PinIdentities resolves each run_as with os/user and REFUSES on any
// disagreement with the uid/gids pinned in config (D57 §2).
func PinIdentities(c *Config, lk userLookup) (map[string]*Identity, error) {
	out := map[string]*Identity{}
	for _, name := range []string{"kit", "root"} {
		rc := c.RunAs[name]
		u, err := lk.userByName(rc.User)
		if err != nil {
			return nil, fmt.Errorf("run_as.%s: lookup user %q: %w", name, rc.User, err)
		}
		if u.Uid != fmt.Sprint(rc.UID) || u.Gid != fmt.Sprint(rc.GID) {
			return nil, fmt.Errorf("run_as.%s: system user %q is uid=%s gid=%s but config pins uid=%d gid=%d", name, rc.User, u.Uid, u.Gid, rc.UID, rc.GID)
		}
		if !filepath.IsAbs(u.HomeDir) {
			return nil, fmt.Errorf("run_as.%s: home %q is not absolute", name, u.HomeDir)
		}
		id := &Identity{Name: rc.User, UID: uint32(rc.UID), GID: uint32(rc.GID), Home: u.HomeDir, Groups: []uint32{uint32(rc.GID)}}
		pg, err := lk.groupByID(u.Gid)
		if err != nil {
			return nil, fmt.Errorf("run_as.%s: lookup primary group %s: %w", name, u.Gid, err)
		}
		id.GroupNames = []string{pg.Name}
		seen := map[uint32]bool{id.GID: true}
		for _, gn := range rc.ExtraGroups {
			g, err := lk.groupByName(gn)
			if err != nil {
				return nil, fmt.Errorf("run_as.%s: lookup group %q: %w", name, gn, err)
			}
			var gid uint32
			if _, err := fmt.Sscanf(g.Gid, "%d", &gid); err != nil {
				return nil, fmt.Errorf("run_as.%s: bad gid %q for group %q", name, g.Gid, gn)
			}
			// Groups that grant root through sudo/polkit or raw devices or
			// secrets may never be granted: elevating to root must be an
			// explicit run_as "root" request, never a side door from kit.
			if privilegedGroups[gn] || gid == 0 {
				return nil, fmt.Errorf("run_as.%s: group %s (gid %d) may not be granted", name, gn, gid)
			}
			if !seen[gid] {
				seen[gid] = true
				id.Groups = append(id.Groups, gid)
				id.GroupNames = append(id.GroupNames, gn)
			}
		}
		out[name] = id
	}
	return out, nil
}
