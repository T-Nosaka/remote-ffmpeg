package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// The job starter script is embedded so the orchestrator can refresh it on
// the worker regardless of the golden image vintage.
//
//go:embed ffmpeg-job-start.sh
var jobStartScript []byte

type sshRunner struct {
	cfg    *Config
	addr   string
	signer ssh.Signer
}

func newSSHRunner(cfg *Config, ip string) (*sshRunner, error) {
	keyBytes, err := os.ReadFile(cfg.SSHKeyPath)
	if err != nil {
		return nil, fmt.Errorf("read ssh key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("parse ssh key (passphrase-protected keys are not supported): %w", err)
	}
	return &sshRunner{
		cfg:    cfg,
		addr:   net.JoinHostPort(ip, strconv.Itoa(cfg.SSHPort)),
		signer: signer,
	}, nil
}

func (s *sshRunner) dial() (*ssh.Client, error) {
	config := &ssh.ClientConfig{
		User:            s.cfg.SSHUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(s.signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // ephemeral instance on a private VPN network; host key changes every launch
		Timeout:         10 * time.Second,
	}
	return ssh.Dial("tcp", s.addr, config)
}

// waitReady polls SSH until the instance accepts a session or the deadline passes.
func (s *sshRunner) waitReady(ctx context.Context) error {
	deadline := time.Now().Add(time.Duration(s.cfg.SSHTimeoutSec) * time.Second)
	for {
		client, err := s.dial()
		if err == nil {
			client.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("ssh not ready within %ds: %w", s.cfg.SSHTimeoutSec, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// runCommand runs one command and returns its stdout.
func (s *sshRunner) runCommand(client *ssh.Client, cmd string) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	out, err := session.Output(cmd)
	return string(out), err
}

// watchJob tails /work/progress.log for progress and polls /work/exitcode for
// completion. SSH drops are retried; preemption is detected by the caller via
// the stateCheck callback (returns true when the instance is gone).
// Returns the remote exit code.
func (s *sshRunner) watchJob(ctx context.Context, em *progressEmitter, stateCheck func() bool, durationSec float64) (int, error) {
	deadline := time.Now().Add(encodeDeadline(s.cfg, durationSec))
	for {
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("encode deadline exceeded")
		}
		code, done, err := s.watchOnce(ctx, em, stateCheck, deadline)
		if done {
			return code, nil
		}
		if err != nil {
			logf("ssh watch interrupted: %v (reconnecting)", err)
		}
		if stateCheck() {
			return 0, fmt.Errorf("instance terminated before job completion (preempted?)")
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func (s *sshRunner) watchOnce(ctx context.Context, em *progressEmitter, stateCheck func() bool, deadline time.Time) (int, bool, error) {
	client, err := s.dial()
	if err != nil {
		return 0, false, err
	}
	defer client.Close()

	// Tail progress in the background.
	session, err := client.NewSession()
	if err != nil {
		return 0, false, err
	}
	defer session.Close()
	stdout, err := session.StdoutPipe()
	if err != nil {
		return 0, false, err
	}
	if err := session.Start("tail -n +1 -F /work/progress.log 2>/dev/null"); err != nil {
		return 0, false, err
	}
	go scanProgress(stdout, em)

	// The job unit can fail at boot before IMDS is reachable; if it is not
	// running and no exitcode exists yet, restart it now that SSH (and thus
	// the network) is up.
	restarted := false
	ensureJob := func() error {
		out, err := s.runCommand(client, "cat /work/exitcode 2>/dev/null || echo RUNNING; systemctl is-active ffmpeg-job.service || true")
		if err != nil {
			return err
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) >= 2 && strings.TrimSpace(lines[0]) == "RUNNING" && strings.TrimSpace(lines[1]) != "active" {
			logf("job service not active (state=%s); refreshing starter script and restarting", strings.TrimSpace(lines[1]))
			b64 := base64.StdEncoding.EncodeToString(jobStartScript)
			install := fmt.Sprintf("echo %s | base64 -d | sudo tee /usr/local/bin/ffmpeg-job-start.sh >/dev/null && sudo chmod 755 /usr/local/bin/ffmpeg-job-start.sh && sudo systemctl restart --no-block ffmpeg-job.service", b64)
			if _, err := s.runCommand(client, install); err != nil {
				return err
			}
			restarted = true
		}
		return nil
	}
	if err := ensureJob(); err != nil {
		return 0, false, err
	}

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	stateTicker := time.NewTicker(30 * time.Second)
	defer stateTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0, false, ctx.Err()
		case <-ticker.C:
			if time.Now().After(deadline) {
				return 0, false, fmt.Errorf("encode deadline exceeded")
			}
			out, err := s.runCommand(client, "cat /work/exitcode 2>/dev/null || echo RUNNING; systemctl is-active ffmpeg-job.service || true")
			if err != nil {
				return 0, false, err
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			codeStr := strings.TrimSpace(lines[0])
			svcState := ""
			if len(lines) >= 2 {
				svcState = strings.TrimSpace(lines[1])
			}
			if codeStr != "RUNNING" && codeStr != "" {
				code, convErr := strconv.Atoi(codeStr)
				if convErr != nil {
					return 0, false, fmt.Errorf("bad exitcode file content: %q", codeStr)
				}
				// Give the progress tail a moment to flush the final line.
				time.Sleep(500 * time.Millisecond)
				return code, true, nil
			}
			if svcState == "failed" {
				if restarted {
					return 0, false, fmt.Errorf("job service failed after restart")
				}
				if err := ensureJob(); err != nil {
					return 0, false, err
				}
			}
		case <-stateTicker.C:
			if stateCheck() {
				return 0, false, fmt.Errorf("instance terminated before job completion (preempted?)")
			}
		}
	}
}

func encodeDeadline(cfg *Config, durationSec float64) time.Duration {
	if cfg.EncodeMaxSec > 0 {
		return time.Duration(cfg.EncodeMaxSec) * time.Second
	}
	sec := durationSec*4 + 1800
	if sec < 1800 {
		sec = 1800
	}
	return time.Duration(sec) * time.Second
}
