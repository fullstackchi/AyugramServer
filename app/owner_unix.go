//go:build !windows

package app

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// checkOwner refuses to work as another user than the service, above all as
// root. Files that this creates would be closed to the service.
func checkOwner(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return nil // does not exist yet, or opening it explains the problem
	}
	owner := info.Sys().(*syscall.Stat_t).Uid
	if int(owner) == os.Geteuid() {
		return nil
	}
	name := "#" + strconv.Itoa(int(owner))
	if u, err := user.LookupId(strconv.Itoa(int(owner))); err == nil {
		name = u.Username
	}
	return fmt.Errorf("the data folder %s belongs to the user %s. Run the same command as this user: sudo -u %s ayugram-server ...", dir, name, name)
}
