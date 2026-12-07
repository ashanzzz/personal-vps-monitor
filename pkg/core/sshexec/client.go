package sshexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ashanzzz/personal-vps-monitor/pkg/core/audit"
	"github.com/ashanzzz/personal-vps-monitor/pkg/core/config"
	"github.com/ashanzzz/personal-vps-monitor/pkg/core/store"
	"github.com/ashanzzz/personal-vps-monitor/pkg/providers"
	"golang.org/x/crypto/ssh"
)

// ExecTransport 指定远程命令执行通道策略
type ExecTransport string

const (
	ExecTransportAuto ExecTransport = "auto"
	ExecTransportSSH  ExecTransport = "ssh"
	ExecTransportWS   ExecTransport = "ws"
)

// NormalizeExecTransport 规范化执行通道参数，未指定时使用全局配置或默认 auto
func NormalizeExecTransport(raw string) (ExecTransport, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		cfgVal := strings.ToLower(strings.TrimSpace(config.Get().LazyCatExecTransport))
		if cfgVal == "" {
			return ExecTransportAuto, nil
		}
		v = cfgVal
	}
	switch ExecTransport(v) {
	case ExecTransportAuto, ExecTransportSSH, ExecTransportWS:
		return ExecTransport(v), nil
	default:
		return "", fmt.Errorf("invalid exec_transport %q (expected auto, ssh, or ws)", raw)
	}
}

// ExecResult 统一 SSH 命令执行响应结果
type ExecResult struct {
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMs int64  `json:"duration_ms"`
}

type cachedSSHClient struct {
	client     *ssh.Client
	hostKey    string
	authDigest string
	lastUsed   time.Time
	mu         sync.Mutex
}

var (
	poolMu             sync.Mutex
	sshPool            = make(map[string]*cachedSSHClient)
	cleanOnce          sync.Once
	lazyCatExecutorFn  = defaultLazyCatExecutor
	lazyCatRefreshMu   sync.Mutex
	lazyCatLastRefresh = make(map[string]time.Time)
)

func defaultLazyCatExecutor(ctx context.Context, instanceID, cmd string, timeout time.Duration) (*providers.TerminalExecResult, bool, error) {
	p, ok := providers.Get("lazycat")
	if !ok {
		return nil, false, nil
	}
	te, isTE := p.(providers.TerminalExecutor)
	if !isTE {
		return nil, false, nil
	}
	res, err := te.ExecInstanceCommand(ctx, instanceID, cmd, timeout)
	return res, true, err
}

func initCleaner() {
	cleanOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for range ticker.C {
				cleanIdleConnections()
			}
		}()
	})
}

func cleanIdleConnections() {
	poolMu.Lock()
	defer poolMu.Unlock()

	now := time.Now()
	for k, c := range sshPool {
		c.mu.Lock()
		if now.Sub(c.lastUsed) > 90*time.Second {
			if c.client != nil {
				_ = c.client.Close()
			}
			delete(sshPool, k)
		}
		c.mu.Unlock()
	}
}

// FindInstance 根据 instance_id 或 IP 从资产缓存中智能定位实例
func FindInstance(idOrIP string) (*providers.Instance, error) {
	trimmed := strings.TrimSpace(idOrIP)
	if trimmed == "" {
		return nil, errors.New("instance id or IP cannot be empty")
	}

	cache, err := store.LoadDailyCache()
	if err != nil || cache == nil {
		return nil, fmt.Errorf("failed to load instances daily cache: %w", err)
	}

	// 1. 精确匹配 ID
	for _, inst := range cache.Instances {
		if inst.ID == trimmed {
			cpy := inst
			fillDefaults(&cpy)
			return &cpy, nil
		}
	}

	// 2. 匹配 IP 或 IPv4 / IPv6
	for _, inst := range cache.Instances {
		if inst.IP == trimmed || inst.IPv4 == trimmed || inst.IPv6 == trimmed {
			cpy := inst
			fillDefaults(&cpy)
			return &cpy, nil
		}
	}

	// 3. 忽略大小写或部分前缀匹配 (例如用户输入 "lax" 或带有空格)
	for _, inst := range cache.Instances {
		if strings.EqualFold(inst.Name, trimmed) || strings.Contains(strings.ToLower(inst.Name), strings.ToLower(trimmed)) {
			cpy := inst
			fillDefaults(&cpy)
			return &cpy, nil
		}
	}

	return nil, fmt.Errorf("instance not found for identifier: %s", idOrIP)
}

func fillDefaults(inst *providers.Instance) {
	if inst.SSHPort <= 0 && inst.ProviderID != "lazycat" {
		inst.SSHPort = 22
	}
	if inst.SSHUser == "" {
		inst.SSHUser = "root"
	}
	if inst.SSHPassword == "" && inst.RootPassword != "" {
		inst.SSHPassword = inst.RootPassword
	}
	if inst.IP == "" && inst.IPv4 != "" {
		inst.IP = inst.IPv4
	}

	if inst.SSHPassword == "" || inst.SSHPrivateKey == "" || inst.SSHHostFingerprint == "" {
		if cache, err := store.LoadDailyCache(); err == nil && cache != nil {
			for _, cached := range cache.Instances {
				if cached.IP == inst.IP || cached.ID == inst.ID {
					if inst.SSHPassword == "" {
						if cached.SSHPassword != "" {
							inst.SSHPassword = cached.SSHPassword
						} else if cached.RootPassword != "" {
							inst.SSHPassword = cached.RootPassword
						}
					}
					if inst.SSHPrivateKey == "" && cached.SSHPrivateKey != "" {
						inst.SSHPrivateKey = cached.SSHPrivateKey
					}
					if inst.SSHHostFingerprint == "" && cached.SSHHostFingerprint != "" {
						inst.SSHHostFingerprint = cached.SSHHostFingerprint
					}
					break
				}
			}
		}
	}
}

func resolveSSHPrivateKeyPEM(inst *providers.Instance) string {
	if inst != nil && strings.TrimSpace(inst.SSHPrivateKey) != "" {
		return strings.TrimSpace(inst.SSHPrivateKey)
	}
	cfg := config.Get()
	if cfg != nil && strings.TrimSpace(cfg.LazyCatSSHKeyPath) != "" && (inst == nil || inst.ProviderID == "lazycat") {
		if raw, err := os.ReadFile(strings.TrimSpace(cfg.LazyCatSSHKeyPath)); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

func loadSSHAuthMethods(inst *providers.Instance) ([]ssh.AuthMethod, string, error) {
	var methods []ssh.AuthMethod
	var digestParts []string

	if keyPEM := resolveSSHPrivateKeyPEM(inst); keyPEM != "" {
		signer, err := ssh.ParsePrivateKey([]byte(keyPEM))
		if err != nil {
			// 仅当未同时配置密码时返回私钥解析错误
			if strings.TrimSpace(inst.SSHPassword) == "" {
				return nil, "", fmt.Errorf("parse ssh private key failed: %w", err)
			}
		} else {
			methods = append(methods, ssh.PublicKeys(signer))
			sum := sha256.Sum256([]byte(keyPEM))
			digestParts = append(digestParts, "key:"+hex.EncodeToString(sum[:8]))
		}
	}

	if inst.SSHPassword != "" {
		pw := inst.SSHPassword
		methods = append(methods,
			ssh.Password(pw),
			ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = pw
				}
				return answers, nil
			}),
		)
		sum := sha256.Sum256([]byte(pw))
		digestParts = append(digestParts, "pw:"+hex.EncodeToString(sum[:8]))
	}

	if len(methods) == 0 {
		return nil, "", fmt.Errorf("instance %s (%s) has no SSH key or password configured", inst.ID, inst.IP)
	}
	return methods, inst.SSHUser + "|" + inst.SSHHostFingerprint + "|" + strings.Join(digestParts, "|"), nil
}

func sshDialWithContext(ctx context.Context, addr string, sshConfig *ssh.ClientConfig) (*ssh.Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := sshConfig.Timeout
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, err
	}

	// Ensure handshake respects dialCtx cancellation/deadline
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-dialCtx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	c, chans, reqs, err := ssh.NewClientConn(conn, addr, sshConfig)
	close(done)
	if err != nil {
		_ = conn.Close()
		if dialCtx.Err() != nil {
			return nil, fmt.Errorf("ssh handshake canceled/timed out: %w", dialCtx.Err())
		}
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), nil
}

// getSSHClient 获取或复用 SSH 连接 (遵循 ctx 取消且校验凭据指纹变化)
func getSSHClient(ctx context.Context, inst *providers.Instance) (*ssh.Client, error) {
	initCleaner()

	authMethods, authDigest, err := loadSSHAuthMethods(inst)
	if err != nil {
		return nil, err
	}

	hostKey := fmt.Sprintf("%s:%d", inst.IP, inst.SSHPort)

	poolMu.Lock()
	cached, ok := sshPool[hostKey]
	if !ok {
		cached = &cachedSSHClient{hostKey: hostKey, authDigest: authDigest}
		sshPool[hostKey] = cached
	}
	poolMu.Unlock()

	cached.mu.Lock()
	defer cached.mu.Unlock()

	// 若凭据、用户或锁定指纹发生变化，主动驱逐旧连接
	if cached.client != nil && cached.authDigest != authDigest {
		_ = cached.client.Close()
		cached.client = nil
	}

	// 检查旧连接是否仍然健康
	if cached.client != nil {
		_, _, err := cached.client.SendRequest("keepalive@openssh.com", true, nil)
		if err == nil {
			cached.lastUsed = time.Now()
			return cached.client, nil
		}
		_ = cached.client.Close()
		cached.client = nil
	}

	addr := net.JoinHostPort(inst.IP, fmt.Sprintf("%d", inst.SSHPort))
	hostKeyCb, err := buildHostKeyCallback(addr, inst.SSHHostFingerprint)
	if err != nil {
		return nil, err
	}

	sshConfig := &ssh.ClientConfig{
		User:            inst.SSHUser,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCb,
		Timeout:         8 * time.Second,
	}

	client, err := sshDialWithContext(ctx, addr, sshConfig)
	if err != nil {
		return nil, fmt.Errorf("ssh dial to %s failed: %w", addr, err)
	}

	cached.client = client
	cached.authDigest = authDigest
	cached.lastUsed = time.Now()
	return client, nil
}

// InvalidateClient 主动使连接缓存失效
func InvalidateClient(ip string, port int) {
	if port <= 0 {
		port = 22
	}
	hostKey := fmt.Sprintf("%s:%d", ip, port)

	poolMu.Lock()
	defer poolMu.Unlock()

	if cached, ok := sshPool[hostKey]; ok {
		cached.mu.Lock()
		if cached.client != nil {
			_ = cached.client.Close()
			cached.client = nil
		}
		cached.mu.Unlock()
		delete(sshPool, hostKey)
	}
}

func refreshLazyCatDailyCacheAsync(providerID, instanceID string) {
	if providerID != "lazycat" || instanceID == "" {
		return
	}
	lazyCatRefreshMu.Lock()
	last := lazyCatLastRefresh[instanceID]
	if time.Since(last) < 60*time.Second {
		lazyCatRefreshMu.Unlock()
		return
	}
	lazyCatLastRefresh[instanceID] = time.Now()
	lazyCatRefreshMu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = store.RefreshInstanceInDailyCache(ctx, providerID, instanceID)
	}()
}

// ExecuteCommand 在指定实例上执行免交互命令（使用全局/默认通道策略）
func ExecuteCommand(ctx context.Context, inst *providers.Instance, command string, timeout time.Duration) (*ExecResult, error) {
	return ExecuteCommandWithTransport(ctx, inst, command, timeout, "")
}

// ExecuteCommandWithTransport 使用显式传输策略执行远程命令:
// - auto: LazyCat 实例优先直连 SSH（当具备 IP/SSHPort/凭据时），失败时刷新缓存并回退 WebSocket PTY
// - ssh: 强制直连 SSH，不回退 WS-PTY
// - ws: 强制 LazyCat WebSocket PTY（非 LazyCat 实例报错）
func ExecuteCommandWithTransport(ctx context.Context, inst *providers.Instance, command string, timeout time.Duration, transport ExecTransport) (*ExecResult, error) {
	if inst == nil {
		return nil, errors.New("instance is nil")
	}
	fillDefaults(inst)
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}

	mode, err := NormalizeExecTransport(string(transport))
	if err != nil {
		return nil, err
	}

	if mode == ExecTransportWS {
		if inst.ProviderID != "lazycat" {
			return nil, fmt.Errorf("exec_transport=ws is only supported for lazycat instances (got %q)", inst.ProviderID)
		}
		res, available, execErr := lazyCatExecutorFn(ctx, inst.ID, command, timeout)
		if !available {
			return nil, fmt.Errorf("lazycat provider unavailable for instance %s", inst.ID)
		}
		if execErr != nil {
			return nil, execErr
		}
		return &ExecResult{
			ExitCode:   res.ExitCode,
			Stdout:     res.Output,
			Stderr:     "",
			DurationMs: res.DurationMs,
		}, nil
	}

	hasSSHAuth := strings.TrimSpace(inst.SSHPassword) != "" || resolveSSHPrivateKeyPEM(inst) != ""
	sshReady := inst.IP != "" && inst.SSHPort > 0 && hasSSHAuth

	if inst.ProviderID == "lazycat" && mode == ExecTransportAuto {
		if sshReady {
			sshRes, sshErr := executeViaSSH(ctx, inst, command, timeout)
			if sshErr == nil {
				return sshRes, nil
			}
			// 若调用方已取消上下文，不回退 WS-PTY
			if ctx != nil && ctx.Err() != nil {
				return nil, sshErr
			}
			// 公网 SSH 失败：异步刷新今日资产缓存（纠正变化后的 ssh_port）并降级 WS-PTY
			refreshLazyCatDailyCacheAsync(inst.ProviderID, inst.ID)
		} else {
			refreshLazyCatDailyCacheAsync(inst.ProviderID, inst.ID)
		}

		res, available, wsErr := lazyCatExecutorFn(ctx, inst.ID, command, timeout)
		if available {
			if wsErr == nil {
				return &ExecResult{
					ExitCode:   res.ExitCode,
					Stdout:     res.Output,
					Stderr:     "",
					DurationMs: res.DurationMs,
				}, nil
			}
			return nil, wsErr
		}
		if !sshReady {
			return nil, fmt.Errorf("lazycat provider unavailable and instance %s lacks public SSH endpoint/credentials", inst.ID)
		}
	}

	return executeViaSSH(ctx, inst, command, timeout)
}

func executeViaSSH(ctx context.Context, inst *providers.Instance, command string, timeout time.Duration) (*ExecResult, error) {
	if inst.IP == "" {
		return nil, errors.New("instance IP is empty")
	}
	if inst.SSHPort <= 0 {
		return nil, fmt.Errorf("instance %s (%s) has no mapped public SSH port", inst.ID, inst.IP)
	}

	start := time.Now()

	client, err := getSSHClient(ctx, inst)
	if err != nil {
		return nil, err
	}

	session, err := client.NewSession()
	if err != nil {
		// Session 创建失败可能因为连接失效，清除缓存重试一次
		InvalidateClient(inst.IP, inst.SSHPort)
		client, err = getSSHClient(ctx, inst)
		if err != nil {
			return nil, fmt.Errorf("retry ssh dial failed: %w", err)
		}
		session, err = client.NewSession()
		if err != nil {
			return nil, fmt.Errorf("failed to create ssh session: %w", err)
		}
	}
	defer session.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	session.Stdout = &stdoutBuf
	session.Stderr = &stderrBuf

	type runOutcome struct {
		err error
	}
	done := make(chan runOutcome, 1)

	go func() {
		done <- runOutcome{err: session.Run(command)}
	}()

	var runErr error
	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		return nil, ctx.Err()
	case <-time.After(timeout):
		_ = session.Signal(ssh.SIGKILL)
		return nil, fmt.Errorf("command execution timed out after %v", timeout)
	case out := <-done:
		runErr = out.err
	}

	durMs := time.Since(start).Milliseconds()

	exitCode := 0
	if runErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitStatus()
		} else {
			// 非正常退出错误 (如断连)
			InvalidateClient(inst.IP, inst.SSHPort)
			return nil, fmt.Errorf("ssh session run error: %w", runErr)
		}
	}

	return &ExecResult{
		ExitCode:   exitCode,
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		DurationMs: durMs,
	}, nil
}

// RunCommandWithAudit 执行命令并自动记录审计日志
func RunCommandWithAudit(ctx context.Context, source, idOrIP, command string, timeoutSec int) (*ExecResult, *providers.Instance, error) {
	return RunCommandWithTransportAudit(ctx, source, idOrIP, command, timeoutSec, "")
}

// RunCommandWithTransportAudit 执行命令（支持显式 exec_transport）并自动记录审计日志
func RunCommandWithTransportAudit(ctx context.Context, source, idOrIP, command string, timeoutSec int, transport ExecTransport) (*ExecResult, *providers.Instance, error) {
	inst, err := FindInstance(idOrIP)
	if err != nil {
		dur := int64(0)
		audit.Record(source, "vps.exec", "system", map[string]interface{}{
			"id_or_ip": idOrIP,
			"command":  command,
		}, "FAILED", fmt.Sprintf("Instance not found: %v", err), dur)
		return nil, nil, err
	}

	timeout := time.Duration(timeoutSec) * time.Second
	if timeoutSec <= 0 {
		timeout = 10 * time.Second
	}

	res, execErr := ExecuteCommandWithTransport(ctx, inst, command, timeout, transport)
	if execErr != nil {
		audit.Record(source, "vps.exec", inst.ProviderID, map[string]interface{}{
			"instance_id": inst.ID,
			"ip":          inst.IP,
			"command":     command,
			"timeout_sec": timeoutSec,
		}, "FAILED", execErr.Error(), 0)
		return nil, inst, execErr
	}

	status := "SUCCESS"
	if res.ExitCode != 0 {
		status = "FAILED"
	}

	msg := fmt.Sprintf("exit=%d stdout=%d bytes stderr=%d bytes", res.ExitCode, len(res.Stdout), len(res.Stderr))
	audit.Record(source, "vps.exec", inst.ProviderID, map[string]interface{}{
		"instance_id": inst.ID,
		"ip":          inst.IP,
		"command":     command,
		"exit_code":   res.ExitCode,
	}, status, msg, res.DurationMs)

	return res, inst, nil
}
