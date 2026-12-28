//go:build darwin || linux

package daemon

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func acquireLock() (io.Closer, error) {
	// Use a fixed directory because TMPDIR and HOME can vary between shells.
	// Never follow links or trust another user's object in the shared directory.
	uid := os.Geteuid()
	path := fmt.Sprintf("/tmp/batonic-%d.lock", uid)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY, 0600)
	if err != nil {
		return nil, err
	}
	fd := int(f.Fd())
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil {
		if int(st.Uid) != uid || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0077 != 0 || st.Nlink != 1 {
			err = os.ErrPermission
		} else {
			err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	// Leave the inode in place so all contenders open the same lock.
	return f, nil
}
