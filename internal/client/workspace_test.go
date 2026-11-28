package client

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWorkspaceIsStablePerDirectoryAndMachine(t *testing.T) {
	t.Setenv("EVE_CONFIG_DIR", t.TempDir())
	t.Setenv("EVE_WORKSPACE", "")
	base := t.TempDir()
	one, two := filepath.Join(base, "one"), filepath.Join(base, "two")
	_ = os.Mkdir(one, 0o755)
	_ = os.Mkdir(two, 0o755)
	link := filepath.Join(base, "link")
	if err := os.Symlink(one, link); err != nil {
		link = "" // Windows without the symlink privilege
	}

	a, label, err := Workspace(one)
	if err != nil || a == "" || label != "one" {
		t.Fatal(a, label, err)
	}
	if again, _, _ := Workspace(one); again != a {
		t.Fatal("the same directory must give the same id")
	}
	if viaLink, _, _ := Workspace(link); link != "" && viaLink != a {
		t.Fatal("a symlink to the directory is the same checkout")
	}
	if b, _, _ := Workspace(two); b == a {
		t.Fatal("another directory is another checkout")
	}
	if fi, err := os.Stat(MachineIDPath()); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatal("machine id:", fi, err)
	}

	t.Setenv("EVE_CONFIG_DIR", t.TempDir()) // another machine
	if other, _, _ := Workspace(one); other == a {
		t.Fatal("the same path on another machine is another checkout")
	}
	t.Setenv("EVE_WORKSPACE", "shared")
	if w, label, _ := Workspace(one); w != "shared" || label != "one" {
		t.Fatal(w, label)
	}
}
