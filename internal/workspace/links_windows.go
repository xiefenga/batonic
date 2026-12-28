package workspace

import (
	"os"

	"golang.org/x/sys/windows"
)

func singleLink(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	return file.Close() == nil && info.NumberOfLinks == 1, err
}
