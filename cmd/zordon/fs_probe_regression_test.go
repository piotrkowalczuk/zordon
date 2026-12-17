package main

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zdoc"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
)

func TestDiscoverChain_rejectsFIFOParentAndGlobal(t *testing.T) {
	t.Run("ancestor_fifo", func(t *testing.T) {
		root := t.TempDir()
		zordonHome := filepath.Join(root, ".zordon")
		parent := filepath.Join(root, "parent")
		leaf := filepath.Join(parent, "leaf")
		mustDir(t, zordonHome)
		mustWrite(t, filepath.Join(leaf, invocation.AlphasfileName), "sysenv = []\n")

		fifoPath := filepath.Join(parent, invocation.AlphasfileName)
		mustMkfifo(t, fifoPath)

		t.Chdir(leaf)
		chain, _, err := discoverChain(zordonHome)
		if err == nil {
			t.Fatalf("discoverChain returned nil error with chain=%v; want error rejecting FIFO parent %s", chain, fifoPath)
		}
		if slices.Contains(chain, fifoPath) {
			t.Errorf("discoverChain included FIFO parent %s in chain=%v", fifoPath, chain)
		}
	})

	t.Run("global_fifo", func(t *testing.T) {
		root := t.TempDir()
		zordonHome := filepath.Join(root, ".zordon")
		leaf := filepath.Join(root, "leaf")
		mustDir(t, zordonHome)
		mustWrite(t, filepath.Join(leaf, invocation.AlphasfileName), "sysenv = []\n")

		fifoPath := filepath.Join(zordonHome, invocation.AlphasfileName)
		mustMkfifo(t, fifoPath)

		t.Chdir(leaf)
		chain, _, err := discoverChain(zordonHome)
		if err == nil {
			t.Fatalf("discoverChain returned nil error with chain=%v; want error rejecting global FIFO %s", chain, fifoPath)
		}
		if slices.Contains(chain, fifoPath) {
			t.Errorf("discoverChain included global FIFO %s in chain=%v", fifoPath, chain)
		}
	})
}

func TestDiscoverChain_failClosedOnUnreadableSymlink(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Run("darwin_chmod_h_000_symlink_to_world_writable_dir", func(t *testing.T) {
			if os.Geteuid() == 0 {
				if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
					t.Fatal("ZORDON_REQUIRE_NONROOT=1: cannot test chmod -h 000 symlink EACCES as root")
				}
				return
			}

			root := t.TempDir()
			zordonHome := filepath.Join(root, ".zordon")
			parent := filepath.Join(root, "parent")
			leaf := filepath.Join(parent, "leaf")
			wwDir := filepath.Join(root, "worldwritable")
			mustDir(t, zordonHome)
			mustDir(t, wwDir)
			mustChmod(t, wwDir, 0o777)
			t.Cleanup(func() { _ = os.Chmod(wwDir, 0o755) })

			target := filepath.Join(wwDir, invocation.AlphasfileName)
			mustWrite(t, target, "sysenv = []\n")
			mustChmod(t, target, 0o600)

			mustWrite(t, filepath.Join(leaf, invocation.AlphasfileName), "sysenv = []\n")

			link := filepath.Join(parent, invocation.AlphasfileName)
			if err := zfs.Symlink(target, link); err != nil {
				t.Fatalf("Symlink(%s -> %s): %v", link, target, err)
			}
			// On Darwin, chmod -h 000 blocks readlink(2) (EvalExisting) while
			// stat(2) still traverses the symlink.
			if out, err := exec.Command("/bin/chmod", "-h", "000", link).CombinedOutput(); err != nil {
				t.Fatalf("/bin/chmod -h 000 %s: %v (%s)", link, err, string(out))
			}
			t.Cleanup(func() {
				_ = exec.Command("/bin/chmod", "-h", "755", link).Run()
			})

			t.Chdir(leaf)
			chain, _, err := discoverChain(zordonHome)
			if err == nil {
				t.Fatalf("discoverChain succeeded with chain=%v on unreadable symlink %s pointing into world-writable dir %s; want fail-closed error", chain, link, wwDir)
			}
		})
	}

	t.Run("ancestor_symlink_loop_fails_closed", func(t *testing.T) {
		root := t.TempDir()
		zordonHome := filepath.Join(root, ".zordon")
		parent := filepath.Join(root, "parent")
		leaf := filepath.Join(parent, "leaf")
		mustDir(t, zordonHome)
		mustWrite(t, filepath.Join(leaf, invocation.AlphasfileName), "sysenv = []\n")

		link := filepath.Join(parent, invocation.AlphasfileName)
		if err := zfs.Symlink(link, link); err != nil {
			t.Fatalf("Symlink(%s -> %s): %v", link, link, err)
		}

		t.Chdir(leaf)
		chain, _, err := discoverChain(zordonHome)
		if err == nil {
			t.Fatalf("discoverChain returned nil error with chain=%v on ancestor symlink loop %s; want fail-closed error", chain, link)
		}
	})
}

func TestRunWorkspaceCommands_rejectRegularFile(t *testing.T) {
	const sentinel = "do not delete this user file\n"

	t.Run("rm_force_rejects_and_preserves_file", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		fooFile := filepath.Join(root, invocation.WorkspacesDirName, "foo")
		mustWrite(t, fooFile, sentinel)

		t.Chdir(root)
		err := runWorkspaceRm(discardLogger(), []string{"foo"}, true, zlock.NewGlobalKeychain(home))
		if err == nil {
			t.Errorf("runWorkspaceRm(foo, force=true) = nil on regular file %s; want error", fooFile)
		}
		if !zfs.Exists(fooFile) {
			t.Fatalf("runWorkspaceRm deleted regular file %s", fooFile)
		}
		if got := readBack(t, fooFile); got != sentinel {
			t.Errorf("regular file content = %q, want %q", got, sentinel)
		}
	})

	t.Run("apply_rejects_without_raw_enotdir", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		fooFile := filepath.Join(root, invocation.WorkspacesDirName, "foo")
		mustWrite(t, fooFile, sentinel)

		t.Chdir(root)
		err := runWorkspaceApply(discardLogger(), io.Discard, mustWorkspaceName(t, "foo"), false, false, false, false, home, zlock.NewGlobalKeychain(home))
		if err == nil {
			t.Fatalf("runWorkspaceApply(foo) = nil on regular file %s; want error", fooFile)
		}
		if errors.Is(err, syscall.ENOTDIR) {
			t.Errorf("runWorkspaceApply(foo) leaked raw ENOTDIR (%v); want explicit non-workspace error", err)
		}
		if got := readBack(t, fooFile); got != sentinel {
			t.Errorf("regular file content = %q, want %q", got, sentinel)
		}
	})
}

func TestVerifyWorkspaceDirExactCase_failClosedAndServiceParity(t *testing.T) {
	t.Run("unreadable_workspaces_dir_fails_closed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("ZORDON_REQUIRE_NONROOT=1: cannot test chmod 0111 EACCES as root")
			}
			return
		}

		root := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		proj := invocation.NewProject(root)
		ws := proj.Workspace(mustWorkspaceName(t, "foo"))
		if err := ws.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}

		wsDir := proj.WorkspacesDir()
		mustChmod(t, wsDir, 0o111)
		t.Cleanup(func() { _ = os.Chmod(wsDir, 0o755) })

		if _, err := ws.VerifyExists(); err == nil {
			t.Fatalf("ws.VerifyExists() returned nil on unreadable 0111 workspaces dir %s; want fail-closed error", wsDir)
		}
	})

	t.Run("service_add_rejects_case_mismatch_on_case_insensitive_fs", func(t *testing.T) {
		if !isCaseInsensitiveFS(t) {
			return
		}

		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
service "go" "app" {
  src { path = "." }
  runtime { cmd = ["./app"] }
}
`)
		mustWrite(t, filepath.Join(root, "main.go"), "package main\n")
		gitRun(t, root, "init", "-q", "-b", "main")
		gitRun(t, root, "add", "-A")
		gitRun(t, root, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")

		proj := invocation.NewProject(root)
		if err := proj.Workspace(mustWorkspaceName(t, "foo")).Create(); err != nil {
			t.Fatalf("Create(foo): %v", err)
		}

		t.Chdir(root)
		upper := mustWorkspaceName(t, "FOO")
		err := runWorkspaceServiceAdd(t.Context(), discardLogger(), io.Discard, upper, []string{"app"}, home, zlock.NewGlobalKeychain(home))
		if err == nil {
			t.Fatalf("runWorkspaceServiceAdd(--workspace FOO) succeeded when on-disk workspace is %q; want exact-case mismatch error", "foo")
		}
	})
}

func TestWorkspaceAlphaRunning_andWaitUnreachableLock_failClosed(t *testing.T) {
	t.Run("symlinked_alpha_lock", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		stateDir := filepath.Join(root, "workspaces", "foo")
		tmpDir := filepath.Join(root, "tmp")
		mustDir(t, stateDir)
		if err := zfs.EnsurePrivateDir(tmpDir); err != nil {
			t.Fatalf("EnsurePrivateDir: %v", err)
		}

		target := filepath.Join(root, "target.lock")
		mustWrite(t, target, "")
		lockPath := filepath.Join(stateDir, "alpha.lock")
		if err := zfs.Symlink(target, lockPath); err != nil {
			t.Fatalf("Symlink(%s -> %s): %v", lockPath, target, err)
		}

		inv := &invocation.InvocationState{
			Dir:       stateDir,
			Workspace: "foo",
			StateDir:  stateDir,
			FsHash:    "deadbeef00000001",
			TmpDir:    tmpDir,
		}
		kc := zlock.NewGlobalKeychain(home)

		running, err := workspaceAlphaRunning(inv, kc)
		if err == nil {
			t.Errorf("workspaceAlphaRunning = (%v, nil) on symlinked alpha.lock %s; want fail-closed error", running, lockPath)
		}

		lvl := ChainLevel{
			inv:    inv,
			kc:     kc.ForWorkspace(inv.StateDir),
			isLeaf: true,
		}
		if err := waitUnreachableAlphaLock(t.Context(), lvl, inv.SocketPath(), 50*time.Millisecond, discardLogger()); err == nil {
			t.Errorf("waitUnreachableAlphaLock = nil on symlinked alpha.lock %s; want fail-closed error", lockPath)
		}
	})

	t.Run("directory_alpha_lock", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		stateDir := filepath.Join(root, "workspaces", "foo")
		tmpDir := filepath.Join(root, "tmp")
		mustDir(t, stateDir)
		if err := zfs.EnsurePrivateDir(tmpDir); err != nil {
			t.Fatalf("EnsurePrivateDir: %v", err)
		}
		lockDir := filepath.Join(stateDir, "alpha.lock")
		mustDir(t, lockDir)

		inv := &invocation.InvocationState{
			Dir:       stateDir,
			Workspace: "foo",
			StateDir:  stateDir,
			FsHash:    "deadbeef00000002",
			TmpDir:    tmpDir,
		}
		kc := zlock.NewGlobalKeychain(home)

		running, err := workspaceAlphaRunning(inv, kc)
		if err == nil {
			t.Fatalf("workspaceAlphaRunning = (%v, nil) on directory alpha.lock %s; want fail-closed error", running, lockDir)
		}
	})

	t.Run("symlinked_alpha_sock", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		stateDir := filepath.Join(root, "workspaces", "foo")
		mustDir(t, stateDir)

		// Keep socket paths short to stay well under the 104-byte Unix domain limit.
		sockDir, err := os.MkdirTemp("", "zsock-")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		t.Cleanup(func() { _ = zfs.RemoveTree(sockDir) })
		mustChmod(t, sockDir, 0o700)

		realSock := filepath.Join(sockDir, "real.sock")
		ln, err := net.Listen("unix", realSock)
		if err != nil {
			t.Fatalf("net.Listen(unix, %s): %v", realSock, err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				_ = c.Close()
			}
		}()

		tmpDir := filepath.Join(sockDir, "t")
		if err := zfs.EnsurePrivateDir(tmpDir); err != nil {
			t.Fatalf("EnsurePrivateDir(%s): %v", tmpDir, err)
		}
		inv := &invocation.InvocationState{
			Dir:       stateDir,
			Workspace: "foo",
			StateDir:  stateDir,
			FsHash:    "deadbeef00000003",
			TmpDir:    tmpDir,
		}
		if err := zfs.Symlink(realSock, inv.SocketPath()); err != nil {
			t.Fatalf("Symlink(%s -> %s): %v", inv.SocketPath(), realSock, err)
		}

		running, err := workspaceAlphaRunning(inv, zlock.NewGlobalKeychain(home))
		if err == nil {
			t.Fatalf("workspaceAlphaRunning = (%v, nil) on symlinked alpha.sock %s -> %s; want fail-closed error", running, inv.SocketPath(), realSock)
		}
	})
}

func TestPlanWorkspaceChanges_staleJQFileAncestorAndNonRegular(t *testing.T) {
	t.Run("ancestor_replaced_by_regular_file", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feat")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Name:   "cfg",
			Path:   "sub/cfg.json",
			Op:     alphasfile.OpJQ,
			Expr:   ".a = 1",
			Format: zdoc.FormatJSON,
			Owner:  "pkg",
		}), inv)

		subPath := filepath.Join(inv.Dir, "sub")
		if err := zfs.RemoveTree(subPath); err != nil {
			t.Fatalf("RemoveTree(%s): %v", subPath, err)
		}
		mustWrite(t, subPath, "not a directory\n")

		plan, err := PlanWorkspaceChanges(specWith(), inv, nil)
		if err != nil {
			t.Fatalf("PlanWorkspaceChanges returned error %v when stale jq ancestor is a regular file; want ActionUnchanged", err)
		}
		act := findPlannedAction(t, plan, "sub/cfg.json")
		if act.Kind != ActionUnchanged {
			t.Errorf("action kind for sub/cfg.json = %q, want %q", act.Kind, ActionUnchanged)
		}
	})

	t.Run("target_replaced_by_directory", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feat")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Name:   "cfg",
			Path:   "cfg.json",
			Op:     alphasfile.OpJQ,
			Expr:   ".a = 1",
			Format: zdoc.FormatJSON,
			Owner:  "pkg",
		}), inv)

		cfgPath := filepath.Join(inv.Dir, "cfg.json")
		if err := zfs.RemoveIfPresent(cfgPath); err != nil {
			t.Fatalf("RemoveIfPresent(%s): %v", cfgPath, err)
		}
		mustDir(t, cfgPath)

		plan, err := PlanWorkspaceChanges(specWith(), inv, nil)
		if err != nil {
			t.Fatalf("PlanWorkspaceChanges: %v", err)
		}
		act := findPlannedAction(t, plan, "cfg.json")
		if act.Kind != ActionKeepModified {
			t.Errorf("action kind for directory cfg.json = %q, want %q", act.Kind, ActionKeepModified)
		}
	})

	t.Run("target_replaced_by_fifo", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feat")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Name:   "cfg",
			Path:   "cfg.json",
			Op:     alphasfile.OpJQ,
			Expr:   ".a = 1",
			Format: zdoc.FormatJSON,
			Owner:  "pkg",
		}), inv)

		cfgPath := filepath.Join(inv.Dir, "cfg.json")
		if err := zfs.RemoveIfPresent(cfgPath); err != nil {
			t.Fatalf("RemoveIfPresent(%s): %v", cfgPath, err)
		}
		mustMkfifo(t, cfgPath)

		plan, err := PlanWorkspaceChanges(specWith(), inv, nil)
		if err != nil {
			t.Fatalf("PlanWorkspaceChanges: %v", err)
		}
		act := findPlannedAction(t, plan, "cfg.json")
		if act.Kind != ActionKeepModified {
			t.Errorf("action kind for FIFO cfg.json = %q, want %q", act.Kind, ActionKeepModified)
		}
	})
}

func TestRunWorkspaceRm_brokenSymlinkEarlyReturn(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
	wsDir := filepath.Join(root, invocation.WorkspacesDirName)
	mustDir(t, wsDir)
	link := filepath.Join(wsDir, "broken")
	if err := zfs.Symlink(filepath.Join(wsDir, "missing-target"), link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	t.Chdir(root)
	if err := runWorkspaceRm(discardLogger(), []string{"broken"}, false, zlock.NewGlobalKeychain(home)); err != nil {
		t.Fatalf("runWorkspaceRm(broken symlink): %v", err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("broken symlink %s still present after runWorkspaceRm (err=%v)", link, err)
	}
}

func TestRunWorkspaceCreate_collisionDiagnostics(t *testing.T) {
	t.Run("broken_symlink", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		wsDir := filepath.Join(root, invocation.WorkspacesDirName)
		mustDir(t, wsDir)
		link := filepath.Join(wsDir, "feat")
		if err := zfs.Symlink(filepath.Join(wsDir, "missing-target"), link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		t.Chdir(root)
		err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat"}, false, home, zlock.NewGlobalKeychain(home))
		if !errors.Is(err, invocation.ErrWorkspaceExists) {
			t.Fatalf("runWorkspaceCreate(broken symlink) = %v, want ErrWorkspaceExists", err)
		}
		if !strings.Contains(err.Error(), "zordon workspace rm feat") {
			t.Errorf("error = %q, want hint for zordon workspace rm feat", err.Error())
		}
	})

	t.Run("regular_file", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		mustWrite(t, filepath.Join(root, invocation.WorkspacesDirName, "feat"), "user file\n")

		t.Chdir(root)
		err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat"}, false, home, zlock.NewGlobalKeychain(home))
		if !errors.Is(err, invocation.ErrWorkspaceExists) {
			t.Fatalf("runWorkspaceCreate(regular file) = %v, want ErrWorkspaceExists", err)
		}
		if !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("error = %q, want mention of not a directory", err.Error())
		}
	})
}

func TestWaitAlphaGone_preAlphaLockNoSideEffectsAndSymlinkSocketFailsClosed(t *testing.T) {
	t.Run("pre_alpha_lock_does_not_create_lock_file", func(t *testing.T) {
		wsDir := t.TempDir()
		kc := zlock.NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
		sock := filepath.Join(t.TempDir(), "alpha.sock")

		if err := waitAlphaGone(t.Context(), kc, sock, 0, false, 150*time.Millisecond, nil); err != nil {
			t.Fatalf("waitAlphaGone(oldHasLock=false): %v", err)
		}
		lockPath := filepath.Join(wsDir, zlock.AlphaLockName)
		if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("waitAlphaGone(oldHasLock=false) created %s (err=%v)", lockPath, err)
		}
	})

	t.Run("waitSocketGone_fails_closed_on_symlinked_socket", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("", "zsock-")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		t.Cleanup(func() { _ = zfs.RemoveTree(sockDir) })
		mustChmod(t, sockDir, 0o700)

		realSock := filepath.Join(sockDir, "real.sock")
		ln, err := net.Listen("unix", realSock)
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		linkSock := filepath.Join(sockDir, "alpha.sock")
		if err := zfs.Symlink(realSock, linkSock); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		if err := waitSocketGone(t.Context(), linkSock); err == nil {
			t.Fatalf("waitSocketGone(%s) = nil on symlinked socket; want fail-closed error", linkSock)
		}
	})
}

func TestPlanWorkspaceChanges_staleCreateFileAncestor(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feat")
	mustDir(t, inv.Dir)

	apply(t, specWith(&alphasfile.WorkspaceFile{
		Name:  "doc",
		Path:  "sub/doc.txt",
		Op:    alphasfile.OpCreate,
		Body:  "hello\n",
		Owner: "pkg",
	}), inv)

	subPath := filepath.Join(inv.Dir, "sub")
	if err := zfs.RemoveTree(subPath); err != nil {
		t.Fatalf("RemoveTree(%s): %v", subPath, err)
	}
	mustWrite(t, subPath, "not a directory\n")

	plan, err := PlanWorkspaceChanges(specWith(), inv, nil)
	if err != nil {
		t.Fatalf("PlanWorkspaceChanges returned error %v when stale create ancestor is a regular file; want ActionUnchanged", err)
	}
	act := findPlannedAction(t, plan, "sub/doc.txt")
	if act.Kind != ActionUnchanged {
		t.Errorf("action kind for sub/doc.txt = %q, want %q", act.Kind, ActionUnchanged)
	}
}

func mustMkfifo(t *testing.T, path string) {
	t.Helper()
	mustDir(t, filepath.Dir(path))
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("Mkfifo(%s): %v", path, err)
	}
}

func isCaseInsensitiveFS(t *testing.T) bool {
	t.Helper()
	probeRoot := t.TempDir()
	lower := filepath.Join(probeRoot, "caseprobe")
	mustDir(t, lower)
	fiLower, err := zfs.Stat(lower)
	if err != nil {
		t.Fatalf("Stat(%s): %v", lower, err)
	}
	fiUpper, err := zfs.Stat(filepath.Join(probeRoot, "CASEPROBE"))
	return err == nil && zfs.SameFile(fiLower, fiUpper)
}

func findPlannedAction(t *testing.T, plan *WorkspacePlan, relPath string) PlannedAction {
	t.Helper()
	for _, a := range plan.Actions {
		if a.RelPath == relPath {
			return a
		}
	}
	t.Fatalf("no planned action for %q in %+v", relPath, plan.Actions)
	return PlannedAction{}
}
