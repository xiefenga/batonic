package agent

import (
	"crypto/rand"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processTree windows.Handle

func startOwnedTree(cmd *exec.Cmd) (processTree, string, error) {
	key := "Batonic-" + rand.Text()
	name, _ := windows.UTF16PtrFromString("Global\\" + key)
	job, err := windows.CreateJobObject(nil, name)
	if err != nil && job != 0 {
		_ = windows.CloseHandle(job)
	}
	if err != nil {
		return 0, "", err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, "", err
	}
	// No user code may spawn children before the process belongs to the job.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := cmd.Start(); err != nil {
		_ = windows.CloseHandle(job)
		return 0, "", err
	}
	if err := assignAndResume(job, uint32(cmd.Process.Pid)); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = windows.CloseHandle(job)
		return 0, "", err
	}
	return processTree(job), key, nil
}

func assignAndResume(job windows.Handle, pid uint32) error {
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		return err
	}

	// os/exec closes the primary thread handle. At this point the suspended
	// process has only its initial thread.
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return err
		}
		defer func() { _ = windows.CloseHandle(thread) }()
		_, err = windows.ResumeThread(thread)
		return err
	}
	return err
}

func (t processTree) kill() error {
	return windows.TerminateJobObject(windows.Handle(t), 1)
}

func (t processTree) empty() (bool, error) {
	// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION from winnt.h.
	var info struct {
		Times                                 [4]int64
		PageFaults, Total, Active, Terminated uint32
	}
	err := windows.QueryInformationJobObject(windows.Handle(t), windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	return info.Active == 0, err
}

func (t processTree) release() { _ = windows.CloseHandle(windows.Handle(t)) }

// TreeEmpty checks the original kill-on-close job across logon sessions.
// A job persists until the last handle closes and all members exit.
func TreeEmpty(key string) bool {
	if !strings.HasPrefix(key, "Batonic-") || len(key) != 34 || strings.ContainsAny(key, "\\\x00") {
		return false
	}
	name, _ := windows.UTF16PtrFromString("Global\\" + key)
	open := windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenJobObjectW")
	h, _, err := open.Call(4, 0, uintptr(unsafe.Pointer(name))) // JOB_OBJECT_QUERY
	if h == 0 {
		return err == windows.ERROR_FILE_NOT_FOUND
	}
	tree := processTree(h)
	defer tree.release()
	empty, e := tree.empty()
	return e == nil && empty
}
