//go:build !windows

package store

import "syscall"

// FreeSpace returns the free bytes of the disk with the data directory.
func (s *Store) FreeSpace() (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
