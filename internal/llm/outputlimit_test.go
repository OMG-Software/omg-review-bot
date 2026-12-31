package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOutputLimit(t *testing.T) {
	refused := func(status int, body string) error {
		return fmt.Errorf("model: %w", &httpError{method: "POST", url: "https://x/api/chat", status: status, body: body})
	}
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"ollama", refused(400, `{"error":"max_tokens (131073) exceeds model's maximum output tokens (131072) for model beam:cloud (ref: abc)"}`), 131072},
		{"openai", refused(400, `{"error":{"message":"max_tokens is too large: 20000. This model supports at most 16384 completion tokens, whereas you provided 20000."}}`), 16384},
		{"older openai", refused(400, `max_tokens must be less than or equal to 4096`), 4096},
		{"anthropic", refused(400, `max_tokens: 100000 > 64000, which is the maximum allowed number of output tokens for claude-x`), 64000},
		{"names no maximum", refused(400, `{"error":"max_tokens is too large"}`), 0},
		{"another status", refused(500, `max_tokens must be less than or equal to 4096`), 0},
		{"not an http error", errors.New("max_tokens must be less than or equal to 4096"), 0},
		{"no error", nil, 0},
	}
	for _, tt := range tests {
		got, ok := OutputLimit(tt.err)
		if got != tt.want || ok != (tt.want > 0) {
			t.Errorf("%s: OutputLimit = %d, %v; want %d", tt.name, got, ok, tt.want)
		}
	}
}

// The maximum is read from the whole refusal, though the error's message keeps
// only its start.
func TestOutputLimitPastTheMessageLimit(t *testing.T) {
	body := `{"error":"` + strings.Repeat("diagnostic ", 80) + `max_tokens must be less than or equal to 4096"}`
	err := newHTTPError("POST", "https://x/v1/chat/completions", http.StatusBadRequest, body, nil)
	if strings.Contains(err.Error(), "4096") {
		t.Fatalf("the test needs the maximum past the message's limit: %v", err)
	}
	if got, ok := OutputLimit(fmt.Errorf("model: %w", err)); !ok || got != 4096 {
		t.Errorf("OutputLimit = %d, %v; want 4096", got, ok)
	}
}

// The refusal as the Ollama client returns it from a server's response.
func TestOutputLimitFromOllamaServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"max_tokens (131073) exceeds model's maximum output tokens (131072) for model beam:cloud"}`)
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{Provider: "ollama-cloud", BaseURL: srv.URL, Model: "beam:cloud"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Chat(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}, MaxTokens: 131073})
	if n, ok := OutputLimit(err); !ok || n != 131072 {
		t.Fatalf("OutputLimit(%v) = %d, %v; want 131072", err, n, ok)
	}
}

func TestBadRequest(t *testing.T) {
	for status, want := range map[int]bool{400: true, 413: true, 422: true, 500: true, 401: false, 429: false, 502: false, 503: false} {
		if got := BadRequest(fmt.Errorf("model: %w", &httpError{status: status})); got != want {
			t.Errorf("BadRequest(HTTP %d) = %v, want %v", status, got, want)
		}
	}
	if BadRequest(nil) || BadRequest(errors.New("connection refused")) {
		t.Error("an error that isn't the server's answer was taken as a refused request")
	}
}
