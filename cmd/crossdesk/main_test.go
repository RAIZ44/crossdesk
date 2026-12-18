package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/RAIZ44/crossdesk/internal/netlink"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

func tempConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(base, "Crossdesk")
}

func TestSideFile(t *testing.T) {
	path := filepath.Join(tempConfig(t), "side")
	check := func(flag string, given bool, want proto.Side) {
		t.Helper()
		if got, err := peerPosition(flag, given); err != nil || got != want {
			t.Fatalf("peerPosition(%q, %v) = %v, %v, want %v", flag, given, got, err, want)
		}
	}
	check("", false, proto.SideNone)
	for _, side := range []proto.Side{proto.SideLeft, proto.SideRight, proto.SideTop, proto.SideBottom} {
		if err := writeSideFile(side.String()); err != nil {
			t.Fatal(err)
		}
		check("", false, side)
		check("left", true, proto.SideLeft)
		check("none", true, proto.SideNone)
		check("", true, proto.SideNone)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("side permissions = %o", info.Mode().Perm())
	}
	for _, invalid := range []string{"", "middle"} {
		if err := writeSideFile(invalid); err == nil {
			t.Errorf("accepted side %q", invalid)
		}
		check("", false, proto.SideBottom)
	}
	if err := os.WriteFile(path, []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := peerPosition("", false); err == nil {
		t.Error("ignored invalid saved side")
	}
	check("right", true, proto.SideRight)
	for range 2 {
		if err := writeSideFile("none"); err != nil {
			t.Fatal(err)
		}
		check("", false, proto.SideNone)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("side still exists: %v", err)
		}
	}
}

func TestPairComputers(t *testing.T) {
	tempConfig(t)
	var out strings.Builder
	if err := pairComputers(strings.NewReader("\n"), &out); err != nil {
		t.Fatal(err)
	}
	key := readKeyFile()
	if normal, ok := netlink.ParsePairingKey(key); !ok || normal != key || !strings.Contains(out.String(), key) {
		t.Fatal("first computer did not display and save the same generated key")
	}

	dir := tempConfig(t)
	typed := strings.ReplaceAll(strings.ToLower(key), "-", " - ")
	out.Reset()
	if err := pairComputers(strings.NewReader("no\r\nshort\r\n"+typed+"\r\n"), &out); err != nil {
		t.Fatal(err)
	}
	if readKeyFile() != key {
		t.Fatal("second computer did not normalize the typed key")
	}
	data, err := os.ReadFile(filepath.Join(dir, "key"))
	if err != nil || string(data) != key+"\n" {
		t.Fatalf("incorrect saved key file: %v", err)
	}
	if err := pairComputers(strings.NewReader("n\ninvalid\n"), &out); err == nil || readKeyFile() != key {
		t.Fatal("incomplete pairing must fail without replacing the key")
	}
}
