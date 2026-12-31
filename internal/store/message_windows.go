package store

import (
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

func privateObject(path string, info os.FileInfo) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return false
	}
	h := windows.Handle(f.Fd())
	var data windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &data) != nil || data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || !info.IsDir() && data.NumberOfLinks != 1 {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	return err == nil && privateDescriptor(sd, user.User.Sid, info.IsDir())
}

func privateDescriptor(sd *windows.SECURITY_DESCRIPTOR, user *windows.SID, dir bool) bool {
	defer runtime.KeepAlive(sd)
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(user) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	var account, inherit bool
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case sid.Equals(user):
			account = account || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0
			inherit = inherit || ace.Header.AceFlags&windows.OBJECT_INHERIT_ACE != 0
		case sid.IsWellKnown(windows.WinLocalSystemSid), sid.IsWellKnown(windows.WinBuiltinAdministratorsSid):
		default:
			return false
		}
	}
	return account && (!dir || inherit)
}
