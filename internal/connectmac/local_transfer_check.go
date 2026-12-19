package connectmac

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

func (a App) localAgentTransferCheckHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeWebError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			localAgentRequest
			Direction string `json:"direction"`
		}
		if err := decodeWebJSON(r, &req); err != nil {
			writeWebError(w, http.StatusBadRequest, err.Error())
			return
		}
		requestID, err := validatedLocalAgentRequestID(r, req.RequestID)
		if err != nil {
			writeWebError(w, http.StatusBadRequest, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		step, err := a.checkLocalTransfer(ctx, req.localAgentRequest, req.Direction)
		if err != nil {
			a.writeRuntimeLog(LogEntry{Level: "warn", Action: "transfer.local.preflight_failed", Source: "web-local",
				Profile: req.Profile, Direction: req.Direction, TransferID: req.TransferID, RequestID: requestID,
				Phase: step, Message: sanitizedLocalTransferError(err.Error())})
			writeWebJSON(w, webAPIResponse{OK: false, Code: 1, Error: err.Error(), Data: map[string]interface{}{"step": step}})
			return
		}
		writeWebJSON(w, webAPIResponse{OK: true})
	}
}

func (a App) checkLocalTransfer(ctx context.Context, req localAgentRequest, direction string) (string, error) {
	if direction != "push" && direction != "pull" {
		return "preflight", errors.New("无效的传输方向")
	}
	profile, err := parseLocalAgentProfile(req)
	if err != nil {
		return "preflight", err
	}
	if errs := a.Validator.ValidateAccess(profile); len(errs) > 0 {
		return "preflight", errors.New(strings.Join(validationMessages(errs), "\n"))
	}
	if a.Validator.CheckRsync != nil {
		if err := a.Validator.CheckRsync(); err != nil {
			return "preflight", err
		}
	}
	if err := checkLocalTransferPath(req.LocalPath, direction); err != nil {
		return "local_path", err
	}
	remote := strings.TrimSpace(req.RemotePath)
	if remote == "" {
		remote = "~/Downloads/"
	}
	test := `[ -r "$p" ] && { [ ! -d "$p" ] || [ -x "$p" ]; }`
	if direction == "push" {
		remote = NormalizeRemotePath(remote)
		test = `if [ ! -e "$p" ] && [ ! -L "$p" ]; then p=$(dirname "$p"); fi; [ -d "$p" ] && [ -w "$p" ] && [ -x "$p" ]`
	}
	command := "command -v rsync >/dev/null 2>&1 || exit 40; p=" + transferRemotePathExpression(remote) +
		`; case "$p" in /*) ;; *) p=./"$p";; esac; { ` + test + "; } || exit 41"
	args, err := ExecSSHArgs(profile, []string{command})
	if err != nil {
		return "ssh", err
	}
	target := args[len(args)-2]
	args = append([]string{"-n", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8"}, args[:len(args)-2]...)
	args = append(args, "--", target, command)
	if err := a.Runner.RunForeground(ctx, args); err != nil {
		var exit interface{ ExitCode() int }
		if errors.As(err, &exit) {
			switch exit.ExitCode() {
			case 40:
				return "remote_path", errors.New("远端未找到 rsync")
			case 41:
				return "remote_path", errors.New("远端源路径不可读，或目标目录不可写")
			}
		}
		return "ssh", fmt.Errorf("SSH 只读检查失败: %w", err)
	}
	return "", nil
}

func checkLocalTransferPath(raw, direction string) error {
	path := strings.TrimSpace(raw)
	if direction == "pull" && path == "" {
		path = "."
	}
	path, err := ExpandPath(path)
	if err != nil {
		return err
	}
	if direction == "push" {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("读取本机源路径: %w", err)
		}
		mode := uint32(4)
		if info.IsDir() {
			mode |= 1
		}
		if err := syscall.Access(path, mode); err != nil {
			return fmt.Errorf("读取本机源路径: %w", err)
		}
		return nil
	}
	for {
		info, err := os.Stat(path)
		if err == nil {
			if !info.IsDir() {
				return errors.New("本机下载目标必须是目录")
			}
			if err := syscall.Access(path, 3); err != nil {
				return fmt.Errorf("本机下载目录不可写: %w", err)
			}
			return nil
		}
		parent := filepath.Dir(path)
		if !os.IsNotExist(err) || parent == path {
			return fmt.Errorf("检查本机下载目录: %w", err)
		}
		path = parent
	}
}

var transferRemoteHome = regexp.MustCompile(`^~[a-zA-Z0-9_.-]*$`)

func transferRemotePathExpression(path string) string {
	home, rest, slash := strings.Cut(path, "/")
	if transferRemoteHome.MatchString(home) {
		if slash {
			return home + "/" + shellQuote(rest)
		}
		return home
	}
	return shellQuote(path)
}
