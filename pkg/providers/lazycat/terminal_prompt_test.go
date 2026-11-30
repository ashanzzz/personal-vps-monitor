package lazycat

import "testing"

func TestLooksLikeShellPrompt(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"root prompt", "root@global-2-NJR3An:~#", true},
		{"user prompt with trailing space", "user@host:~$ ", true},
		{"prompt after motd", "OS: Alpine Linux v3.23\n\nroot@host:~#", true},
		{"continuation prompt", "> ", true},
		{"motd without prompt", "欢迎使用 Alpine Linux v3.23  LazyCatCloud 特调版\n────", false},
		{"empty", "", false},
		{"plain text", "Disk:    0.7G / 0.3G", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := looksLikeShellPrompt(tt.in); got != tt.want {
				t.Fatalf("looksLikeShellPrompt(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}
