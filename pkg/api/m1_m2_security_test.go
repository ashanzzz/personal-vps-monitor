package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ashanzzz/personal-vps-monitor/pkg/core/config"
	"github.com/ashanzzz/personal-vps-monitor/pkg/core/store"
	"github.com/ashanzzz/personal-vps-monitor/pkg/providers"
)

func TestM1M2_MCPRBACAndResidential409Guards(t *testing.T) {
	origRead := config.Global.PublicReadToken
	origCtrl := config.Global.PublicControlToken
	config.Global.PublicReadToken = "m2-read-token"
	config.Global.PublicControlToken = "m2-admin-token"
	defer func() {
		config.Global.PublicReadToken = origRead
		config.Global.PublicControlToken = origCtrl
	}()

	_ = store.SaveDailyCache(&store.DailyInstancesCache{
		Total: 1,
		Instances: []providers.Instance{
			{
				ProviderID: "lazycat",
				ID:         "11433",
				Name:       "0.1折 全球家宽 大杯02",
				Category:   "全球家宽",
				IP:         "167.104.167.151",
				SSHPort:    28742,
				Status:     "running",
			},
		},
	})

	router := NewRouter()

	// 1. MCP /sse and /message RBAC: unauthenticated -> 401; read -> 403; admin -> permitted
	reqUnauth := httptest.NewRequest(http.MethodGet, "/sse", nil)
	wUnauth := httptest.NewRecorder()
	router.ServeHTTP(wUnauth, reqUnauth)
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected /sse unauthenticated=401, got %d", wUnauth.Code)
	}

	reqReadSSE := httptest.NewRequest(http.MethodGet, "/sse", nil)
	reqReadSSE.Header.Set("Authorization", "Bearer m2-read-token")
	wReadSSE := httptest.NewRecorder()
	router.ServeHTTP(wReadSSE, reqReadSSE)
	if wReadSSE.Code != http.StatusForbidden {
		t.Fatalf("expected /sse with read token=403, got %d", wReadSSE.Code)
	}

	reqReadMsg := httptest.NewRequest(http.MethodPost, "/message", bytes.NewBufferString(`{}`))
	reqReadMsg.Header.Set("Authorization", "Bearer m2-read-token")
	wReadMsg := httptest.NewRecorder()
	router.ServeHTTP(wReadMsg, reqReadMsg)
	if wReadMsg.Code != http.StatusForbidden {
		t.Fatalf("expected /message with read token=403, got %d", wReadMsg.Code)
	}

	// Admin on /message should pass auth middleware (reaches MCP handler, so not 401/403)
	reqAdminMsg := httptest.NewRequest(http.MethodPost, "/message", bytes.NewBufferString(`{}`))
	reqAdminMsg.Header.Set("Authorization", "Bearer m2-admin-token")
	wAdminMsg := httptest.NewRecorder()
	router.ServeHTTP(wAdminMsg, reqAdminMsg)
	if wAdminMsg.Code == http.StatusUnauthorized || wAdminMsg.Code == http.StatusForbidden {
		t.Fatalf("expected admin /message to pass RBAC, got %d", wAdminMsg.Code)
	}

	// Admin on /sse passes auth and stays open until canceled
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	reqAdminSSE := httptest.NewRequest(http.MethodGet, "/sse", nil).WithContext(ctx)
	reqAdminSSE.Header.Set("Authorization", "Bearer m2-admin-token")
	wAdminSSE := httptest.NewRecorder()
	router.ServeHTTP(wAdminSSE, reqAdminSSE)
	if wAdminSSE.Code != http.StatusOK {
		t.Fatalf("expected admin /sse to return 200 OK stream, got %d", wAdminSSE.Code)
	}

	// 2. Multi-egress 409 Conflict guards across single-inbound endpoints on 11433
	conflictCases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/lazycat/singbox/deploy", `{"instance_id":"11433","listen_port":30021}`},
		{http.MethodPut, "/api/instances/11433/proxies/10020", `{"new_port":10021}`},
		{http.MethodPost, "/api/instances/11433/proxies", `{"port":10021}`},
		{http.MethodDelete, "/api/instances/11433/proxies/10020", ``},
	}
	for _, tc := range conflictCases {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Authorization", "Bearer m2-admin-token")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusConflict {
			t.Errorf("%s %s: expected 409 Conflict, got %d (%s)", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 3. Invalid exec_transport returns 400 Bad Request
	reqBadTx := httptest.NewRequest(http.MethodPost, "/api/instances/11433/exec", bytes.NewBufferString(`{"command":"whoami","exec_transport":"invalid"}`))
	reqBadTx.Header.Set("Authorization", "Bearer m2-admin-token")
	reqBadTx.Header.Set("Content-Type", "application/json")
	wBadTx := httptest.NewRecorder()
	router.ServeHTTP(wBadTx, reqBadTx)
	if wBadTx.Code != http.StatusBadRequest {
		t.Fatalf("expected invalid exec_transport=400, got %d (%s)", wBadTx.Code, wBadTx.Body.String())
	}
}

func TestRedactInstanceSecrets_StripsPrivateKey(t *testing.T) {
	inst := providers.Instance{
		ID:            "11433",
		SSHPrivateKey: "-----BEGIN OPENSSH PRIVATE KEY-----\nsecret\n-----END OPENSSH PRIVATE KEY-----",
	}
	redacted := redactInstanceSecrets([]providers.Instance{inst})[0]
	if redacted.SSHPrivateKey != "" {
		t.Fatalf("expected SSHPrivateKey redacted, got %q", redacted.SSHPrivateKey)
	}
	if !redacted.HasPassword {
		t.Fatal("expected HasPassword=true when SSHPrivateKey is present")
	}
}
