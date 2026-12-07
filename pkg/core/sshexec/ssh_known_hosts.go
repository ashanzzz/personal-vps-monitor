package sshexec

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

var sshKnownHostsMu sync.Mutex

func sshKnownHostsPath() string {
	if p := strings.TrimSpace(os.Getenv("VPS_HUB_SSH_KNOWN_HOSTS")); p != "" {
		return p
	}
	if runtime.GOOS == "linux" {
		for _, dir := range []string{"/app/data", "/mnt/user/appdata/personal-vps-monitor"} {
			if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
				return filepath.Join(dir, "ssh_known_hosts.json")
			}
		}
	}
	return filepath.Join("data", "ssh_known_hosts.json")
}

// buildHostKeyCallback enforces SSH host key verification using explicit fingerprint pinning
// or TOFU persistence in ssh_known_hosts.json (mode 0600), with opt-in break-glass override.
func buildHostKeyCallback(addr, expectedFingerprint string) (ssh.HostKeyCallback, error) {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("VPS_HUB_SSH_INSECURE_HOSTKEY")), "true") {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	expected := strings.TrimSpace(expectedFingerprint)
	if expected != "" {
		return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			actual := ssh.FingerprintSHA256(key)
			if actual != expected {
				return fmt.Errorf("ssh host key mismatch for %s: expected %s, got %s", addr, expected, actual)
			}
			return nil
		}, nil
	}

	strict := strings.EqualFold(strings.TrimSpace(os.Getenv("VPS_HUB_SSH_STRICT_HOSTKEY")), "true")
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		actual := ssh.FingerprintSHA256(key)
		hostKey := strings.TrimSpace(addr)
		if hostKey == "" {
			hostKey = hostname
		}

		sshKnownHostsMu.Lock()
		defer sshKnownHostsMu.Unlock()

		khPath := sshKnownHostsPath()
		known := make(map[string]string)
		if raw, err := os.ReadFile(khPath); err == nil {
			_ = json.Unmarshal(raw, &known)
		}
		if pinned, exists := known[hostKey]; exists && strings.TrimSpace(pinned) != "" {
			if pinned != actual {
				return fmt.Errorf("ssh host key changed for %s: pinned %s, got %s", hostKey, pinned, actual)
			}
			return nil
		}
		if strict {
			return fmt.Errorf("ssh host key for %s is not pinned (fingerprint=%s)", hostKey, actual)
		}

		known[hostKey] = actual
		_ = os.MkdirAll(filepath.Dir(khPath), 0755)
		data, err := json.MarshalIndent(known, "", "  ")
		if err == nil {
			tmpPath := khPath + ".tmp"
			if writeErr := os.WriteFile(tmpPath, data, 0600); writeErr == nil {
				_ = os.Rename(tmpPath, khPath)
			}
		}
		return nil
	}, nil
}
