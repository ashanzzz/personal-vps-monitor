package lazycat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

var markerRe = regexp.MustCompile(`__LZ_BEG''IN_([0-9a-f]+)__`)

// TestExecTerminalCommand_AutoAcceptsTOS 用真实 WebSocket 模拟 PTY：
// 首屏停在「服务条款确认 / 请输入 (Yes/No):」，验证客户端自动回 Yes 后继续执行原命令。
func TestExecTerminalCommand_AutoAcceptsTOS(t *testing.T) {
	tosSeen := make(chan string, 4)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"connected"}`))
		// 真实首登横幅：先声明需要确认，再给出 (Yes/No) 提问
		_ = conn.WriteMessage(websocket.TextMessage, []byte(
			"====================== 服务条款确认 Required ======================\r\n"+
				"您需要同意 LazyCatCloud 服务条款才能继续使用本实例。\r\n"+
				"请输入 (Yes/No): "))

		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			msg := string(data)
			switch {
			case true && isYesReply(msg):
				tosSeen <- msg
				_ = conn.WriteMessage(websocket.TextMessage, []byte("\r\n已确认，欢迎使用。\r\n\r\nroot@global-2:~# "))
			case strings.Contains(msg, "__LZ_BEG"):
				// 命令已到达，说明确认流程走通
				// 客户端随机生成 marker，握手命令里被拆成 __LZ_BEG''IN_xxx__，这里解析出真实 marker 再回哨兵
				m := markerRe.FindStringSubmatch(msg)
				if m == nil {
					_ = conn.WriteMessage(websocket.TextMessage, []byte("marker parse failed\r\n"))
					return
				}
				id := m[1]
				_ = conn.WriteMessage(websocket.TextMessage, []byte(
					"\r\n__LZ_BEGIN_"+id+"__\r\nAWS-ALPINE-OK\r\n\r\n__LZ_END_"+id+":0__\r\nroot@global-2:~# "))
				return
			}
		}
	}))
	defer srv.Close()

	t.Setenv("LAZYCAT_TERMINAL_WS_BASE", srv.URL)
	c := NewClient("test-token", "")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := c.ExecTerminalCommandWithResult(ctx, "10919", "hostname", 10*time.Second)
	if err != nil {
		t.Fatalf("expected auto-accept to let the command run, got error: %v", err)
	}
	if !res.TOSAccepted {
		t.Fatalf("expected TOSAccepted=true")
	}
	if !strings.Contains(res.Output, "AWS-ALPINE-OK") {
		t.Fatalf("unexpected output: %q", res.Output)
	}
	select {
	case got := <-tosSeen:
		if strings.TrimSpace(got) != "Yes" {
			t.Fatalf("expected reply 'Yes', got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("client never answered the TOS prompt")
	}
}

func isYesReply(msg string) bool {
	return strings.EqualFold(strings.TrimSpace(msg), "yes")
}

func TestIsTOSPrompt(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"banner+question", "====================== 服务条款确认 Required ======================\n请输入 (Yes/No): ", true},
		{"question only", "请输入 (Yes/No): ", true},
		{"lowercase", "continue? (yes/no)", true},
		{"chinese+yes", "服务条款未确认，输入 yes 继续", true},
		{"normal banner", "Welcome\nroot@global-2:~#", false},
		{"command echo", "echo hello (Yes/No) not here", true},
		{"empty", "", false},
	}
	for _, c := range cases {
		if got := isTOSPrompt(c.in); got != c.want {
			t.Errorf("%s: isTOSPrompt(%q)=%v want %v", c.name, c.in, got, c.want)
		}
	}
}

func TestTOSAutoAcceptSwitch(t *testing.T) {
	for _, off := range []string{"0", "false", "OFF", "no"} {
		t.Setenv("LAZYCAT_AUTO_ACCEPT_TOS", off)
		if tosAutoAcceptEnabled() {
			t.Errorf("value %q should disable auto accept", off)
		}
	}
	t.Setenv("LAZYCAT_AUTO_ACCEPT_TOS", "")
	if !tosAutoAcceptEnabled() {
		t.Errorf("empty value should keep auto accept enabled")
	}
}
