//go:build darwin || linux

package cli

import (
	"os"
	"syscall"
)

func plainLogDir(info os.FileInfo) bool { return info.IsDir() }
func makeLogDir(parent *os.Root) error  { return parent.Mkdir("logs", 0700) }

func createLog(dir *os.Root, name string) (*os.File, error) {
	return dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

func privateLog(_ *os.Root, _ string, info os.FileInfo) bool { return privateLogFile(nil, info) }

func privateLogFile(_ *os.File, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && info.Mode().Perm()&0077 == 0 && (info.IsDir() || st.Nlink == 1)
}
