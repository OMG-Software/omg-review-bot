package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/OMG-Software/omg-review-bot/internal/llm"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
)

// ollamaCap is an Ollama server that refuses a request for more than max
// output tokens (num_predict), in Ollama's words, and records each cap asked.
type ollamaCap struct {
	max   int
	fixed bool // names a maximum of max whatever was asked, even if it's not lower
	mu    sync.Mutex
	seen  []int
}

func (o *ollamaCap) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Options struct {
				NumPredict int `json:"num_predict"`
			} `json:"options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		o.mu.Lock()
		o.seen = append(o.seen, body.Options.NumPredict)
		o.mu.Unlock()
		if body.Options.NumPredict > o.max || o.fixed {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":"max_tokens (%d) exceeds model's maximum output tokens (%d) for model m"}`, body.Options.NumPredict, o.max)
			return
		}
		fmt.Fprint(w, `{"message":{"content":"ok"},"done":true}`)
	})
}

func (o *ollamaCap) caps() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return fmt.Sprint(o.seen)
}

// clampUse is a model of cfg's size at srv, with the warnings it gives collected.
func clampUse(t *testing.T, srv *httptest.Server, clamps *outputClamps, warns *[]string, configured int) tuned {
	t.Helper()
	cfg := settings.NewLLM()
	cfg.ID, cfg.Name, cfg.Provider, cfg.BaseURL = "m1", "beam", "ollama-cloud", srv.URL
	cfg.Model, cfg.MaxOutputTokens = "beam:cloud", configured
	lc, err := llm.New(llm.Config{Provider: cfg.Provider, BaseURL: cfg.BaseURL, Model: cfg.Model})
	if err != nil {
		t.Fatal(err)
	}
	return tuned{modelUse{cfg: cfg, lc: lc, clamps: clamps, warn: func(label string, configured, limit int) {
		*warns = append(*warns, fmt.Sprintf("%s %d %d", label, configured, limit))
	}}}
}

func TestOutputCapRefusalIsRetriedOnceAndRemembered(t *testing.T) {
	o := &ollamaCap{max: 131072}
	srv := httptest.NewServer(o.handler(t))
	t.Cleanup(srv.Close)
	var clamps outputClamps
	var warns []string
	u := clampUse(t, srv, &clamps, &warns, 131073)
	for i := 0; i < 2; i++ {
		if resp, err := u.Chat(context.Background(), llm.Request{}); err != nil || resp.Content != "ok" {
			t.Fatalf("call %d: %v, %v", i, resp, err)
		}
	}
	// One refused request and its retry, then the remembered cap at once.
	if got := o.caps(); got != "[131073 131072 131072]" {
		t.Errorf("caps sent = %s, want [131073 131072 131072]", got)
	}
	if len(warns) != 1 || warns[0] != "beam 131073 131072" {
		t.Errorf("warnings = %q, want one for beam", warns)
	}
	// Another client of the same configuration keeps the clamp, and says nothing.
	o2 := &ollamaCap{max: 131072}
	srv2 := httptest.NewServer(o2.handler(t))
	t.Cleanup(srv2.Close)
	u2 := clampUse(t, srv2, &clamps, &warns, 131073)
	if _, err := u2.Chat(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	if got := o2.caps(); got != "[131072]" || len(warns) != 1 {
		t.Errorf("later client sent %s with %d warnings, want [131072] and 1", got, len(warns))
	}
}

func TestOutputCapRefusalIsNotRetriedTwice(t *testing.T) {
	o := &ollamaCap{max: 500, fixed: true} // refuses even 500
	srv := httptest.NewServer(o.handler(t))
	t.Cleanup(srv.Close)
	var warns []string
	u := clampUse(t, srv, &outputClamps{}, &warns, 1000)
	if _, err := u.Chat(context.Background(), llm.Request{}); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("err = %v, want the second refusal", err)
	}
	if got := o.caps(); got != "[1000 500]" {
		t.Errorf("caps sent = %s, want [1000 500]", got)
	}
}

func TestOutputCapNeedsNoRetryWhenLowEnough(t *testing.T) {
	o := &ollamaCap{max: 8192}
	srv := httptest.NewServer(o.handler(t))
	t.Cleanup(srv.Close)
	var warns []string
	u := clampUse(t, srv, &outputClamps{}, &warns, 4096)
	if _, err := u.Chat(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	if got := o.caps(); got != "[4096]" || len(warns) != 0 {
		t.Errorf("caps sent %s, warnings %q; want [4096] and none", got, warns)
	}
}
