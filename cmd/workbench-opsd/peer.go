//go:build linux

package main

import (
	"errors"
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// PeerCred is the SO_PEERCRED triple of a unix-socket peer.
type PeerCred struct {
	UID, GID, PID int
}

// getPeerCred reads SO_PEERCRED via unix.GetsockoptUcred. It is a filter and an
// audit field, never authority (D57 §1.1).
func getPeerCred(c net.Conn) (PeerCred, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return PeerCred{}, errors.New("not a unix connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return PeerCred{}, err
	}
	var cred *unix.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return PeerCred{}, err
	}
	if serr != nil {
		return PeerCred{}, serr
	}
	return PeerCred{UID: int(cred.Uid), GID: int(cred.Gid), PID: int(cred.Pid)}, nil
}

func peerExe(pid int) string {
	s, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return ""
	}
	return s
}

// peerListener only returns connections whose peer uid equals allowUID; others
// are closed and audited as peer.refused.
type peerListener struct {
	net.Listener
	allowUID int
	peerFn   func(net.Conn) (PeerCred, error)
	audit    func(event string, fields map[string]any)
	listener string // "control" | "admin"
}

type peerConn struct {
	net.Conn
	Cred PeerCred
}

func (l *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		cred, perr := l.peerFn(c)
		if perr != nil || cred.UID != l.allowUID {
			f := map[string]any{"listener": l.listener, "uid": cred.UID, "pid": cred.PID, "exe": peerExe(cred.PID)}
			if perr != nil {
				f["error"] = perr.Error()
			}
			l.audit("peer.refused", f)
			c.Close()
			continue
		}
		l.audit("peer.connected", map[string]any{"listener": l.listener, "uid": cred.UID, "pid": cred.PID, "exe": peerExe(cred.PID)})
		return &peerConn{Conn: c, Cred: cred}, nil
	}
}
