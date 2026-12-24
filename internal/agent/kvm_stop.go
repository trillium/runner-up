package agent

import (
	"context"
	"errors"
	"time"

	"golang.org/x/crypto/ssh"
)

// errVMStopped is a KVM place's virtual machine stopping while its runner ran.
var errVMStopped = errors.New("the virtual machine stopped while the runner ran")

// waitOrStopSession waits for the runner a KVM place started in session s,
// whose end done reports, or for the virtual machine to stop. When ctx is done
// first, it sends the session SIGTERM, which sshd passes to the session's
// process group, run.sh's (trapStopVar), and returns once the runner has
// ended or runnerStopGrace has passed. The caller kills the virtual machine
// after it returns.
func waitOrStopSession(ctx context.Context, s *ssh.Session, done <-chan error, vmDone <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-vmDone:
		return errVMStopped
	case <-ctx.Done():
	}
	s.Signal(ssh.SIGTERM)
	select {
	case <-done:
	case <-vmDone:
	case <-time.After(runnerStopGrace):
	}
	return nil
}
