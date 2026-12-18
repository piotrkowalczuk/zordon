package tools

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureNodeCorepack_nonExecutableAndDirNotSkipped(t *testing.T) {
	const (
		nodeVer     = "22.14.0"
		corepackDir = "corepack-~0.34.0"
	)

	t.Run("directories at corepack and pnpm paths", func(t *testing.T) {
		dir := t.TempDir()
		dataDir := filepath.Join(dir, "toolchain")
		sentinel := filepath.Join(dir, "installed.txt")
		bin := writeFakeCorepackMise(t, dir, sentinel)

		refreshRoot := filepath.Join(dataDir, "node-corepack", nodeVer, corepackDir)
		corepackBin := filepath.Join(refreshRoot, "bin", "corepack")
		pnpmShim := filepath.Join(refreshRoot, "shims", "pnpm")
		if err := os.MkdirAll(corepackBin, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(pnpmShim, 0o750); err != nil {
			t.Fatal(err)
		}

		env := map[string]string{}
		if err := EnsureNodeCorepack(bin, dataDir, nodeVer, env, io.Discard); err != nil {
			t.Fatalf("EnsureNodeCorepack: %v", err)
		}
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("EnsureNodeCorepack skipped installation when corepackBin and pnpmShim are directories (sentinel missing: %v)", err)
		}
	})

	t.Run("non-executable regular files at corepack and pnpm paths", func(t *testing.T) {
		dir := t.TempDir()
		dataDir := filepath.Join(dir, "toolchain")
		sentinel := filepath.Join(dir, "installed.txt")
		bin := writeFakeCorepackMise(t, dir, sentinel)

		refreshRoot := filepath.Join(dataDir, "node-corepack", nodeVer, corepackDir)
		corepackBin := filepath.Join(refreshRoot, "bin", "corepack")
		pnpmShim := filepath.Join(refreshRoot, "shims", "pnpm")
		if err := os.MkdirAll(filepath.Dir(corepackBin), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(pnpmShim), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(corepackBin, []byte("not executable\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pnpmShim, []byte("not executable\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		env := map[string]string{}
		if err := EnsureNodeCorepack(bin, dataDir, nodeVer, env, io.Discard); err != nil {
			t.Fatalf("EnsureNodeCorepack: %v", err)
		}
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("EnsureNodeCorepack skipped installation when corepackBin and pnpmShim are 0644 non-executable files (sentinel missing: %v)", err)
		}
	})

	t.Run("unreadable parent dir EACCES", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("cannot verify EACCES behavior as root (ZORDON_REQUIRE_NONROOT=1)")
			}
			return
		}

		dir := t.TempDir()
		dataDir := filepath.Join(dir, "toolchain")
		sentinel := filepath.Join(dir, "installed.txt")
		bin := writeFakeCorepackMise(t, dir, sentinel)

		refreshRoot := filepath.Join(dataDir, "node-corepack", nodeVer, corepackDir)
		corepackBinDir := filepath.Join(refreshRoot, "bin")
		pnpmShim := filepath.Join(refreshRoot, "shims", "pnpm")
		if err := os.MkdirAll(corepackBinDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(pnpmShim), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pnpmShim, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(corepackBinDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(corepackBinDir, 0o700) })

		env := map[string]string{}
		err := EnsureNodeCorepack(bin, dataDir, nodeVer, env, io.Discard)
		_, sentinelErr := os.Stat(sentinel)
		if err == nil && sentinelErr != nil {
			t.Fatalf("EnsureNodeCorepack silently returned nil and skipped installation on EACCES parent dir %s", corepackBinDir)
		}
	})
}

func TestMise_regularFileAndUnreadableInstallPath(t *testing.T) {
	t.Run("regular file at install path", func(t *testing.T) {
		home := realTempDir(t)
		proj := filepath.Join(home, "work", "proj")
		localToolchain := filepath.Join(proj, ".zordon", "toolchain")
		installParent := filepath.Join(localToolchain, "installs", "node")
		if err := os.MkdirAll(installParent, 0o750); err != nil {
			t.Fatal(err)
		}
		installFile := filepath.Join(installParent, "22.14.0")
		if err := os.WriteFile(installFile, []byte("not an install dir\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if IsInstalled(localToolchain, "node", "22.14.0") {
			t.Errorf("IsInstalled(%s, node, 22.14.0) = true for regular file; want false", localToolchain)
		}
		defaultDD := filepath.Join(home, ".zordon", "toolchain")
		if got := ResolveDataDir(proj, defaultDD, "node", "22.14.0"); got != defaultDD {
			t.Errorf("ResolveDataDir = %q; want defaultDataDir %q when install path is a regular file", got, defaultDD)
		}
	})

	t.Run("unreadable install parent dir EACCES", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("cannot verify EACCES behavior as root (ZORDON_REQUIRE_NONROOT=1)")
			}
			return
		}

		home := realTempDir(t)
		proj := filepath.Join(home, "work", "proj")
		localToolchain := filepath.Join(proj, ".zordon", "toolchain")
		installParent := filepath.Join(localToolchain, "installs", "node")
		if err := os.MkdirAll(installParent, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(installParent, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(installParent, 0o700) })

		if IsInstalled(localToolchain, "node", "22.14.0") {
			t.Errorf("IsInstalled(%s, node, 22.14.0) = true on EACCES parent dir; want false", localToolchain)
		}
		defaultDD := filepath.Join(home, ".zordon", "toolchain")
		if got := ResolveDataDir(proj, defaultDD, "node", "22.14.0"); got != defaultDD {
			t.Errorf("ResolveDataDir = %q; want defaultDataDir %q on EACCES parent dir", got, defaultDD)
		}
	})
}

func writeFakeCorepackMise(t *testing.T, dir, sentinel string) string {
	t.Helper()
	bin := filepath.Join(dir, "mise")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *' node --version') echo 'v22.14.0'; exit 0;;\n" +
		"  *' npm install '*|*' enable '*) echo \"$*\" >> '" + sentinel + "'; exit 0;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}
