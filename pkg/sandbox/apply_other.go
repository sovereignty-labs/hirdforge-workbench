//go:build !linux

package sandbox

import "errors"

// ABI is 0 off Linux. Landlock is a Linux LSM.
func ABI() int { return 0 }

// Available is false off Linux.
func Available() bool { return false }

// Apply reports that the sandbox cannot be installed.
func Apply(Policy) error {
	return errors.New("landlock is only available on linux")
}

// HardenParent is a no-op off Linux.
func HardenParent() {}
