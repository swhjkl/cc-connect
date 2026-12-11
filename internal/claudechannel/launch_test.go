package claudechannel

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestListenReplacesStaleSocketButNotLiveOne(t *testing.T) {
	socket := shortSocket(t)
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false) // simulate a crashed broker
	_ = stale.Close()

	broker, err := Listen(socket, nil, "owner")
	if err != nil {
		t.Fatalf("Listen over stale socket: %v", err)
	}
	defer broker.Close()

	if second, err := Listen(socket, nil, "owner"); err == nil {
		second.Close()
		t.Fatal("Listen replaced a live socket")
	}
}

func TestLaunchReplacesLauncherProcess(t *testing.T) {
	if os.Getenv("CC_CLAUDE_LAUNCH_HELPER") == "1" {
		err := Launch(os.Getenv("CC_CLAUDE_SOCKET"), "", nil)
		t.Fatalf("Launch returned: %v", err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("launch requires POSIX exec")
	}
	bin := t.TempDir()
	pidFile := filepath.Join(bin, "pid")
	script := "#!/bin/sh\necho $$ \"$" + SessionEnv + "\" \"$2\" \"${CLAUDE_CODE_DISABLE_AGENT_VIEW:-unset}\" > \"$CC_CLAUDE_PID_FILE\"\nexit 7\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestLaunchReplacesLauncherProcess$")
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CLAUDE_CODE_DISABLE_AGENT_VIEW=") {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env,
		"CC_CLAUDE_LAUNCH_HELPER=1",
		SessionEnv+"=inherited-from-an-outer-session",
		"CC_CLAUDE_SOCKET="+shortSocket(t),
		"CC_CLAUDE_PID_FILE="+pidFile,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("launcher exit = %v, want Claude's status 7", err)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(data))
	if len(fields) != 4 {
		t.Fatalf("Claude saw %q, want its pid, the session environment, --session-id value and agent view switch", data)
	}
	if pid, _ := strconv.Atoi(fields[0]); pid != cmd.Process.Pid {
		t.Fatalf("Claude ran as pid %d, want launcher pid %d", pid, cmd.Process.Pid)
	}
	if !validID(fields[1]) || fields[1] != fields[2] {
		t.Fatalf("session sees ID %q, but Claude was started as %q", fields[1], fields[2])
	}
	// Disabling the agent view leaks into every tool the session runs and
	// breaks `claude agents`, which peers use to find this session.
	if fields[3] != "unset" {
		t.Fatalf("agent view switch = %q, want it left unset", fields[3])
	}
}
