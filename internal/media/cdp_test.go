//go:build !windows

package media

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestCDPClient_CallEvalAndEvents(t *testing.T) {
	eventSent := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req cdpRequest
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			switch req.Method {
			case "Runtime.evaluate":
				resp, _ := json.Marshal(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{
							"type":  "object",
							"value": map[string]any{"ok": true, "pos": 1234},
						},
					},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)
			case "Page.startScreencast":
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)
				ev, _ := json.Marshal(map[string]any{
					"method": "Page.screencastFrame",
					"params": map[string]any{"data": "abc", "sessionId": 7},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, ev)
				close(eventSent)
			case "Fail.method":
				resp, _ := json.Marshal(map[string]any{
					"id":    req.ID,
					"error": map[string]any{"code": -32000, "message": "boom"},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)
			default:
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := dialCDP(ctx, wsURL)
	if err != nil {
		t.Fatalf("dialCDP error: %v", err)
	}
	defer client.Close()

	var out struct {
		OK  bool `json:"ok"`
		Pos int  `json:"pos"`
	}
	if err := client.EvalJSON(ctx, "1+1", &out); err != nil {
		t.Fatalf("EvalJSON error: %v", err)
	}
	if !out.OK || out.Pos != 1234 {
		t.Fatalf("unexpected EvalJSON output: %+v", out)
	}

	gotEvent := make(chan string, 1)
	client.OnEvent("Page.screencastFrame", func(raw json.RawMessage) {
		var p struct {
			Data string `json:"data"`
		}
		if json.Unmarshal(raw, &p) == nil {
			gotEvent <- p.Data
		}
	})
	if _, err := client.Call(ctx, "Page.startScreencast", nil); err != nil {
		t.Fatalf("Call(Page.startScreencast) error: %v", err)
	}
	select {
	case data := <-gotEvent:
		if data != "abc" {
			t.Fatalf("event data = %q, want abc", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for CDP event")
	}

	if _, err := client.Call(ctx, "Fail.method", nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected cdp error containing boom, got %v", err)
	}
}

func TestWaitForDevToolsPort(t *testing.T) {
	dir := t.TempDir()
	go func() {
		time.Sleep(60 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(dir, "DevToolsActivePort"), []byte("41234\n/devtools/browser/test\n"), 0o600)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	port, err := waitForDevToolsPort(ctx, dir)
	if err != nil {
		t.Fatalf("waitForDevToolsPort error: %v", err)
	}
	if port != 41234 {
		t.Fatalf("port = %d, want 41234", port)
	}
}
