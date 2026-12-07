package sshexec

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashanzzz/personal-vps-monitor/pkg/providers"
	"golang.org/x/crypto/ssh"
)

func generateTestEd25519KeyPair(t *testing.T) (pemKey string, pub ssh.PublicKey, signer ssh.Signer) {
	t.Helper()
	pubEd, privEd, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(privEd, "test")
	if err != nil {
		t.Fatalf("MarshalPrivateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(block)
	signer, err = ssh.NewSignerFromKey(privEd)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	pub, err = ssh.NewPublicKey(pubEd)
	if err != nil {
		t.Fatalf("NewPublicKey: %v", err)
	}
	return string(pemBytes), pub, signer
}

func startMockSSHServer(t *testing.T, expectedUser, expectedPassword string, expectedPubKey ssh.PublicKey, output string) (host string, port int, hostSigner ssh.Signer, stop func()) {
	t.Helper()
	_, _, hostSigner = generateTestEd25519KeyPair(t)

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == expectedUser && expectedPassword != "" && string(pass) == expectedPassword {
				return nil, nil
			}
			return nil, fmt.Errorf("bad password")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == expectedUser && expectedPubKey != nil && string(key.Marshal()) == string(expectedPubKey.Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("bad pubkey")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go func() {
					for r := range reqs {
						if r.WantReply {
							_ = r.Reply(true, nil)
						}
					}
				}()
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unknown")
						continue
					}
					ch, sReqs, err := newChan.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer ch.Close()
						for r := range sReqs {
							if r.Type == "exec" {
								if r.WantReply {
									_ = r.Reply(true, nil)
								}
								_, _ = ch.Write([]byte(output))
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							if r.WantReply {
								_ = r.Reply(false, nil)
							}
						}
					}()
				}
			}(conn)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", tcpAddr.Port, hostSigner, func() {
		_ = ln.Close()
		wg.Wait()
	}
}

func TestExecuteCommandWithTransport_LazyCatSSHFirstAndFallbacks(t *testing.T) {
	keyPEM, pubKey, _ := generateTestEd25519KeyPair(t)
	host, port, hostSigner, stop := startMockSSHServer(t, "root", "pass-1", pubKey, "ssh-first-ok\n")
	defer stop()

	tmpDir := t.TempDir()
	khFile := filepath.Join(tmpDir, "ssh_known_hosts.json")
	t.Setenv("VPS_HUB_SSH_KNOWN_HOSTS", khFile)
	InvalidateClient(host, port)
	defer InvalidateClient(host, port)

	origWS := lazyCatExecutorFn
	defer func() { lazyCatExecutorFn = origWS }()
	wsCalled := 0
	lazyCatExecutorFn = func(ctx context.Context, instanceID, cmd string, timeout time.Duration) (*providers.TerminalExecResult, bool, error) {
		wsCalled++
		return &providers.TerminalExecResult{ExitCode: 0, Output: "ws-fallback-ok\n"}, true, nil
	}

	inst := &providers.Instance{
		ProviderID:           "lazycat",
		ID:                   "11433",
		IP:                   host,
		SSHPort:              port,
		SSHUser:              "root",
		SSHPrivateKey:        keyPEM,
		SSHHostFingerprint:   ssh.FingerprintSHA256(hostSigner.PublicKey()),
	}

	// 1. Auto prefers SSH and skips WS
	res, err := ExecuteCommandWithTransport(context.Background(), inst, "whoami", 5*time.Second, ExecTransportAuto)
	if err != nil {
		t.Fatalf("Auto SSH-first failed: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != "ssh-first-ok" || wsCalled != 0 {
		t.Fatalf("expected ssh-first-ok with wsCalled=0, got %+v wsCalled=%d", res, wsCalled)
	}

	// 2. Explicit WS skips SSH completely
	resWS, err := ExecuteCommandWithTransport(context.Background(), inst, "whoami", 5*time.Second, ExecTransportWS)
	if err != nil {
		t.Fatalf("WS mode failed: %v", err)
	}
	if strings.TrimSpace(resWS.Stdout) != "ws-fallback-ok" || wsCalled != 1 {
		t.Fatalf("expected ws-fallback-ok with wsCalled=1, got %+v wsCalled=%d", resWS, wsCalled)
	}

	// 3. authDigest invalidation: corrupt password + remove key on same host:port triggers fresh auth rejection in SSH mode
	instBadKey := *inst
	instBadKey.SSHPrivateKey = ""
	instBadKey.SSHPassword = "wrong-password"
	_, err = ExecuteCommandWithTransport(context.Background(), &instBadKey, "whoami", 3*time.Second, ExecTransportSSH)
	if err == nil {
		t.Fatal("expected ExecTransportSSH with changed bad credentials to fail (pool entry must be invalidated)")
	}
	if wsCalled != 1 {
		t.Fatalf("ExecTransportSSH must not fallback to WS (wsCalled=%d)", wsCalled)
	}

	// 4. Auto falls back to WS on dial failure when ctx is still active
	instDead := *inst
	instDead.SSHPort = 1 // closed port
	resFB, err := ExecuteCommandWithTransport(context.Background(), &instDead, "whoami", 2*time.Second, ExecTransportAuto)
	if err != nil {
		t.Fatalf("Auto fallback on closed port failed: %v", err)
	}
	if strings.TrimSpace(resFB.Stdout) != "ws-fallback-ok" || wsCalled != 2 {
		t.Fatalf("expected fallback ws-fallback-ok, got %+v wsCalled=%d", resFB, wsCalled)
	}

	// 5. Canceled context must NOT fallback to WS
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ExecuteCommandWithTransport(canceledCtx, &instDead, "whoami", 2*time.Second, ExecTransportAuto)
	if !errors.Is(err, context.Canceled) {
		// sshDialWithContext wraps dialCtx.Err() -> context.Canceled
		if err == nil || !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("expected context canceled error without WS fallback, got %v", err)
		}
	}
	if wsCalled != 2 {
		t.Fatalf("canceled context must not trigger WS fallback (wsCalled=%d)", wsCalled)
	}
}

func TestHostKeyTOFUAndMismatch(t *testing.T) {
	_, _, signer1 := generateTestEd25519KeyPair(t)
	_, _, signer2 := generateTestEd25519KeyPair(t)
	tmpDir := t.TempDir()
	khFile := filepath.Join(tmpDir, "ssh_known_hosts.json")
	t.Setenv("VPS_HUB_SSH_KNOWN_HOSTS", khFile)

	addr := "127.0.0.1:" + strconv.Itoa(28742)
	cb, err := buildHostKeyCallback(addr, "")
	if err != nil {
		t.Fatalf("buildHostKeyCallback: %v", err)
	}

	// First use pins signer1
	if err := cb(addr, nil, signer1.PublicKey()); err != nil {
		t.Fatalf("TOFU first trust failed: %v", err)
	}
	raw, err := os.ReadFile(khFile)
	if err != nil {
		t.Fatalf("known_hosts not written: %v", err)
	}
	var saved map[string]string
	if err := json.Unmarshal(raw, &saved); err != nil || saved[addr] != ssh.FingerprintSHA256(signer1.PublicKey()) {
		t.Fatalf("unexpected known_hosts contents: %s", string(raw))
	}

	// Second call with signer2 must fail
	if err := cb(addr, nil, signer2.PublicKey()); err == nil {
		t.Fatal("expected TOFU mismatch to fail when host key changes")
	}

	// Explicit pin mismatch fails even when TOFU disabled
	cbPinned, err := buildHostKeyCallback(addr, ssh.FingerprintSHA256(signer1.PublicKey()))
	if err != nil {
		t.Fatalf("buildHostKeyCallback pinned: %v", err)
	}
	if err := cbPinned(addr, nil, signer2.PublicKey()); err == nil {
		t.Fatal("expected explicit pin mismatch to fail")
	}
}

func TestParseNativeHealth_MultiEgressAndGuards(t *testing.T) {
	out := strings.Join([]string{
		"VER:sing-box version 1.12.12",
		"MODE:multi-egress",
		"SVC: * status: started",
		"LISTEN 0 4096 0.0.0.0:10020 0.0.0.0:* users:((\"sing-box\",pid=1,fd=3))",
	}, "\n")
	h := ParseNativeHealth(out)
	if !h.Installed || h.Version != "1.12.12" || h.Mode != "multi-egress" || !h.Running {
		t.Fatalf("unexpected multi-egress health: %+v", h)
	}

	resInst := &providers.Instance{
		ProviderID: "lazycat",
		ID:         "11433",
		Category:   "全球家宽",
		IP:         "198.51.100.10",
		SSHPort:    28742,
	}
	if !IsResidentialInstance(resInst) {
		t.Fatal("expected IsResidentialInstance=true")
	}
	if _, err := DeployNativeSingBox(context.Background(), resInst, NativeSingBoxDeployRequest{ListenPort: 30021}); !errors.Is(err, ErrResidentialMultiEgressProtected) {
		t.Fatalf("DeployNativeSingBox must guard residential, got %v", err)
	}
	if _, err := ChangeProxyPort(context.Background(), resInst, 10020, 10021); !errors.Is(err, ErrResidentialMultiEgressProtected) {
		t.Fatalf("ChangeProxyPort must guard residential, got %v", err)
	}
	if _, err := AddProxy(context.Background(), resInst, AddProxyRequest{Port: 10021}); !errors.Is(err, ErrResidentialMultiEgressProtected) {
		t.Fatalf("AddProxy must guard residential, got %v", err)
	}
	if err := DeleteProxy(context.Background(), resInst, 10020); !errors.Is(err, ErrResidentialMultiEgressProtected) {
		t.Fatalf("DeleteProxy must guard residential, got %v", err)
	}
}
