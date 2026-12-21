package connectmac

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Share only authenticated transfer sessions. A replaced identity or updated
// known_hosts must never silently inherit an earlier connection.
func transferSSHOptions(p Profile) []string {
	opts := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3"}
	socket := transferControlPath(p)
	if socket == "" {
		return append(opts, "-o", "ControlPath=none")
	}
	return append(opts, "-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-o", "ControlPath="+socket)
}

func transferControlPath(p Profile) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, ".connectmac", "mux")
	// Leave room for the temporary suffix OpenSSH adds to UNIX socket names.
	if len(dir)+1+32+17 >= 104 || strings.ContainsAny(dir, " \t\r\n%$\"'") {
		return ""
	}
	key, err := ExpandPath(p.IdentityFile)
	if err != nil {
		return ""
	}
	info, err := os.Stat(key)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	hosts, err := os.ReadFile(filepath.Join(home, ".ssh", "known_hosts"))
	if err != nil {
		return ""
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return ""
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %q %d %d ", p.Name, p.User, p.Host, key, info.Size(), info.ModTime().UnixNano())
	h.Write(hosts)
	return filepath.Join(dir, fmt.Sprintf("%x", h.Sum(nil)[:16]))
}
