//go:build windows

package main

import "testing"

func createTestFIFO(t *testing.T, path string) bool {
	t.Helper()
	return false
}
