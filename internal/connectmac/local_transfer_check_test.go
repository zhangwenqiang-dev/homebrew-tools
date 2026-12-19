package connectmac

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLocalTransferCheckDoesNotTransferOrCreateDirectories(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	app := testApp(&out, &errOut, dir)
	runner := app.Runner.(*fakeRunner)
	p := validProfile(writeSSHKey(t, 0o600))
	p.Name = "preflight-fixture"
	target := filepath.Join(dir, "missing", "destination")
	req := localAgentRequest{Profile: p.Name, ProfileYAML: FormatProfileFile(p), LocalPath: target, RemotePath: "~/test's folder"}
	if step, err := app.checkLocalTransfer(context.Background(), req, "pull"); err != nil {
		t.Fatalf("step %q: %v", step, err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("preflight touched destination: %v", err)
	}
	if len(runner.rsync) != 0 || !slices.Contains(runner.foreground, "StrictHostKeyChecking=yes") ||
		!strings.Contains(runner.foreground[len(runner.foreground)-1], "p=~/'test'\\''s folder'") {
		t.Fatalf("unexpected simulated SSH arguments: %v", runner.foreground)
	}
	runner.foreground = nil
	if step, err := app.checkLocalTransfer(context.Background(), req, "push"); step != "local_path" || err == nil || runner.foreground != nil {
		t.Fatalf("missing source reached SSH: %q %v %v", step, err, runner.foreground)
	}
	req.LocalPath = dir
	runner.foregroundErr = errors.New("mock ssh failure")
	if step, err := app.checkLocalTransfer(context.Background(), req, "push"); step != "ssh" || err == nil {
		t.Fatalf("SSH failure was not reported: %q %v", step, err)
	}
}
