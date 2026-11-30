package cliproxy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCreateAuthDirCreatesNestedDirectories(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", "nested", "auths")
	if errCreate := createAuthDir(dir); errCreate != nil {
		t.Fatalf("create nested auth directory: %v", errCreate)
	}
	if info, errStat := os.Stat(dir); errStat != nil || !info.IsDir() {
		t.Fatalf("auth directory missing after create: %v", errStat)
	}
}

func TestCreateAuthDirSyncsDirectoriesItAddedEntriesTo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory fsync is unavailable on Windows")
	}
	stable := filepath.Join(t.TempDir(), "stable")
	if errMkdir := os.Mkdir(stable, 0o300); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	t.Cleanup(func() {
		if errChmod := os.Chmod(stable, 0o700); errChmod != nil {
			t.Error(errChmod)
		}
	})
	if handle, errOpen := os.Open(stable); errOpen == nil {
		if errClose := handle.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		t.Skip("test requires directory read permissions to be enforced")
	}
	if errCreate := createAuthDir(filepath.Join(stable, "new", "auths")); errCreate == nil {
		t.Fatal("created an auth directory without syncing the directory that gained its entry")
	}
	if _, errStat := os.Stat(filepath.Join(stable, "new")); !os.IsNotExist(errStat) {
		t.Fatalf("failed create left unsynced directories behind: %v", errStat)
	}
}

func TestCreateAuthDirRejectsEmptyPath(t *testing.T) {
	if errCreate := createAuthDir(""); errCreate == nil {
		t.Fatal("created an empty auth directory path")
	}
}

func TestCreateAuthDirRemovesPartialChain(t *testing.T) {
	stable := t.TempDir()
	tooLong := strings.Repeat("a", 300)
	if errCreate := createAuthDir(filepath.Join(stable, "new", tooLong)); errCreate == nil {
		t.Fatal("created an auth directory with an overlong name")
	}
	if _, errStat := os.Stat(filepath.Join(stable, "new")); !os.IsNotExist(errStat) {
		t.Fatalf("failed create left a partial chain behind: %v", errStat)
	}
}

func TestCreateAuthDirKeepsConfiguredSpelling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges on Windows")
	}
	root := t.TempDir()
	if errMkdir := os.MkdirAll(filepath.Join(root, "real", "child"), 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	if errLink := os.Symlink(filepath.Join(root, "real", "child"), filepath.Join(root, "link")); errLink != nil {
		t.Fatal(errLink)
	}
	// "link/.." is root/real through the symlink, not root.
	if errCreate := createAuthDir(filepath.Join(root, "link") + "/../new/auths"); errCreate != nil {
		t.Fatalf("create auth directory through link/..: %v", errCreate)
	}
	if info, errStat := os.Stat(filepath.Join(root, "real", "new", "auths")); errStat != nil || !info.IsDir() {
		t.Fatalf("auth directory not created under the symlink's parent: %v", errStat)
	}
}

func TestCreateAuthDirRejectsDanglingSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges on Windows")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "auths")
	if errLink := os.Symlink(filepath.Join(root, "missing"), dir); errLink != nil {
		t.Fatal(errLink)
	}
	if errCreate := createAuthDir(dir); errCreate == nil {
		t.Fatal("accepted a dangling symlink as the auth directory")
	}
	if _, errLstat := os.Lstat(dir); errLstat != nil {
		t.Fatalf("failed create removed the symlink: %v", errLstat)
	}
}

func TestAuthDirParent(t *testing.T) {
	for path, want := range map[string]string{
		"auths":       ".",
		"a/auths":     "a",
		"a//auths/":   "a",
		"/auths":      "/",
		"link/../new": "link/..",
		"/":           "/",
		"":            ".",
	} {
		if got := authDirParent(path); got != want {
			t.Errorf("authDirParent(%q) = %q, want %q", path, got, want)
		}
	}
}
