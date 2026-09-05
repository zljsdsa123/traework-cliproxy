package trae

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// StatusError carries an upstream HTTP status out of trae so callers can
// classify the failure (401 → re-login, 429 → cooldown) instead of treating
// every transport error alike.
type StatusError struct {
	Status int
	Err    error
}

func (e *StatusError) Error() string { return e.Err.Error() }

func (e *StatusError) Unwrap() error { return e.Err }

var (
	sharedMu     sync.Mutex
	sharedClient *http.Client

	chatMu     sync.Mutex
	chatClient *http.Client
)

// SharedHTTPClient returns the process-wide pooled client used for short JSON
// OAuth calls (ExchangeToken / GetUserInfo).
func SharedHTTPClient() *http.Client {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if sharedClient == nil {
		sharedClient = &http.Client{
			Timeout: 120 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        20,
				IdleConnTimeout:     90 * time.Second,
				MaxIdleConnsPerHost: 5,
			},
		}
	}
	return sharedClient
}

// SharedChatClient returns the process-wide client used for llm_utils_chat SSE
// streams. No total timeout — a long reasoning stream must not be cut off — only
// a first-byte timeout so a hung upstream can't squat a slot forever. Mirrors
// traework2api's StreamHTTP split.
func SharedChatClient() *http.Client {
	chatMu.Lock()
	defer chatMu.Unlock()
	if chatClient == nil {
		chatClient = &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:          20,
				MaxIdleConnsPerHost:   5,
				IdleConnTimeout:       90 * time.Second,
				ResponseHeaderTimeout: 120 * time.Second,
			},
		}
	}
	return chatClient
}

// SetSharedHTTPClientForTest swaps the process-wide client for a fake one that
// never touches the network. Tests only; restore with ResetSharedHTTPClient.
func SetSharedHTTPClientForTest(c *http.Client) {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	sharedClient = c
}

// ResetSharedHTTPClientForTest drops a test-injected client so the pooled one
// is rebuilt on the next request. Tests only.
func ResetSharedHTTPClientForTest() {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	sharedClient = nil
}

// SetChatClientForTest swaps the chat SSE client. Tests only; restore with
// ResetChatClientForTest.
func SetChatClientForTest(c *http.Client) {
	chatMu.Lock()
	defer chatMu.Unlock()
	chatClient = c
}

// ResetChatClientForTest drops a test-injected chat client. Tests only.
func ResetChatClientForTest() {
	chatMu.Lock()
	defer chatMu.Unlock()
	chatClient = nil
}

// OAuthHeaders applies the headers ExchangeToken / GetUserInfo expect.
func OAuthHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Trae/"+AppVersion)
}

// UgHeaders applies the headers the user-growth / billing APIs expect
// (ide_user_ent_usage). Copied from traework2api's UgHeaders: this host wants a
// plain Cloud-IDE-JWT plus the region, not the full SOLO chat header set.
func UgHeaders(req *http.Request, sa *StoredAuth) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Trae/"+IdeVersion)
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+sa.Auth.AccessToken)
	req.Header.Set("X-User-Region", "CN")
	if sa.Auth.DeviceID != "" {
		req.Header.Set("X-Device-Id", sa.Auth.DeviceID)
	}
}

// ChatHeaders applies the SOLO llm_utils_chat headers (copied verbatim from
// traework2api's SOLOHeaders — each one is measured as required upstream).
func ChatHeaders(req *http.Request, sa *StoredAuth, stream bool) {
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("User-Agent", "Trae/"+IdeVersion)
	at := sa.Auth.AccessToken
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+at)
	req.Header.Set("X-Cloudide-Token", at)
	req.Header.Set("X-Ide-Token", at)
	if sa.Account.UID != "" {
		req.Header.Set("X-Uid", sa.Account.UID)
	}
	req.Header.Set("X-App-Id", IdeAppID)
	req.Header.Set("X-App-Version", "default")
	req.Header.Set("X-Ide-Version", IdeVersion)
	req.Header.Set("X-Ide-Version-Code", IdeVersionCode)
	req.Header.Set("X-App-Version-Code", IdeVersionCode)
	req.Header.Set("X-Ide-Version-Type", "stable")
	req.Header.Set("X-Device-Type", "windows")
	req.Header.Set("X-OS-Version", OSVersion)
	req.Header.Set("X-Device-Brand", DeviceBrand)
	req.Header.Set("Request-Traffic-Type", "prod")
	if sa.Auth.MachineID != "" {
		req.Header.Set("X-Machine-Id", sa.Auth.MachineID)
	}
	if sa.Auth.DeviceID != "" {
		req.Header.Set("X-Device-Id", sa.Auth.DeviceID)
	}
}

// DoJSON sends a JSON body and returns the raw response. Non-2xx responses are
// surfaced as a *StatusError carrying the code; the body is capped so a broken
// upstream cannot balloon memory.
func DoJSON(client *http.Client, method, fullURL string, body []byte, headers func(*http.Request)) ([]byte, error) {
	req, err := http.NewRequest(method, fullURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if headers != nil {
		headers(req)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return nil, errRead
	}
	if resp.StatusCode >= 400 {
		return nil, &StatusError{Status: resp.StatusCode, Err: fmt.Errorf("http_error: upstream %d", resp.StatusCode)}
	}
	return raw, nil
}
