package galera

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"gcachelens/internal/profile"
)

// sshDial opens an SSH session to a node using the profile's SSH auth. Host-key
// verification is skipped — this is a lab/test tool, gated behind TestOnly.
func (c *Client) sshDial(n profile.Node) (*ssh.Client, error) {
	auth := c.prof.SSH
	var methods []ssh.AuthMethod
	// Use the key only when keyPath actually points to a readable file; otherwise
	// fall back to password (covers a stale keyPath left in the profile).
	if auth.KeyPath != "" {
		if _, statErr := os.Stat(auth.KeyPath); statErr == nil {
			key, err := os.ReadFile(auth.KeyPath)
			if err != nil {
				return nil, fmt.Errorf("read ssh key %s: %w", auth.KeyPath, err)
			}
			signer, err := ssh.ParsePrivateKey(key)
			if err != nil {
				return nil, fmt.Errorf("parse ssh key: %w", err)
			}
			methods = append(methods, ssh.PublicKeys(signer))
		} else if auth.Password == "" {
			return nil, fmt.Errorf("ssh 키 경로 %q 에 파일이 없고 비밀번호도 비어 있습니다 — 비밀번호를 입력하거나 키 경로를 비우세요", auth.KeyPath)
		}
	}
	if auth.Password != "" {
		methods = append(methods, ssh.Password(auth.Password))
	}
	if len(methods) == 0 {
		return nil, fmt.Errorf("SSH 인증 정보가 없습니다 (ssh 비밀번호 또는 키 경로를 설정하세요)")
	}
	cfg := &ssh.ClientConfig{
		User:            auth.User,
		Auth:            methods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	addr := fmt.Sprintf("%s:%d", n.Host, n.SSHPort)
	return ssh.Dial("tcp", addr, cfg)
}

// runSSH executes a command on the node and returns combined stdout.
func (c *Client) runSSH(ctx context.Context, nodeName, cmd string) (string, error) {
	n, ok := c.prof.NodeByName(nodeName)
	if !ok {
		return "", fmt.Errorf("node %q not in profile", nodeName)
	}
	cl, err := c.sshDial(n)
	if err != nil {
		return "", err
	}
	defer cl.Close()
	sess, err := cl.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()

	var out, errb bytes.Buffer
	sess.Stdout = &out
	sess.Stderr = &errb

	done := make(chan error, 1)
	go func() { done <- sess.Run(cmd) }()
	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		return out.String(), ctx.Err()
	case err := <-done:
		if err != nil {
			return out.String(), fmt.Errorf("ssh %q: %w (stderr: %s)", cmd, err, strings.TrimSpace(errb.String()))
		}
		return out.String(), nil
	}
}

// requireTestOnly guards every destructive Phase 2 action.
func (c *Client) requireTestOnly() error {
	if !c.prof.TestOnly {
		return fmt.Errorf("프로파일 %q 가 TestOnly 가 아닙니다 — 파괴적 작업이 차단되었습니다", c.prof.Name)
	}
	return nil
}

// Grastate is the parsed grastate.dat of a node.
type Grastate struct {
	UUID            string `json:"uuid"`
	Seqno           int64  `json:"seqno"`
	SafeToBootstrap int    `json:"safeToBootstrap"`
}

// ReadGrastate reads and parses <DataDir>/grastate.dat over SSH.
func (c *Client) ReadGrastate(ctx context.Context, nodeName string) (Grastate, error) {
	out, err := c.runSSH(ctx, nodeName, "cat "+c.prof.DataDir+"/grastate.dat")
	if err != nil {
		return Grastate{}, err
	}
	return parseGrastate(out), nil
}

func parseGrastate(s string) Grastate {
	g := Grastate{Seqno: -1}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "uuid:"):
			g.UUID = strings.TrimSpace(strings.TrimPrefix(line, "uuid:"))
		case strings.HasPrefix(line, "seqno:"):
			g.Seqno = atoi64Safe(strings.TrimSpace(strings.TrimPrefix(line, "seqno:")))
		case strings.HasPrefix(line, "safe_to_bootstrap:"):
			g.SafeToBootstrap = atoiSafe(strings.TrimSpace(strings.TrimPrefix(line, "safe_to_bootstrap:")))
		}
	}
	return g
}

// GaleraRecover runs `galera_recovery` to obtain the committed position when
// grastate seqno is -1. Returns the recovered seqno, or -1 on failure.
func (c *Client) GaleraRecover(ctx context.Context, nodeName string) (int64, error) {
	out, err := c.runSSH(ctx, nodeName, "galera_recovery 2>&1 || mysqld --wsrep-recover 2>&1")
	if err != nil {
		// galera_recovery prints the position even on some non-zero paths; parse anyway.
		if seq := parseRecoveredSeqno(out); seq >= 0 {
			return seq, nil
		}
		return -1, err
	}
	return parseRecoveredSeqno(out), nil
}

// parseRecoveredSeqno extracts the seqno from a "Recovered position:
// <uuid>:<seqno>" or "--wsrep-start-position=<uuid>:<seqno>" line.
func parseRecoveredSeqno(s string) int64 {
	for _, marker := range []string{"Recovered position:", "wsrep-start-position="} {
		if i := strings.Index(s, marker); i >= 0 {
			rest := s[i+len(marker):]
			if c := strings.LastIndex(firstToken(rest), ":"); c >= 0 {
				tok := firstToken(rest)
				if n, err := strconv.ParseInt(strings.TrimSpace(tok[c+1:]), 10, 64); err == nil {
					return n
				}
			}
		}
	}
	return -1
}

func firstToken(s string) string {
	s = strings.TrimSpace(s)
	for i, r := range s {
		if r == ' ' || r == '\n' || r == '\t' || r == '\r' {
			return s[:i]
		}
	}
	return s
}

// RejoinMode selects how the victim is brought back.
type RejoinMode string

const (
	// ModeIST does a clean stop/start preserving seqno + galera.cache, so the
	// donor can serve IST (= the LIZ10-1299 improved behaviour).
	ModeIST RejoinMode = "ist"
	// ModeSST mimics the current startup.sh branch B: reset seqno:0 and remove
	// galera.cache, forcing a full SST regardless of gcache size.
	ModeSST RejoinMode = "sst"
)

// StopVictim stops mariadb on the node. For ModeSST it also performs the
// startup.sh branch-B mutations that force SST on the next start.
func (c *Client) StopVictim(ctx context.Context, nodeName string, mode RejoinMode) error {
	if err := c.requireTestOnly(); err != nil {
		return err
	}
	if _, err := c.runSSH(ctx, nodeName, "systemctl stop mariadb"); err != nil {
		return fmt.Errorf("stop mariadb: %w", err)
	}
	if mode == ModeSST {
		dd := c.prof.DataDir
		cmd := strings.Join([]string{
			"cp -fp " + dd + "/grastate.dat " + dd + "/grastate_backup.dat 2>/dev/null || true",
			"sed -i '/seqno/c\\seqno: 0' " + dd + "/grastate.dat",
			"sed -i '/safe_to/c\\safe_to_bootstrap: 0' " + dd + "/grastate.dat",
			"mv -f " + dd + "/galera.cache " + dd + "/galera_backup.cache 2>/dev/null || true",
		}, " && ")
		if _, err := c.runSSH(ctx, nodeName, cmd); err != nil {
			return fmt.Errorf("apply SST-mode mutations: %w", err)
		}
	}
	return nil
}

// StartVictim starts mariadb on the node (plain join, no startup.sh).
//
// Uses --no-block: mariadb.service is Type=notify with TimeoutStartSec=0, so a
// plain `systemctl start` blocks until the node is Synced (the whole SST/IST
// duration) and would hit our context timeout. --no-block returns immediately;
// the caller measures completion by polling wsrep state.
func (c *Client) StartVictim(ctx context.Context, nodeName string) error {
	if err := c.requireTestOnly(); err != nil {
		return err
	}
	if _, err := c.runSSH(ctx, nodeName, "systemctl --no-block start mariadb"); err != nil {
		return fmt.Errorf("start mariadb: %w", err)
	}
	return nil
}
