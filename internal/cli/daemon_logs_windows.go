package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func plainLogDir(info os.FileInfo) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && info.IsDir() && data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func makeLogDir(parent *os.Root) error {
	f, err := createPrivate(parent, "logs", true)
	if err != nil {
		return err
	}
	return f.Close()
}

func createLog(dir *os.Root, name string) (*os.File, error) {
	return createPrivate(dir, name, false)
}

// An elevated token's default owner can be Administrators. Set the account
// owner and protected DACL atomically on each object, including every file.
func createPrivate(parent *os.Root, name string, directory bool) (*os.File, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sid := user.User.Sid.String()
	flags := ""
	options := uint32(windows.FILE_NON_DIRECTORY_FILE)
	if directory {
		flags = "OICI"
		options = windows.FILE_DIRECTORY_FILE
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;" + flags + ";FA;;;" + sid + ")")
	if err != nil {
		return nil, err
	}
	base, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = base.Close() }()
	object, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory:      windows.Handle(base.Fd()),
		ObjectName:         object,
		SecurityDescriptor: sd,
		Attributes:         windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var h windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, windows.FILE_GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES, &attrs, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.FILE_CREATE, options|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), filepath.Join(parent.Name(), name)), nil
}

func privateLog(dir *os.Root, name string, info os.FileInfo) bool {
	f, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	actual, err := f.Stat()
	return err == nil && os.SameFile(info, actual) && privateLogFile(f, actual)
}

func privateLogFile(f *os.File, info os.FileInfo) bool {
	h := windows.Handle(f.Fd())
	defer runtime.KeepAlive(f)
	var data windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &data) != nil || data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || !info.IsDir() && data.NumberOfLinks != 1 {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(user.User.Sid) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		return false
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if windows.GetAce(acl, 0, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(owner) {
		return false
	}
	return !info.IsDir() || ace.Header.AceFlags&windows.OBJECT_INHERIT_ACE != 0
}
