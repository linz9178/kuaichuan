//go:build !windows

package store

import "os"

// moveFileNoReplace links src to dst without overwriting an existing destination, then removes src.
func moveFileNoReplace(src, dst string) error {
	if err := os.Link(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}
