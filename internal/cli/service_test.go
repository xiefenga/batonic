package cli

import (
	"context"
	"errors"
	"flag"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiefenga/batonic/internal/ipc"
	"github.com/xiefenga/batonic/internal/store"
)

// Run the real command dispatcher under TestMain's temporary lock. Only
// test binaries accept this namespace, never the installed CLI.
func TestServiceChild(t *testing.T) {
	if flag.Arg(0) != "service-child" {
		return
	}
	id, err := strconv.ParseUint(flag.Arg(1), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	controlEndpoint = ipc.Isolated(id)
	if err := Execute(t.Context(), flag.Args()[2:], "test", os.Stdout, os.Stderr); err != nil {
		t.Fatal(err)
	}
}

func TestServiceLifecycle(t *testing.T) {
	base := logTestHome(t)
	home := filepath.Join(base, "private state")
	bin := filepath.Join(base, "Tools & Agents", "batonic")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.Mkdir(filepath.Dir(bin), 0700); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(bin, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if err = errors.Join(err, dst.Close()); err != nil {
		t.Fatal(err)
	}

	// Missing checkout and empty tool directory keep polling offline.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	project := offlineProject(filepath.Join(base, "missing checkout"))
	_, err = db.Register(ctx, project)
	if err == nil {
		err = db.SetEnabled(ctx, project.Path, true)
	}
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	id := rand.Uint64()
	previous := controlEndpoint
	controlEndpoint = ipc.Isolated(id)
	defer func() { controlEndpoint = previous }()
	t.Setenv("BATONIC_HOME", home)
	for range 2 {
		cmd := exec.CommandContext(ctx, bin, "-test.run=^TestServiceChild$", "--", "service-child", strconv.FormatUint(id, 10), "daemon")
		cmd.Dir = base
		cmd.Env = []string{"HOME=" + base, "USERPROFILE=" + base, "BATONIC_HOME=" + home, "PATH=" + filepath.Dir(bin), "TMPDIR=" + base, "TEMP=" + base, "TMP=" + base}
		var diag strings.Builder
		cmd.Stdout, cmd.Stderr = &diag, &diag
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		var out strings.Builder
		for {
			out.Reset()
			if Execute(ctx, []string{"daemon", "status"}, "test", &out, io.Discard) == nil {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("early exit: %v %s", err, diag.String())
			case <-time.After(20 * time.Millisecond):
			}
		}
		if !strings.Contains(out.String(), "1 enabled") {
			t.Error("missing enabled project")
		}
		if err := Execute(ctx, []string{"daemon", "stop"}, "test", io.Discard, io.Discard); err != nil {
			t.Error(err)
			cancel()
		}
		if err := <-done; err != nil || strings.Contains(diag.String(), base) || !strings.Contains(diag.String(), "daemon.stopped") {
			t.Fatalf("shutdown: %v %s", err, diag.String())
		}
		if _, err := os.Stat(filepath.Join(home, "test-poll.lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("lock retained")
		}
		if err := Execute(ctx, []string{"daemon", "status"}, "test", io.Discard, io.Discard); err == nil {
			t.Fatal("endpoint still live")
		}
	}
}

func TestSupervisedBlockedStartup(t *testing.T) {
	ctx, home := t.Context(), logTestHome(t)
	t.Setenv("BATONIC_HOME", home)
	db, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	project := offlineProject(filepath.Join(home, "missing"))
	id, err := db.Register(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := db.Claim(ctx, id, 42)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Begin(ctx, task, "coder", t.TempDir(), strings.Repeat("b", 40), "main"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(home, "config.yaml"), []byte("broken: ["), 0600); err != nil {
		t.Fatal(err)
	}
	var diag strings.Builder
	if err = Execute(ctx, []string{"daemon", "--supervised"}, "test", io.Discard, &diag); err != nil || !strings.Contains(diag.String(), "Supervised startup blocked") {
		t.Fatal(err, diag.String())
	}
	rows, err := store.ReadStatus(ctx, home, false, 42)
	if err != nil || len(rows) != 1 || rows[0].Reason != "termination_unconfirmed" {
		t.Fatal(rows, err)
	}
}
