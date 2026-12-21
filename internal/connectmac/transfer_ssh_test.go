package connectmac

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTransferSSHReuse(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "cm-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	hosts := filepath.Join(home, ".ssh", "known_hosts")
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(hosts, "fixture")
	p := validProfile(filepath.Join(home, ".ssh", "key.pem"))
	write(p.IdentityFile, "fixture")
	socket := transferControlPath(p)
	if socket == "" {
		t.Fatal("no control path")
	}
	opts := transferSSHOptions(p)
	for _, want := range []string{"ControlMaster=auto", "ControlPersist=60", "ControlPath=" + socket, "BatchMode=yes", "ConnectTimeout=8"} {
		if !slices.Contains(opts, want) {
			t.Fatal(want)
		}
	}
	args, err := RsyncPushArgsWithOptions(p, "app.ipa", "~/", SyncFilters{}, RsyncOptions{TransferSSH: opts, NoCompress: true})
	if err != nil || !strings.Contains(strings.Join(args, " "), "ControlPath="+socket) || args[0] != "-avP" {
		t.Fatalf("%v %v", args, err)
	}
	other := p
	other.User += "2"
	if transferControlPath(other) == socket {
		t.Fatal("cross-user socket")
	}
	write(hosts, "rotated")
	if transferControlPath(p) == socket {
		t.Fatal("reused after host key rotation")
	}
	if err := os.Chmod(filepath.Dir(socket), 0755); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(transferSSHOptions(p), "ControlPath=none") {
		t.Fatal("unsafe directory")
	}
}

func TestTransferCompression(t *testing.T) {
	for _, path := range []string{"App.IPA", "~/a.zip", "movie.MP4", "data.tar.gz"} {
		if !compressedTransferFile(path) {
			t.Fatal(path)
		}
	}
	for _, path := range []string{"src/", "project.zip/", "main.swift", "info.json"} {
		if compressedTransferFile(path) {
			t.Fatal(path)
		}
	}
	for _, progress := range []bool{true, false} {
		for _, skip := range []bool{true, false} {
			args := rsyncBaseArgs(RsyncOptions{Progress2: progress, NoCompress: skip})
			if strings.Contains(args[0], "z") == skip || (progress && !slices.Contains(args, "--partial")) || (!progress && !strings.Contains(args[0], "P")) {
				t.Fatal(args)
			}
		}
	}
}
