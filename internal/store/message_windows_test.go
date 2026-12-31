package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func setMessageACL(t *testing.T, path, extra string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + sid.String() + ")" + extra)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, sid, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func secureMessageHome(t *testing.T, home string) {
	t.Helper()
	setMessageACL(t, home, "")
	setMessageACL(t, filepath.Join(home, "batonic.db"), "")
}

func TestWindowsMessageStorage(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	for _, name := range []string{"", "batonic.db", "batonic.db-journal", "batonic.db-wal", "batonic.db-shm"} {
		t.Run("object-"+name, func(t *testing.T) {
			home := t.TempDir()
			for _, file := range []string{"batonic.db", name} {
				if file != "" {
					if err := os.WriteFile(filepath.Join(home, file), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			secureMessageHome(t, home)
			path := filepath.Join(home, name)
			setMessageACL(t, path, "")
			if !privateStorage(home) {
				t.Fatal("private object refused")
			}
			setMessageACL(t, path, "(A;;FR;;;BU)")
			if privateStorage(home) {
				t.Fatal("accepted Users read access")
			}
			for _, sddl := range []string{"O:SYD:P(A;OICI;FA;;;" + sid + ")", "O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")(A;ID;FR;;;BU)", "O:" + sid + "D:NO_ACCESS_CONTROL"} {
				sd, err := windows.SecurityDescriptorFromString(sddl)
				if err != nil || privateDescriptor(sd, user.User.Sid, name == "") {
					t.Fatal("unsafe owner or DACL", err)
				}
			}
		})
	}
}

func TestWindowsSharedDatabaseRejectsQueue(t *testing.T) {
	ctx := t.Context()
	home, path := t.TempDir(), t.TempDir()
	db := openStore(t, home)
	secureMessageHome(t, home)
	projectID, err := db.Register(ctx, project(path))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.SetEnabled(ctx, path, true); err != nil {
		t.Fatal(err)
	}
	ok := mustTask(t)
	task := ok(db.Begin(ctx, claim(t, db, projectID, 42), "codex", t.TempDir(), baseline, "main"))
	task = ok(db.SaveSession(ctx, task, "private-session", nil))
	task = ok(db.StartTurn(ctx, task))
	m := Instruction{strings.Repeat("2", 32), "never store this plaintext"}
	setMessageACL(t, filepath.Join(home, "batonic.db"), "(A;;FR;;;BU)")
	if !errors.Is(db.QueueMessage(ctx, task.Recipient(), m), ErrStale) {
		t.Fatal("accepted shared database")
	}
	var n int
	if err = db.db.QueryRowContext(ctx, "SELECT count(*) FROM task_messages").Scan(&n); err != nil || n != 0 {
		t.Fatal("stored rejected instruction", err)
	}
	secureMessageHome(t, home)
	if err = db.QueueMessage(ctx, task.Recipient(), m); err != nil {
		t.Fatal(err)
	}
}
