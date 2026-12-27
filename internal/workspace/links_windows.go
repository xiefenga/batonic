package workspace

import (
	"os"

	"golang.org/x/sys/windows"
)

func singleLink(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	return file.Close() == nil && err == nil && info.NumberOfLinks == 1
}
