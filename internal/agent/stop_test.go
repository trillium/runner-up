//go:build !windows

package agent

// Intent (a bug: jobs stopped on a host place ended on the machine within
// seconds, yet GitHub showed them running for about ten more minutes and then
// failed them for lost communication; Docker, KVM, Apple container and tart
// places tore their runner down at once the same way). A stopped place's
// runner has runnerStopGrace to tell GitHub its job ended: the stop reaches
// run.sh, which waits for its listener, and the container or VM goes only
// after the runner has ended.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/testrun"
	"golang.org/x/crypto/ssh"
)

// stoppableRunSH is a stand-in for GitHub's runner, shaped as it is where a
// stop matters. Its run.sh does what GitHub's run.sh does with a signal.
// Without RUNNER_MANUALLY_TRAP_SIG it has no handler for SIGTERM and runs the
// listener in the foreground, so it ends at once. With it, it runs the
// listener as a job of its own, passes SIGTERM or SIGINT on to it as SIGINT,
// and waits for it. Like GitHub's Runner.Listener, the listener catches
// either signal, then ends its job and tells GitHub before it exits, which
// here takes the seconds the test fills in and leaves the file told-github
// beside run.sh. It writes listener.pid once it has its handler.
const stoppableRunSH = `#!/bin/bash
cd "$(dirname "$0")"
listener='trap "sleep %v; : > told-github; exit 0" INT TERM; echo $$ > listener.pid; echo "Listening for Jobs"; while :; do sleep 0.05; done'
if [ -z "${RUNNER_MANUALLY_TRAP_SIG:-}" ]; then
  bash -c "$listener"
  exit
fi
set -m
trap 'kill -INT -$PID' INT TERM
bash -c "$listener" &
PID=$!
wait $PID
trap - INT TERM
wait $PID
`

// tellGitHub is how long the stand-in listener takes to tell GitHub, well
// within runnerStopGrace.
const tellGitHub = 3 * time.Second

func stoppableRunner() string { return fmt.Sprintf(stoppableRunSH, tellGitHub.Seconds()) }

// stopsLater kills the stand-in listener that wrote dir/listener.pid when the
// test ends, should the test fail before it ends on its own.
func stopsLater(t *testing.T, dir string) {
	t.Cleanup(func() {
		b, _ := os.ReadFile(filepath.Join(dir, "listener.pid"))
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 1 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

// toldGitHub fails the test unless the stand-in runner in dir told GitHub its
// job ended by the time the place was torn down, which is now.
func toldGitHub(t *testing.T, dir string, stopped time.Time) {
	t.Helper()
	if !exists(filepath.Join(dir, "told-github")) {
		t.Fatalf("the place was torn down %s after the stop, before its runner told GitHub its job ended (it needs %s)",
			time.Since(stopped).Round(100*time.Millisecond), tellGitHub)
	}
}

// fakeDocker runs a container as the processes under its first process here.
// run starts the first process with the -e variables, with the image's
// /home/runner at $DOCKER_DIR/home, and ends with it, killing its process
// group as a container's end kills what is left in it. stop sends the first
// process SIGTERM and kills them all once -t seconds pass; rm -f kills them
// all at once.
const fakeDocker = `#!/bin/bash
d=$DOCKER_DIR
printf '%s\n' "$*" >> "$d/calls"
all() {
  ps -A -o pid=,ppid= | awk -v r="$(cat "$d/first.pid")" '{p[$1] = $2} END {for (c in p) {x = c; while (x != r && (x in p) && x > 1) x = p[x]; if (x == r) print c}}'
}
case $1 in
run)
  shift; vars=()
  while [ "${1#-}" != "$1" ]; do
    case $1 in -e) vars+=("$2"); shift;; --entrypoint) entry=$2; shift;; --rm|-i) ;; *) shift;; esac
    shift
  done
  shift
  args=(); for a; do [ "$a" = /home/runner/run.sh ] && a=$d/home/run.sh; args+=("$a"); done
  # Without job control bash starts a background job ignoring SIGINT, which
  # a container's first process does not.
  set -m
  env "${vars[@]}" "$entry" "${args[@]}" <&0 &
  echo $! > "$d/first.pid"
  wait $!
  code=$?
  kill -KILL -$(cat "$d/first.pid") 2>/dev/null
  exit $code;;
stop)
  p=$(cat "$d/first.pid"); kill -TERM "$p"
  for ((i = 0; i < $3 * 20; i++)); do kill -0 "$p" 2>/dev/null || exit 0; sleep 0.05; done
  kill -KILL $(all);;
rm) kill -KILL $(all) 2>/dev/null;;
esac
`

// The place's image is its own, which need not set RUNNER_MANUALLY_TRAP_SIG
// as GitHub's runner image does.
func TestStoppedDockerRunnerHasTimeToTellGitHubItsJobEnded(t *testing.T) {
	dir := t.TempDir()
	bin, home := filepath.Join(dir, "bin"), filepath.Join(dir, "home")
	os.MkdirAll(bin, 0o700)
	os.MkdirAll(home, 0o700)
	os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o755)
	os.WriteFile(filepath.Join(home, "run.sh"), []byte(stoppableRunner()), 0o755)
	t.Setenv("DOCKER_DIR", dir)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	stopsLater(t, home)
	a := &AgentRun{Provider: config.ProviderDocker, Place: "linux-1", Cores: 4, MemoryMB: 8192,
		Image: "ghcr.io/example/ci-runner:2026-12", StateDir: filepath.Join(dir, "state"), Self: "/usr/local/bin/runner-up"}
	os.MkdirAll(a.Dir(), 0o700)

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	var out strings.Builder
	go func() { ended <- dockerProvider{}.run(ctx, a, registration, &out) }()
	waitFor(t, filepath.Join(home, "listener.pid"))

	stop()
	stopped := time.Now()
	if err := testrun.Receive(t, ended, "the stopped place to end"); err != nil {
		t.Fatal(err)
	}
	toldGitHub(t, home, stopped)
}

// sshdStandIn serves SSH on a loopback port as OpenSSH's sshd does where a
// stop matters: it runs a session's command with bash in home, in a session
// of its own, and sends a "signal" request on to that session's process group
// (session_signal_req in OpenSSH's session.c). It returns a client signed in.
func sshdStandIn(t *testing.T, home string) *ssh.Client {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			if nc.ChannelType() != "session" {
				nc.Reject(ssh.UnknownChannelType, "sessions only")
				continue
			}
			ch, creqs, err := nc.Accept()
			if err == nil {
				go serveSession(t, ch, creqs, home)
			}
		}
	}()
	client, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{User: "runner", HostKeyCallback: ssh.InsecureIgnoreHostKey()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func serveSession(t *testing.T, ch ssh.Channel, reqs <-chan *ssh.Request, home string) {
	var cmd *exec.Cmd
	for req := range reqs {
		switch req.Type {
		case "exec":
			var p struct{ Command string }
			ssh.Unmarshal(req.Payload, &p)
			cmd = testrun.Command(t, "bash", "-c", p.Command)
			cmd.Dir = home
			cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			go func(cmd *exec.Cmd) {
				err := cmd.Wait()
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(max(ExitCode(err), 0))}))
				ch.Close()
			}(cmd)
		case "signal":
			var p struct{ Signal string }
			ssh.Unmarshal(req.Payload, &p)
			if cmd != nil && p.Signal == string(ssh.SIGTERM) {
				syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			}
			req.Reply(cmd != nil, nil)
		default:
			req.Reply(false, nil)
		}
	}
}

// The KVM place's own start script runs over SSH, as in its virtual machine;
// waitOrStopSession returning is when the place kills the virtual machine.
func TestStoppedKVMRunnerHasTimeToTellGitHubItsJobEnded(t *testing.T) {
	home := t.TempDir()
	runner := filepath.Join(home, "actions-runner")
	os.MkdirAll(runner, 0o700)
	os.WriteFile(filepath.Join(runner, "run.sh"), []byte(stoppableRunner()), 0o755)
	stopsLater(t, runner)
	a := &AgentRun{Provider: config.ProviderKVM, Place: "linux-kvm-1", Cores: 4, MemoryMB: 8192, AllowForks: true,
		StateDir: t.TempDir(), Self: "/usr/local/bin/runner-up"}

	session, err := sshdStandIn(t, home).NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	session.Stdin = strings.NewReader(registration + "\n")
	if err := session.Start(kvmScript(kvmProvider{}.launch(a))); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- session.Wait() }()
	waitFor(t, filepath.Join(runner, "listener.pid"))

	ctx, stop := context.WithCancel(context.Background())
	stop()
	stopped := time.Now()
	returned := make(chan error, 1)
	go func() { returned <- waitOrStopSession(ctx, session, done, make(chan struct{})) }()
	if err := testrun.Receive(t, returned, "the stopped place to end"); err != nil {
		t.Fatal(err)
	}
	toldGitHub(t, runner, stopped)
}
