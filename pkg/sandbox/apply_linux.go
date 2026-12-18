//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// minABI is the first Landlock ABI with TCP connect rules. Filesystem-only
// ABIs (the 5.15 nodes under the prod pod report ABI 1) cannot keep the
// network half of the sandbox promise, so they count as unavailable.
const minABI = 3

// netPortRule is LANDLOCK_RULE_NET_PORT. x/sys v0.47 has the path rule
// constant and not this one.
const netPortRule = 2

// landlockNetPortAttr matches struct landlock_net_port_attr.
type landlockNetPortAttr struct {
	AllowedAccess uint64
	Port          uint64
}

// ABI is the kernel's Landlock ABI, or 0 when the syscall is missing or blocked.
func ABI() int {
	abi, err := landlockABI()
	if err != nil {
		return 0
	}
	return abi
}

// Available reports whether Apply can enforce filesystem and TCP-connect rules.
func Available() bool { return ABI() >= minABI }

func landlockABI() (int, error) {
	abi, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, uintptr(unix.LANDLOCK_CREATE_RULESET_VERSION))
	if e != 0 {
		return 0, e
	}
	if abi <= 0 {
		return 0, errors.New("landlock ABI is 0")
	}
	return int(abi), nil
}

// Apply restricts the calling thread to policy. The harness-exec helper
// calls this and then execs: exec replaces every thread, and the new
// program inherits the domain. A later call can only tighten it.
func Apply(p Policy) error {
	abi, err := landlockABI()
	if err != nil {
		return fmt.Errorf("landlock: %w", err)
	}
	if abi < minABI {
		return fmt.Errorf("landlock ABI %d cannot restrict TCP connect", abi)
	}
	readBits, writeBits := accessMasks(abi)
	// TCP bind and connect are handled in every mode: an unhandled right is
	// an unrestricted one. AllowEphemeralTCP adds rules below; it does not
	// switch the network confinement off.
	attr := unix.LandlockRulesetAttr{
		Access_fs:  writeBits,
		Access_net: unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP,
	}
	fd, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if e != 0 {
		return fmt.Errorf("landlock: create ruleset: %w", e)
	}
	ruleset := int(fd)
	unix.CloseOnExec(ruleset)
	defer unix.Close(ruleset)

	for _, path := range p.Read {
		if err := addPath(ruleset, path, readBits); err != nil {
			return err
		}
	}
	for _, path := range p.Write {
		if err := addPath(ruleset, path, writeBits); err != nil {
			return err
		}
	}
	for _, port := range p.Ports {
		nattr := landlockNetPortAttr{AllowedAccess: unix.LANDLOCK_ACCESS_NET_CONNECT_TCP, Port: uint64(port)}
		if err := addRule(ruleset, netPortRule, unsafe.Pointer(&nattr)); err != nil {
			return fmt.Errorf("landlock: allow port %d: %w", port, err)
		}
	}
	if p.AllowEphemeralTCP {
		// A harness that runs its own server on an OS-chosen port binds
		// port 0 and then connects to whatever the kernel picked. Landlock
		// has no "the port I was just given" rule, so the whole ephemeral
		// range is allowed for bind and connect, plus bind on port 0 (which
		// the kernel translates to that range). Everything outside the
		// range — a forge on 22 or 443, the Workbench API, a database —
		// still needs to be in Ports.
		zero := landlockNetPortAttr{AllowedAccess: unix.LANDLOCK_ACCESS_NET_BIND_TCP, Port: 0}
		if err := addRule(ruleset, netPortRule, unsafe.Pointer(&zero)); err != nil {
			return fmt.Errorf("landlock: allow bind on port 0: %w", err)
		}
		lo, hi := ephemeralPortRange()
		both := uint64(unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP)
		for port := lo; port <= hi; port++ {
			nattr := landlockNetPortAttr{AllowedAccess: both, Port: uint64(port)}
			if err := addRule(ruleset, netPortRule, unsafe.Pointer(&nattr)); err != nil {
				return fmt.Errorf("landlock: allow ephemeral port %d: %w", port, err)
			}
		}
	}
	// restrict_self returns EPERM unless the thread has set no_new_privs
	// (or holds CAP_SYS_ADMIN). The bit is inherited across exec, so the
	// harness cannot gain privileges through a setuid helper either.
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("landlock: no_new_privs: %w", err)
	}
	if _, _, e := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); e != 0 {
		return fmt.Errorf("landlock: restrict: %w", e)
	}
	return nil
}

func accessMasks(abi int) (read, write uint64) {
	write = unix.LANDLOCK_ACCESS_FS_EXECUTE |
		unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM
	if abi >= 2 {
		write |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		write |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	// IOCTL_DEV (ABI 4) stays unhandled. Handling it without granting it
	// on /dev would break ordinary device ioctls, and the design does not
	// ask for ioctl confinement.
	read = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	return read, write
}

func addPath(ruleset int, path string, access uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("landlock: open %s: %w", path, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("landlock: stat %s: %w", path, err)
	}
	access, err = accessForType(access, st.Mode)
	if err != nil {
		return fmt.Errorf("landlock: %s: %w", path, err)
	}
	if access == 0 {
		return nil
	}
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
	if err := addRule(ruleset, unix.LANDLOCK_RULE_PATH_BENEATH, unsafe.Pointer(&attr)); err != nil {
		return fmt.Errorf("landlock: allow %s: %w", path, err)
	}
	return nil
}

// accessForType drops rights the kernel rejects for that file type. A
// regular file cannot carry directory rights such as READ_DIR; passing
// them makes add_rule return EINVAL.
func accessForType(access uint64, mode uint32) (uint64, error) {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return access, nil
	case unix.S_IFREG, unix.S_IFCHR, unix.S_IFBLK, unix.S_IFIFO, unix.S_IFSOCK:
		const fileBits = unix.LANDLOCK_ACCESS_FS_EXECUTE |
			unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
			unix.LANDLOCK_ACCESS_FS_READ_FILE |
			unix.LANDLOCK_ACCESS_FS_TRUNCATE
		return access & fileBits, nil
	default:
		return 0, fmt.Errorf("unsupported file type %o", mode&unix.S_IFMT)
	}
}

func addRule(ruleset int, ruleType uintptr, attr unsafe.Pointer) error {
	_, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), ruleType, uintptr(attr), 0, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

// HardenParent clears PR_SET_DUMPABLE on the server process so the kernel marks
// /proc/<server-pid>/environ and /proc/<server-pid>/mem root-owned 0400,
// preventing child harness processes (such as Bun-based OpenCode, which needs
// /proc read access for child /proc/self/maps) from inspecting server secrets.
func HardenParent() {
	_ = unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}

// ephemeralPortRange is the kernel's local port range (the ports a bind to
// port 0 can be given). The compiled-in Linux default is used when the
// sysctl cannot be read or parsed.
func ephemeralPortRange() (lo, hi int) {
	const defLo, defHi = 32768, 60999
	raw, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return defLo, defHi
	}
	f := strings.Fields(string(raw))
	if len(f) != 2 {
		return defLo, defHi
	}
	a, errA := strconv.Atoi(f[0])
	b, errB := strconv.Atoi(f[1])
	if errA != nil || errB != nil || a < 1 || b > 65535 || a > b {
		return defLo, defHi
	}
	return a, b
}
