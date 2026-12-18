//go:build unix

package main

import (
	"bufio"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// findProcessGroupLoopbackPorts inspects Linux /proc to return the set of TCP
// LISTEN ports on loopback (or wildcard) owned by rootPID or any process in
// its process group. This guarantees callback forwarding can NEVER dial an
// unrelated local service (e.g. Workbench itself or oauth2-proxy).
func findProcessGroupLoopbackPorts(rootPID int) (map[int]bool, error) {
	ports := map[int]bool{}
	if rootPID <= 0 {
		return ports, nil
	}
	pgid, err := syscall.Getpgid(rootPID)
	if err != nil {
		pgid = rootPID
	}
	inodes := map[string]bool{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return ports, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if pid != rootPID {
			p, err := syscall.Getpgid(pid)
			if err != nil || p != pgid {
				continue
			}
		}
		fds, err := os.ReadDir(filepath.Join("/proc", e.Name(), "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join("/proc", e.Name(), "fd", fd.Name()))
			if err != nil {
				continue
			}
			if strings.HasPrefix(target, "socket:[") && strings.HasSuffix(target, "]") {
				inode := target[len("socket:[") : len(target)-1]
				inodes[inode] = true
			}
		}
	}
	if len(inodes) == 0 {
		return ports, nil
	}
	for _, procNet := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		parseProcNetTCPListen(procNet, inodes, ports)
	}
	return ports, nil
}

func parseProcNetTCPListen(path string, wantInodes map[string]bool, out map[int]bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 {
			continue
		}
		// fields[1] = local_address (HEXIP:HEXPORT), fields[3] = st ("0A" = LISTEN), fields[9] = inode
		if fields[3] != "0A" || !wantInodes[fields[9]] {
			continue
		}
		addrHex, portHex, ok := strings.Cut(fields[1], ":")
		if !ok {
			continue
		}
		if !isLoopbackOrWildcardProcHex(addrHex) {
			continue
		}
		p, err := strconv.ParseInt(portHex, 16, 32)
		if err == nil && p > 0 && p <= 65535 {
			out[int(p)] = true
		}
	}
}

func isLoopbackOrWildcardProcHex(hexIP string) bool {
	b, err := hex.DecodeString(hexIP)
	if err != nil {
		return false
	}
	switch len(b) {
	case 4:
		// /proc/net/tcp IPv4 is host byte order (little-endian on x86_64/arm64).
		ip := net.IPv4(b[3], b[2], b[1], b[0])
		return ip.IsLoopback() || ip.IsUnspecified()
	case 16:
		// /proc/net/tcp6 IPv6 is four 32-bit little-endian words.
		var ip [16]byte
		for w := 0; w < 4; w++ {
			ip[w*4+0] = b[w*4+3]
			ip[w*4+1] = b[w*4+2]
			ip[w*4+2] = b[w*4+1]
			ip[w*4+3] = b[w*4+0]
		}
		nip := net.IP(ip[:])
		return nip.IsLoopback() || nip.IsUnspecified()
	default:
		return false
	}
}
