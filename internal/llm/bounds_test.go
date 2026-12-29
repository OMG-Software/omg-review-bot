package llm

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/OMG-Software/omg-review-bot/internal/netguard"
)

var hi = Request{Messages: []Message{{Role: "user", Content: "Hi"}}}

// bodyServer answers every request with body.
func bodyServer(t *testing.T, status int, contentType, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Should-Retry", "false")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func clientFor(t *testing.T, provider, base string) Client {
	t.Helper()
	cfg := Config{Provider: provider, BaseURL: base, APIKey: "k", Model: "m"}
	if provider == "chatgpt" {
		cfg.Tokens = &tokens{}
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// call makes one of a client's calls.
func call(c Client, what string) error {
	var err error
	switch what {
	case "chat":
		_, err = c.Chat(context.Background(), hi)
	case "models":
		_, err = c.Models(context.Background())
	case "limits":
		_, err = c.(LimitReader).Limits(context.Background())
	}
	return err
}

// allocated is how much memory f allocated in all, in MB: the heap can't
// have grown by more.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) >> 20
}

// claudeSSE is a stream of events given as JSON, each named by its type.
func claudeSSE(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		var t struct{ Type string }
		_ = json.Unmarshal([]byte(e), &t)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", t.Type, e)
	}
	return b.String()
}

// TestAnswersWithTooManyValues: an answer whose text is of modest size but
// that would decode into far more memory is refused by every client.
func TestAnswersWithTooManyValues(t *testing.T) {
	const n = 300_000
	zeros := strings.Repeat("0,", n) + "0"
	objects := strings.Repeat("{},", n) + "{}"
	var keys strings.Builder
	for i := range n {
		fmt.Fprintf(&keys, `"k%d":0,`, i)
	}
	fields := "{" + keys.String() + `"id":"m"}`
	const start = `{"type":"message_start","message":{"content":[]}}`
	const stream, js = "text/event-stream", "application/json"
	for _, c := range []struct {
		name, provider, what, contentType, body string
	}{
		{"Claude, content in the first event", "anthropic", "chat", stream, claudeSSE(`{"type":"message_start","message":{"content":[` + zeros + `]}}`)},
		{"Claude, a list for the message", "anthropic", "chat", stream, claudeSSE(`{"type":"message_start","message":[1]}`, `{"type":"message_delta","delta":{"3000000":1}}`)},
		{"Claude, a list in a block", "anthropic", "chat", stream, claudeSSE(start, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","input":{"a":[`+objects+`]}}}`)},
		{"Claude, list", "anthropic", "models", js, `{"data":[` + zeros + `]}`},
		{"Claude, list of objects", "anthropic", "models", js, `{"data":[` + objects + `]}`},
		{"Claude, limits", "anthropic", "limits", js, fields},
		{"OpenAI, choices", "openai", "chat", js, `{"choices":[` + objects + `]}`},
		{"OpenAI, tool calls", "openai", "chat", js, `{"choices":[{"message":{"tool_calls":[` + objects + `]}}]}`},
		{"OpenAI, some tool calls too many", "openai", "chat", js, `{"choices":[{"message":{"tool_calls":[` + strings.Repeat("{},", maxParts) + `{}]}}]}`},
		{"OpenAI, call arguments", "openai", "chat", js, `{"choices":[{"message":{"tool_calls":[{"function":{"name":"x","arguments":"{\"a\":[` + objects + `]}"}}]}}]}`},
		{"OpenAI, list", "openai", "models", js, `{"data":[` + objects + `]}`},
		{"OpenAI, limits", "openai", "limits", js, `{"data":[` + fields + `]}`},
		{"Ollama, tool calls", "ollama", "chat", js, `{"message":{"tool_calls":[` + objects + `]}}`},
		{"Ollama, list", "ollama", "models", js, `{"models":[` + objects + `]}`},
		{"Ollama, limits", "ollama", "limits", js, `{"model_info":` + fields + `}`},
		{"ChatGPT, list", "chatgpt", "models", js, `{"models":[` + objects + `]}`},
		{"ChatGPT, output", "chatgpt", "chat", stream, claudeSSE(`{"type":"response.completed","response":{"output":[` + objects + `]}}`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := clientFor(t, c.provider, bodyServer(t, 200, c.contentType, c.body).URL)
			var err error
			mb := allocated(func() { err = call(cl, c.what) })
			if err == nil {
				t.Error("the answer was accepted")
			}
			if got := PublicReason(err); got != "returned an unusable answer" {
				t.Errorf("PublicReason(%.200v) = %q", err, got)
			}
			if mb > 40 {
				t.Errorf("%d kB of answer took %d MB", len(c.body)>>10, mb)
			}
		})
	}
}

// TestClaudeEventsAreOnlyRead: what the bot doesn't read of an event costs
// nothing, whatever it holds, and an error is read the same way.
func TestClaudeEventsAreOnlyRead(t *testing.T) {
	const n = 300_000
	list := "[" + strings.Repeat("0,", n) + "0]"
	ok := []string{
		`{"type":"message_start","message":{"content":[],"3000000":1,"usage":{"input_tokens":5,"3000000":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","3000000":1},"usage":{"output_tokens":2,"3000000":1}}`,
		`{"type":"message_stop"}`}
	c := clientFor(t, "anthropic", bodyServer(t, 200, "text/event-stream", claudeSSE(ok...)).URL)
	var resp *Response
	var err error
	if mb := allocated(func() { resp, err = c.Chat(context.Background(), hi) }); err != nil || resp.Content != "OK" || resp.PromptTokens != 5 || resp.CompletionTokens != 2 || mb > 10 {
		t.Errorf("answer = %+v, %v, with %d MB", resp, err, mb)
	}

	details := `{"type":"error","error":{"type":"overloaded_error","message":"busy","details":{"unsupported":` + list + `}}}`
	for name, srv := range map[string]*httptest.Server{
		"status": bodyServer(t, 529, "application/json", details),
		"event":  bodyServer(t, 200, "text/event-stream", claudeSSE(details)),
	} {
		c := clientFor(t, "anthropic", srv.URL)
		if mb := allocated(func() { _, err = c.Chat(context.Background(), hi) }); err == nil || mb > 20 {
			t.Errorf("error %s with a long list = %.200v, with %d MB", name, err, mb)
		}
	}
	for _, status := range []int{200, 529} {
		body := `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`
		if status == 200 {
			body = claudeSSE(body)
		}
		err := call(clientFor(t, "anthropic", bodyServer(t, status, "text/event-stream", body).URL), "chat")
		if err == nil || !strings.Contains(err.Error(), "HTTP 529: overloaded_error: busy") {
			t.Errorf("overloaded, sent with status %d = %v", status, err)
		}
	}
	err = call(clientFor(t, "anthropic", bodyServer(t, 200, "text/event-stream", claudeSSE(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)).URL), "chat")
	if !errors.Is(err, ErrRateLimited) {
		t.Errorf("rate limit in the stream = %v, want ErrRateLimited", err)
	}
	err = call(clientFor(t, "anthropic", bodyServer(t, 502, "text/html", "<h1>Bad gateway</h1>").URL), "chat")
	if err == nil || !strings.Contains(err.Error(), "Bad gateway") {
		t.Errorf("a proxy's page = %v, want it shown", err)
	}
}

// TestClaudeAnswerIsBounded: neither the number of an answer's blocks nor
// the text that its many small events add up to is without a limit.
func TestClaudeAnswerIsBounded(t *testing.T) {
	const start = `{"type":"message_start","message":{"content":[]}}`
	var blocks []string
	for i := range maxParts + 1 {
		blocks = append(blocks, fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, i))
	}
	delta := `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + strings.Repeat("x", 1<<20) + `"}}`
	text := []string{start, blocks[0]}
	for range maxAnswerText>>20 + 1 {
		text = append(text, delta)
	}
	for name, body := range map[string]string{
		"blocks": claudeSSE(append([]string{start}, blocks...)...),
		"text":   claudeSSE(text...),
	} {
		c := clientFor(t, "anthropic", bodyServer(t, 200, "text/event-stream", body).URL)
		if _, err := c.Chat(context.Background(), hi); PublicReason(err) != "returned an unusable answer" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestAnswerSizeCountsUnpacked: the size limits count the bytes read after
// unpacking, for every answer, a refusal's body included.
func TestAnswerSizeCountsUnpacked(t *testing.T) {
	serve := func(status, mb int, line string) *httptest.Server {
		chunk := strings.Repeat(line, (1<<20)/len(line))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("X-Should-Retry", "false")
			w.WriteHeader(status)
			z, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
			for range mb {
				if _, err := io.WriteString(z, chunk); err != nil {
					return
				}
			}
			_ = z.Close()
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	document, stream, refusal := serve(200, maxJSON>>20+1, " "), serve(200, maxStream>>20+1, ": "+strings.Repeat("x", 1021)+"\n"), serve(400, maxErrorBody>>20+8, " ")
	for _, p := range []string{"anthropic", "openai", "ollama", "chatgpt"} {
		if err := call(clientFor(t, p, document.URL), "models"); err == nil || !strings.Contains(err.Error(), "larger than 32 MB") {
			t.Errorf("%s: a model list past the limit = %v", p, err)
		}
		if p == "anthropic" || p == "chatgpt" {
			if err := call(clientFor(t, p, stream.URL), "chat"); err == nil || !strings.Contains(err.Error(), "larger than 64 MB") {
				t.Errorf("%s: a stream past the limit = %v", p, err)
			}
		}
		var err error
		c := clientFor(t, p, refusal.URL)
		if mb := allocated(func() { err = call(c, "chat") }); err == nil || !strings.Contains(err.Error(), "HTTP 400") || mb > 24 {
			t.Errorf("%s: a long refusal = %v, with %d MB", p, err, mb)
		}
	}
}

// TestClaudeModelPages: a model list's pages are followed, and a list that
// never ends is given up.
func TestClaudeModelPages(t *testing.T) {
	var asked atomic.Int32
	last := int32(12)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := asked.Add(1)
		if want := fmt.Sprintf("m%03d", n-1); n > 1 && r.URL.Query().Get("after_id") != want {
			t.Errorf("page %d asked for after %q, want %q", n, r.URL.Query().Get("after_id"), want)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":[{"id":"m%03d"}],"has_more":%v,"last_id":"m%03d"}`, n, n != last, n)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, "anthropic", srv.URL)
	ms, err := c.Models(context.Background())
	if err != nil || len(ms) != 12 || ms[11] != "m012" {
		t.Errorf("models = %v, %v", ms, err)
	}
	last = -1
	asked.Store(0)
	if _, err := c.Models(context.Background()); err == nil || asked.Load() != maxModelPages {
		t.Errorf("endless list = %v after %d pages", err, asked.Load())
	}
}

// TestLongModelList: a catalog of several thousand models with many fields
// each, as some hosted servers have, is within the limits.
func TestLongModelList(t *testing.T) {
	var extra strings.Builder
	for i := range 60 {
		fmt.Fprintf(&extra, `,"field_%d":["a",{"b":1}]`, i)
	}
	var b strings.Builder
	b.WriteString(`{"data":[{"id":"m","context_length":8000,"top_provider":{"max_completion_tokens":4000}}`)
	for i := range 3000 {
		fmt.Fprintf(&b, `,{"id":"m%d","context_length":9000%s}`, i, extra.String())
	}
	b.WriteString("]}")
	c := clientFor(t, "openai", bodyServer(t, 200, "application/json", b.String()).URL)
	if ms, err := c.Models(context.Background()); err != nil || len(ms) != 3001 {
		t.Errorf("%d models, %v", len(ms), err)
	}
	if l, err := c.(LimitReader).Limits(context.Background()); err != nil || l != (Limits{Context: 8000, Output: 4000}) {
		t.Errorf("limits = %+v, %v", l, err)
	}
}

func TestJSONLimits(t *testing.T) {
	l := jsonLimits{items: 3, keys: 2, values: 8}
	for in, ok := range map[string]bool{
		`[1,2,3]`:                           true,
		`[1,2,3,4]`:                         false,
		`{"a":1,"b":[1,2,3]}`:               true,
		`{"a":1,"b":2,"c":3}`:               false,
		`["1,2,3,4,5,[[[","\",[,,,,\\",""]`: true, // punctuation in strings
		`[[1,2],[1],[1]]`:                   true,
		`[[1,2,3],[1,2,3]]`:                 false, // 9 values
		strings.Repeat("[", 7):              true,
		`"unfinished \`:                     true, // the decoder refuses it
		`]]}},`:                             true,
	} {
		if err := l.check([]byte(in)); (err == nil) != ok {
			t.Errorf("check(%s) = %v, want ok=%v", in, err, ok)
		}
	}
	deep := strings.Repeat("[", maxDepth) + strings.Repeat("]", maxDepth)
	if err := docLimits.check([]byte(deep)); err != nil {
		t.Errorf("at the depth limit: %v", err)
	}
	if docLimits.check([]byte("["+deep+"]")) == nil {
		t.Error("past the depth limit: accepted")
	}
}

// TestDecodeRequiredBoundsItems: an answer with more findings than any
// review has is refused before it's decoded; a long one isn't.
func TestDecodeRequiredBoundsItems(t *testing.T) {
	type answer struct {
		Summary  string `json:"summary"`
		Comments []struct {
			Path, Title, Body, Suggestion string
			Line                          int
		} `json:"comments"`
	}
	in := func(n int) string {
		return `Here: {"summary":"s","comments":[` + strings.Repeat(`{"path":"a.go","line":1},`, n) + `{}]} {"summary":"other","comments":[]}`
	}
	var a answer
	if err := DecodeRequired(in(999), []string{"summary", "comments"}, &a); err != nil || len(a.Comments) != 1000 {
		t.Errorf("1000 comments: %d, %v", len(a.Comments), err)
	}
	a = answer{}
	if err := DecodeRequired(in(300_000), []string{"summary", "comments"}, &a); err == nil || a.Comments != nil || a.Summary != "" {
		t.Errorf("300,001 comments: %d, summary %q, %v", len(a.Comments), a.Summary, err)
	}
}

// TestTokenCountsAreClamped: a server's counts are stored and added up, so
// ones no model could have don't get past the client.
func TestTokenCountsAreClamped(t *testing.T) {
	for _, c := range []struct {
		in, out         string
		wantIn, wantOut int
	}{
		{"12", "3", 12, 3},
		{"-5", "-1e300", 0, 0},
		{"9e18", "1e999", maxTokenCount, maxTokenCount},
		{`"12"`, "null", 0, 0},
	} {
		for provider, body := range map[string]string{
			"openai":    `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":%s,"completion_tokens":%s}}`,
			"ollama":    `{"message":{"content":"x"},"prompt_eval_count":%s,"eval_count":%s}`,
			"chatgpt":   "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":%s,\"output_tokens\":%s}}}\n\n",
			"anthropic": "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":%s,\"output_tokens\":%s}}}\n\n" + claudeSSE(`{"type":"message_stop"}`),
		} {
			srv := bodyServer(t, 200, "text/event-stream", fmt.Sprintf(body, c.in, c.out))
			resp, err := clientFor(t, provider, srv.URL).Chat(context.Background(), hi)
			if err != nil || resp.PromptTokens != c.wantIn || resp.CompletionTokens != c.wantOut {
				t.Errorf("%s: %s and %s tokens = %+v, %v", provider, c.in, c.out, resp, err)
			}
		}
	}
	srv := bodyServer(t, 200, "application/json", `{"data":[{"id":"m","context_length":1e300}]}`)
	if l, err := clientFor(t, "openai", srv.URL).(LimitReader).Limits(context.Background()); err != nil || l.Context != maxTokenCount {
		t.Errorf("limits = %+v, %v", l, err)
	}
}

// An answer of null has no limits in it.
func TestClaudeLimitsNull(t *testing.T) {
	c := clientFor(t, "anthropic", bodyServer(t, 200, "application/json", "null").URL)
	if _, err := c.(LimitReader).Limits(context.Background()); !errors.Is(err, errNoLimits) {
		t.Errorf("limits = %v, want errNoLimits", err)
	}
}

// TestClaudeLongRetryAfter: a rate limit, or a wait too long to hold a
// review slot for, goes back to the caller at once; a short one is retried.
func TestClaudeLongRetryAfter(t *testing.T) {
	for _, c := range []struct {
		status     int
		retryAfter string
		requests   int32
	}{
		{429, "3600", 1}, {429, "1", 1}, {503, "3600", 1}, {503, "Fri, 01 Jan 2100 00:00:00 GMT", 1}, {503, "0", 3},
	} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.Header().Set("Retry-After", c.retryAfter)
			w.Header().Set("Retry-After-Ms", "3600000")
			if c.status == 429 {
				w.Header().Set("X-Should-Retry", "true")
			}
			w.WriteHeader(c.status)
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := clientFor(t, "anthropic", srv.URL).Chat(ctx, hi)
		cancel()
		srv.Close()
		var he *httpError
		if !errors.As(err, &he) || he.status != c.status || n.Load() != c.requests {
			t.Errorf("%d, Retry-After %s: %v after %d requests, want %d", c.status, c.retryAfter, err, n.Load(), c.requests)
		}
		if reset, _, ok := RateLimit(err); ok != (c.status == 429) || ok && c.retryAfter == "3600" && !near(reset, time.Now().Add(time.Hour)) {
			t.Errorf("%d, Retry-After %s: RateLimit = %v, %v", c.status, c.retryAfter, reset, ok)
		}
	}
}

// TestClaudeTurnIsWhatTheSDKSends: the turn sent back in a tool conversation
// is the same as one the SDK puts together from the same events.
func TestClaudeTurnIsWhatTheSDKSends(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me "}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"see <a>."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"ZGF0YQ=="}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Reading."}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{},"caller":{"type":"direct"}}}`,
		`{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":""}}`,
		`{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"path\": "}}`,
		`{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}`,
		`{"type":"content_block_stop","index":3}`,
		`{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"toolu_2","name":"list","input":{}}}`,
		`{"type":"content_block_stop","index":4}`,
		`{"type":"content_block_start","index":5,"content_block":{"type":"tool_use","id":"toolu_3","name":"cut","input":{}}}`,
		`{"type":"content_block_delta","index":5,"delta":{"type":"input_json_delta","partial_json":"{\"path"}}`,
		`{"type":"content_block_stop","index":5}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":9}}`,
		`{"type":"message_stop"}`,
	}
	var msg anthropic.Message
	for _, e := range events {
		var ev anthropic.MessageStreamEventUnion
		if err := json.Unmarshal([]byte(e), &ev); err != nil {
			t.Fatal(err)
		}
		if err := msg.Accumulate(ev); err != nil {
			t.Fatal(err)
		}
	}
	want, err := json.Marshal(msg.ToParam())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := clientFor(t, "anthropic", bodyServer(t, 200, "text/event-stream", claudeSSE(events...)).URL).Chat(context.Background(), hi)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(resp.Native.(anthropicTurn).param)
	if err != nil || string(got) != string(want) {
		t.Errorf("turn = %s, %v\nwant   %s", got, err, want)
	}
	if len(resp.ToolCalls) != 3 || resp.ToolCalls[0].Arguments != `{"path": "a.go"}` || resp.ToolCalls[1].Arguments != "{}" || resp.ToolCalls[2].Arguments != "{}" {
		t.Errorf("tool calls = %+v", resp.ToolCalls)
	}
}

func TestReadSSE(t *testing.T) {
	long := strings.Repeat("x", 200<<10) // more than the reader's buffer
	in := ":\n: a comment\nevent: a\r\ndata: 1\r\ndata:2\r\n\r\nevent: none\n\ndata: " + long + "\n:\n\ndata: last"
	var got []string
	done, err := readSSE(strings.NewReader(in), 1<<20, func(name, data string) (bool, error) {
		got = append(got, name+"|"+data)
		return false, nil
	})
	if want := []string{"a|1\n2", "|" + long, "|last"}; err != nil || done || strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("%d events, done %v, %v", len(got), done, err)
	}
	for _, in := range []string{"data: " + long, strings.Repeat("data: "+long[:1000]+"\n", 200)} {
		if _, err := readSSE(strings.NewReader(in), 100<<10, func(_, _ string) (bool, error) { return false, nil }); err == nil {
			t.Error("an event past the limit was accepted")
		}
	}
}

// TestNoUserInErrors: a base URL saved with a user name and password still
// works, but no error shows either.
func TestNoUserInErrors(t *testing.T) {
	const user, pw = "svcuser", "hunter2"
	noUser := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: no error", what)
		} else if s := err.Error(); strings.Contains(s, user) || strings.Contains(s, pw) {
			t.Errorf("%s: the error shows the user name or password: %s", what, s)
		}
	}
	with := func(u string) string { return strings.Replace(u, "://", "://"+user+":"+pw+"@", 1) }
	auth := make(chan string, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, _ := r.BasicAuth()
		auth <- u + ":" + p
		if r.Method == http.MethodPost {
			w.Header().Set("X-Should-Retry", "false")
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "not json")
	}))
	t.Cleanup(srv.Close)
	for _, p := range []string{"openai", "ollama", "anthropic"} {
		c, err := New(Config{Provider: p, BaseURL: with(srv.URL) + "/v1", Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		noUser(p+" chat", call(c, "chat"))
		if a := <-auth; a != user+":"+pw {
			t.Errorf("%s: the server was sent %q", p, a)
		}
		noUser(p+" models", call(c, "models"))
		<-auth
	}
	gone := httptest.NewServer(nil)
	gone.Close()
	c, err := New(Config{Provider: "openai", BaseURL: with(gone.URL), Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	noUser("refused connection", call(c, "chat"))
	for _, bad := range []string{"https://svcuser:hunter2@api.example.com/v1", "https://svcuser:hunter2@bad host/v1", "https://svcuser:hun/ter2hunter2@api.example.com", "svcuser:hunter2@api.example.com"} {
		_, err := New(Config{Provider: "openai", BaseURL: bad, Model: "m", PublicOnly: true})
		noUser(bad, err)
	}
}

func TestPublicReason(t *testing.T) {
	dial := &url.Error{Op: "Post", URL: "https://llm.example/v1", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}
	slow := &url.Error{Op: "Post", URL: "https://llm.example/v1", Err: context.DeadlineExceeded}
	for _, c := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{newHTTPError("POST", "https://llm.example/v1", 500, "gpu-3 is out of memory", nil), "HTTP 500"},
		{newHTTPError("POST", "https://llm.example/v1", 429, "slow down", nil), "HTTP 429"},
		{ErrRateLimited, "its usage limit is reached"},
		{dial, "could not reach the server"},
		{slow, "timed out"},
		{context.Canceled, "the request was stopped"},
		{fmt.Errorf("%w: 10.0.0.1", netguard.ErrNotPublic), "could not reach the server"},
		{fmt.Errorf("%w (cyber)", ErrRefused), "it declined to answer"},
		{ErrReasoningExhausted, "it used all its output tokens on reasoning"},
		{DecodeJSON("no JSON", nil), "returned an unusable answer"},
		{fmt.Errorf("read the answer: %w", io.ErrUnexpectedEOF), "the answer was cut off"},
		{errors.New("something at llm.example"), "the request failed"},
	} {
		if c.err != nil {
			c.err = fmt.Errorf("model at llm.example: %w", c.err)
		}
		if got := PublicReason(c.err); got != c.want {
			t.Errorf("PublicReason(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
