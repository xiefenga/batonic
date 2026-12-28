//go:build darwin || linux

package cli

import (
	"os"
	"syscall"
)

func makeLogDir(path string) error { return os.Mkdir(path, 0700) }

func privateLog(_ string, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && info.Mode().Perm()&0077 == 0 && (info.IsDir() || st.Nlink == 1)
}
