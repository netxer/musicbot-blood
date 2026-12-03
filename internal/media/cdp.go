//go:build !windows

package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const cdpMaxReadBytes = 16 * 1024 * 1024 // 16 MiB (handles high-res JPEG screencast frames)

type cdpRequest struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *cdpError) Error() string {
	if e == nil {
		return ""
	}
	if e.Data != "" {
		return fmt.Sprintf("cdp error %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

type cdpEnvelope struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *cdpError       `json:"error,omitempty"`
}

type cdpResponse struct {
	result json.RawMessage
	err    error
}

// cdpClient speaks the Chrome DevTools Protocol over a WebSocket connection.
type cdpClient struct {
	conn      *websocket.Conn
	writeMu   sync.Mutex
	nextID    atomic.Int64
	done      chan struct{}
	closeOnce sync.Once

	mu       sync.Mutex
	closed   bool
	pending  map[int64]chan cdpResponse
	handlers map[string]func(json.RawMessage)
}

func dialCDP(ctx context.Context, wsURL string) (*cdpClient, error) {
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("dial CDP %s: %w", wsURL, err)
	}
	conn.SetReadLimit(cdpMaxReadBytes)

	c := &cdpClient{
		conn:     conn,
		done:     make(chan struct{}),
		pending:  make(map[int64]chan cdpResponse),
		handlers: make(map[string]func(json.RawMessage)),
	}
	go c.readLoop()
	return c, nil
}

func (c *cdpClient) readLoop() {
	defer func() {
		c.mu.Lock()
		c.closed = true
		for id, ch := range c.pending {
			delete(c.pending, id)
			select {
			case ch <- cdpResponse{err: errors.New("cdp connection closed")}:
			default:
			}
		}
		c.mu.Unlock()
		close(c.done)
	}()

	for {
		_, data, err := c.conn.Read(context.Background())
		if err != nil {
			return
		}
		var env cdpEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		if env.ID > 0 {
			c.mu.Lock()
			ch := c.pending[env.ID]
			delete(c.pending, env.ID)
			c.mu.Unlock()
			if ch != nil {
				var respErr error
				if env.Error != nil {
					respErr = env.Error
				}
				select {
				case ch <- cdpResponse{result: env.Result, err: respErr}:
				default:
				}
			}
			continue
		}
		if env.Method != "" {
			c.mu.Lock()
			fn := c.handlers[env.Method]
			c.mu.Unlock()
			if fn != nil {
				fn(env.Params)
			}
		}
	}
}

// OnEvent registers a callback invoked for server-pushed CDP events with the given method name.
func (c *cdpClient) OnEvent(method string, fn func(json.RawMessage)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if fn == nil {
		delete(c.handlers, method)
	} else {
		c.handlers[method] = fn
	}
	c.mu.Unlock()
}

// Done returns a channel closed when the underlying CDP WebSocket disconnects.
func (c *cdpClient) Done() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.done
}

// Call invokes a CDP method and waits for its result.
func (c *cdpClient) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c == nil {
		return nil, errors.New("cdp client is nil")
	}
	id := c.nextID.Add(1)
	ch := make(chan cdpResponse, 1)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("cdp connection closed")
	}
	c.pending[id] = ch
	c.mu.Unlock()

	payload, err := json.Marshal(cdpRequest{
		ID:     id,
		Method: method,
		Params: params,
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}

	c.writeMu.Lock()
	werr := c.conn.Write(ctx, websocket.MessageText, payload)
	c.writeMu.Unlock()
	if werr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("cdp write %s: %w", method, werr)
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		return nil, errors.New("cdp connection closed")
	}
}

type cdpEvalResult struct {
	Result struct {
		Type        string          `json:"type"`
		Value       json.RawMessage `json:"value"`
		Description string          `json:"description"`
	} `json:"result"`
	ExceptionDetails *struct {
		Text      string `json:"text"`
		Exception *struct {
			Description string `json:"description"`
		} `json:"exception"`
	} `json:"exceptionDetails"`
}

// EvalJSON evaluates a JavaScript expression in the page and unmarshals its returned value into out.
func (c *cdpClient) EvalJSON(ctx context.Context, expression string, out any) error {
	raw, err := c.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return err
	}
	var res cdpEvalResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("decode Runtime.evaluate response: %w", err)
	}
	if res.ExceptionDetails != nil {
		msg := strings.TrimSpace(res.ExceptionDetails.Text)
		if res.ExceptionDetails.Exception != nil && strings.TrimSpace(res.ExceptionDetails.Exception.Description) != "" {
			msg = strings.TrimSpace(res.ExceptionDetails.Exception.Description)
		}
		if msg == "" {
			msg = "JavaScript evaluation exception"
		}
		return errors.New(msg)
	}
	if out == nil || len(res.Result.Value) == 0 || string(res.Result.Value) == "null" {
		return nil
	}
	if err := json.Unmarshal(res.Result.Value, out); err != nil {
		return fmt.Errorf("unmarshal evaluated value: %w", err)
	}
	return nil
}

// Close closes the underlying CDP WebSocket connection.
func (c *cdpClient) Close() error {
	if c == nil {
		return nil
	}
	var err error
	c.closeOnce.Do(func() {
		err = c.conn.Close(websocket.StatusNormalClosure, "closed")
	})
	return err
}

// waitForDevToolsPort polls `<profileDir>/DevToolsActivePort` until Chrome writes its ephemeral CDP port.
func waitForDevToolsPort(ctx context.Context, profileDir string) (int, error) {
	portFile := filepath.Join(profileDir, "DevToolsActivePort")
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		if raw, err := os.ReadFile(portFile); err == nil {
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) >= 1 {
				if port, convErr := strconv.Atoi(strings.TrimSpace(lines[0])); convErr == nil && port > 0 {
					return port, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("timed out waiting for Chrome DevToolsActivePort: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

type cdpTargetInfo struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// discoverPageWSURL fetches the primary page target's WebSocket debugger URL from Chrome's DevTools HTTP endpoint.
func discoverPageWSURL(ctx context.Context, port int) (string, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	listURL := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err != nil {
			return "", err
		}
		resp, err := client.Do(req)
		if err == nil {
			var targets []cdpTargetInfo
			decErr := json.NewDecoder(resp.Body).Decode(&targets)
			_ = resp.Body.Close()
			if decErr == nil {
				for _, t := range targets {
					if t.Type == "page" && strings.TrimSpace(t.WebSocketDebuggerURL) != "" {
						return strings.TrimSpace(t.WebSocketDebuggerURL), nil
					}
				}
			}
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("discover Chrome CDP page target on port %d: %w", port, ctx.Err())
		case <-ticker.C:
		}
	}
}

func withEnvOverrides(base []string, overrides ...string) []string {
	keys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			keys[kv[:idx]] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			if _, skip := keys[kv[:idx]]; skip {
				continue
			}
		}
		out = append(out, kv)
	}
	out = append(out, overrides...)
	return out
}
