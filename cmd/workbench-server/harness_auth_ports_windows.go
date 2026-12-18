//go:build !unix

package main

// findProcessGroupLoopbackPorts returns the set of TCP LISTEN ports on
// loopback owned by rootPID or its process tree. Windows has no /proc, so
// without a netstat-based implementation the honest answer is an empty set:
// callback forwarding then refuses to dial rather than risk forwarding to an
// unrelated local service.
func findProcessGroupLoopbackPorts(rootPID int) (map[int]bool, error) {
	return map[int]bool{}, nil
}
