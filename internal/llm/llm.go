// Package llm talks to local or hosted chat models: LM Studio, OpenRouter,
// OpenAI's API (and any OpenAI-compatible server) via /v1/chat/completions;
// Ollama (local or cloud) via its native /api/chat so the context window
// (num_ctx) can be set; Anthropic's Messages API through its SDK; and a
// ChatGPT plan through OpenAI's Responses API with a sign-in's tokens.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/netguard"
	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// ToolCalls are the calls an assistant message made (see Response).
	ToolCalls []ToolCall `json:"-"`
	// ToolCallID and ToolName say which call a "tool" message answers.
	ToolCallID string `json:"-"`
	ToolName   string `json:"-"`
	// Reasoning is the reasoning an assistant message with tool calls came
	// with, sent back on the next request (some servers require it).
	Reasoning string `json:"-"`
	// Native is the assistant turn as its client had it (Response.Native):
	// sent back instead of the fields above to the same kind of server, so
	// what they can't hold (Anthropic's signed thinking) isn't lost. Other
	// clients ignore it.
	Native any `json:"-"`
}

// Tool is a function the model may call. Parameters is its JSON schema.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// ToolCall is one call the model asked for. Arguments is a JSON object.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

type Request struct {
	Messages    []Message
	Schema      map[string]any // when set (and structured output is on), constrain output to this JSON schema
	SchemaName  string
	Tools       []Tool // offered to the model; its calls come back in Response.ToolCalls
	Temperature float64
	MaxTokens   int
	// HasFallback says the caller has another way to ask if this request is
	// refused (see BadRequest): a failover then returns the refusal, rather
	// than take it for a failure of the model and go on to the next.
	HasFallback bool
}

type Response struct {
	Content          string
	ToolCalls        []ToolCall
	Reasoning        string // reasoning the server returned apart from Content
	PromptTokens     int
	CompletionTokens int
	Truncated        bool // the model hit its output token limit
	Duration         time.Duration
	// Native is the answer in its client's own form, if it keeps one: put
	// it in the assistant Message that records this answer.
	Native any
}

// ErrRefused means the model declined to answer (a safety refusal). The
// request isn't at fault, so a failover tries the next model.
var ErrRefused = errors.New("the model declined to answer")

// TokenSource gives a client a bearer token that expires (a ChatGPT
// sign-in's). refused is a token the server just refused ("" if none): the
// one returned is another, renewed if no other call has renewed it yet.
//
// A TokenSource must be comparable, and equal only to another for the same
// sign-in: a tool turn's encrypted reasoning goes back only to the sign-in
// that wrote it.
type TokenSource interface {
	Token(ctx context.Context, refused string) (string, error)
}

// ErrToolsUnsupported means the server or model refused a request because it
// offered tools. The caller can ask again without them.
var ErrToolsUnsupported = errors.New("the model or server does not support tool calls")

// toolsRefused wraps err as ErrToolsUnsupported when a request that offered
// tools was rejected as a bad request that mentions them.
func toolsRefused(req Request, err error) error {
	var he *httpError
	// Rate limits, sign-in, timeouts and a missing model or endpoint are
	// ordinary failures, whatever the message says (a model may be named
	// "...tool..."). The words are matched broadly otherwise: some refusals
	// name no rejection ("auto" tool choice requires --enable-auto-tool-choice),
	// and a wrong match costs only one retry without tools on this model,
	// after which a real error fails over as usual.
	if len(req.Tools) > 0 && errors.As(err, &he) && he.status >= 400 && he.status < 500 &&
		he.status != http.StatusUnauthorized && he.status != http.StatusForbidden &&
		he.status != http.StatusNotFound &&
		he.status != http.StatusRequestTimeout && he.status != http.StatusTooManyRequests &&
		mentionsTools(he.body) {
		return fmt.Errorf("%w: %v", ErrToolsUnsupported, err)
	}
	return err
}

// toolWords are how servers name tools when they refuse them ("does not
// support tools", "function calling is not supported", "functions are not
// enabled for this model").
var toolWords = regexp.MustCompile(`(?i)\btools?\b|tool_calls?|tool_choice|function[ _-]?call|\bfunctions\b`)

func mentionsTools(body string) bool { return toolWords.MatchString(body) }

type httpError struct {
	method, url string
	status      int
	body        string
	// reset is when a 429's limit lifts, if the answer said (see RateLimit).
	reset time.Time
	// outputMax is the model's maximum output tokens, when a 400 refused the
	// request's cap and named it (see OutputLimit). It is read from the whole
	// body, before body is shortened for the message.
	outputMax int
}

// newHTTPError is a refused answer: its message bounded, its output maximum
// and reset read from the whole of it first. h may be nil.
func newHTTPError(method, u string, status int, body string, h http.Header) *httpError {
	body = strings.TrimSpace(body)
	he := &httpError{method: method, url: u, status: status, body: textutil.Truncate(body, 500)}
	if status == http.StatusBadRequest {
		he.outputMax, _ = outputLimitIn(body)
	}
	if h != nil {
		he.reset = resetFrom(h, time.Now())
	}
	return he
}

func (e *httpError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.method, e.url, e.status, e.body)
}

func toolDefs(tools []Tool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		out = append(out, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Description, "parameters": t.Parameters,
		}})
	}
	return out
}

// rawArgs reads a call's arguments, which servers send either as a JSON
// object or as a string holding one.
// None at all (missing, null or "") is an empty object, as for a tool
// without parameters.
func rawArgs(r json.RawMessage) string {
	s := strings.TrimSpace(string(r))
	var inner string
	if json.Unmarshal(r, &inner) == nil {
		s = strings.TrimSpace(inner)
	}
	if s == "" || s == "null" {
		return "{}"
	}
	return s
}

// argsObject is a call's arguments as a JSON value to send back. Arguments
// that aren't a JSON object are sent as an empty one.
func argsObject(s string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &m) != nil || m == nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}

type Config struct {
	Provider      string
	BaseURL       string
	APIKey        string
	Model         string
	ContextTokens int
	Structured    bool
	Timeout       time.Duration
	// PublicOnly limits the client to https and public addresses, checked
	// when connecting: for servers an organization chose (its own models),
	// which mustn't reach the bot's own machine or network. No proxy is used,
	// since the check has to see the server's own address.
	PublicOnly bool
	// Tokens authorizes a "chatgpt" client in place of APIKey.
	Tokens TokenSource
}

// appName names the bot to hosted APIs that show which app made a request.
const appName = "OMG Review Bot"

type Client interface {
	Chat(ctx context.Context, req Request) (*Response, error)
	Models(ctx context.Context) ([]string, error)
}

func New(cfg Config) (Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("LLM base URL is not set")
	}
	bu, err := url.ParseRequestURI(base)
	if err != nil || bu.Host == "" || (bu.Scheme != "http" && bu.Scheme != "https") {
		return nil, fmt.Errorf("LLM base URL %q is not a valid http(s) URL", netguard.WithoutUser(base))
	}
	if cfg.PublicOnly {
		if err := netguard.CheckURL(base); err != nil {
			return nil, err
		}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Minute
	}
	// From here on the address has no user name or password in it, so no
	// error can show one. New addresses can't have them, but ones saved
	// earlier may, and still work.
	rt := &transport{base: http.DefaultTransport}
	if rt.basic = splitUser(bu); rt.basic != "" {
		base = strings.TrimRight(bu.String(), "/")
	}
	// Prompts carry the PR's code and the API key, so they go only to the
	// configured server: a redirect elsewhere is refused (Go would otherwise
	// resend the body on a 307/308).
	hc := &http.Client{Transport: rt, Timeout: cfg.Timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("stopped after 5 redirects")
		}
		if !strings.EqualFold(req.URL.Scheme, bu.Scheme) || !strings.EqualFold(req.URL.Host, bu.Host) {
			return fmt.Errorf("refusing redirect to %s: not the configured LLM server", req.URL.Host)
		}
		return nil
	}}
	if cfg.PublicOnly {
		rt.base = &http.Transport{
			DialContext:           netguard.Dialer(),
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          10,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
			// The default is 10 MB, which as many short headers takes far more.
			MaxResponseHeaderBytes: 1 << 20,
		}
	}
	switch cfg.Provider {
	case "ollama", "ollama-cloud":
		base = strings.TrimSuffix(strings.TrimSuffix(base, "/v1"), "/api")
		return &ollama{cfg: cfg, base: base, hc: hc}, nil
	case "anthropic":
		return newAnthropic(cfg, base, hc), nil
	case "chatgpt":
		if cfg.Tokens == nil {
			return nil, errors.New("the model isn't signed in to ChatGPT: save it, then press \"Sign in with ChatGPT\" on it")
		}
		return &responses{cfg: cfg, base: base, hc: hc}, nil
	default:
		return &openAI{cfg: cfg, base: base, hc: hc}, nil
	}
}

// answerBounds bound a JSON answer: its size and its shape.
type answerBounds struct {
	size int64
	jsonLimits
}

// doJSON sends in (if not nil) as JSON with the headers h and decodes the
// answer, which must be within the bounds b, into out (if not nil). An answer
// that isn't 2xx is an *httpError.
func doJSON(ctx context.Context, hc *http.Client, b answerBounds, method, u string, h http.Header, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return newHTTPError(method, u, resp.StatusCode, string(readErrorBody(resp.Body)), resp.Header)
	}
	data, err := readLimited(resp.Body, b.size)
	if err != nil {
		return err
	}
	if out != nil {
		if err := b.decode(data, out); err != nil {
			return fmt.Errorf("decode response from %s: %w", u, err)
		}
	}
	return nil
}

// ---------- OpenAI-compatible (LM Studio, vLLM, llama.cpp server, ...) ----------

type openAI struct {
	cfg  Config
	base string
	hc   *http.Client
	// noTemp: the model refused a temperature, so none is sent again.
	noTemp atomic.Bool
}

// headers are the headers of every request to the server.
func (o *openAI) headers() http.Header {
	h := http.Header{}
	if o.cfg.APIKey != "" {
		h.Set("Authorization", "Bearer "+o.cfg.APIKey)
	}
	if o.cfg.Provider == "openrouter" {
		h.Set("X-Title", appName) // how OpenRouter's activity names the app
	}
	return h
}

func (o *openAI) do(ctx context.Context, method, u string, in, out any) error {
	return doJSON(ctx, o.hc, answerBounds{o.cfg.jsonLimit(), docLimits}, method, u, o.headers(), in, out)
}

// list is do for a GET of a model list.
func (o *openAI) list(ctx context.Context, u string, out any) error {
	return doJSON(ctx, o.hc, answerBounds{o.cfg.jsonLimit(), listLimits}, http.MethodGet, u, o.headers(), nil, out)
}

// temperatureWords are how a server names the temperature when it refuses
// one (OpenAI's reasoning models take only their default).
var temperatureWords = regexp.MustCompile(`(?i)\btemperature\b`)

// temperatureRefused reports whether err is a bad request about the
// temperature.
func temperatureRefused(err error) bool {
	var he *httpError
	return errors.As(err, &he) && he.status == http.StatusBadRequest && temperatureWords.MatchString(he.body)
}

func (o *openAI) Chat(ctx context.Context, req Request) (*Response, error) {
	if o.cfg.Model == "" {
		return nil, errors.New("no model selected")
	}
	body := map[string]any{
		"model":    o.cfg.Model,
		"messages": openAIMessages(req.Messages, o.source()),
		"stream":   false,
	}
	if !o.noTemp.Load() {
		body["temperature"] = req.Temperature
	}
	if req.MaxTokens > 0 {
		// OpenAI's own API takes the output cap only by this name (its
		// reasoning models refuse max_tokens); other servers know the old one.
		if o.cfg.Provider == "openai-api" {
			body["max_completion_tokens"] = req.MaxTokens
		} else {
			body["max_tokens"] = req.MaxTokens
		}
	}
	if len(req.Tools) > 0 {
		body["tools"] = toolDefs(req.Tools)
	}
	if req.Schema != nil && o.cfg.Structured {
		name := req.SchemaName
		if name == "" {
			name = "response"
		}
		body["response_format"] = map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": name, "strict": true, "schema": req.Schema},
		}
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"` // OpenRouter's name for it
				// OpenRouter's reasoning as the model gave it (signed or
				// encrypted, for some), to send back with the tool results.
				ReasoningDetails json.RawMessage `json:"reasoning_details"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     tokenCount `json:"prompt_tokens"`
			CompletionTokens tokenCount `json:"completion_tokens"`
			Details          struct {
				ReasoningTokens tokenCount `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	start := time.Now()
	err := o.do(ctx, http.MethodPost, o.base+"/chat/completions", body, &out)
	if _, sent := body["temperature"]; sent && temperatureRefused(err) {
		o.noTemp.Store(true)
		delete(body, "temperature")
		err = o.do(ctx, http.MethodPost, o.base+"/chat/completions", body, &out)
	}
	if err != nil {
		return nil, toolsRefused(req, err)
	}
	if len(out.Choices) == 0 {
		return nil, badAnswer{errors.New("model returned no choices")}
	}
	c := out.Choices[0]
	if c.Message.ReasoningContent == "" {
		c.Message.ReasoningContent = c.Message.Reasoning
	}
	reasoned := c.Message.ReasoningContent
	if reasoned == "" && out.Usage.Details.ReasoningTokens > 0 {
		// OpenAI doesn't return its models' reasoning, only how much there was.
		reasoned = fmt.Sprintf("(%d reasoning tokens)", out.Usage.Details.ReasoningTokens)
	}
	var calls []ToolCall
	for _, tc := range c.Message.ToolCalls {
		var err error
		if calls, err = addCall(calls, tc.ID, tc.Function.Name, tc.Function.Arguments); err != nil {
			return nil, err
		}
	}
	if len(calls) == 0 {
		if err := reasoningExhausted(c.Message.Content, reasoned, c.FinishReason == "length", req.MaxTokens); err != nil {
			return nil, err
		}
	}
	resp := &Response{
		Content:          c.Message.Content,
		ToolCalls:        calls,
		Reasoning:        c.Message.ReasoningContent,
		PromptTokens:     int(out.Usage.PromptTokens),
		CompletionTokens: int(out.Usage.CompletionTokens),
		Truncated:        c.FinishReason == "length",
		Duration:         time.Since(start),
	}
	if len(calls) > 0 && hasJSONItems(c.Message.ReasoningDetails) {
		resp.Native = openAITurn{from: o.source(), details: c.Message.ReasoningDetails}
	}
	return resp, nil
}

// openAITurn is the structured reasoning an assistant turn with tool calls
// came with (OpenRouter's reasoning_details), sent back unchanged with the
// tool results, but only to the server and model that wrote it.
type openAITurn struct {
	from    string // its client's source
	details json.RawMessage
}

// source names the provider, server and model the client asks: a native
// turn goes back only to the same three (a model of the same name at
// another provider, in a failover, wouldn't know what to do with it).
func (o *openAI) source() string {
	return o.cfg.Provider + "\x00" + o.base + "\x00" + o.cfg.Model
}

// hasJSONItems reports whether raw is a JSON array with something in it.
func hasJSONItems(raw json.RawMessage) bool {
	var items []json.RawMessage
	return json.Unmarshal(raw, &items) == nil && len(items) > 0
}

// openAIMessages encodes messages for /v1/chat/completions to source (see
// openAI.source), with tool calls and their results in OpenAI's shape.
func openAIMessages(msgs []Message, source string) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		e := map[string]any{"role": m.Role, "content": m.Content}
		if len(m.ToolCalls) > 0 {
			var tcs []map[string]any
			for _, tc := range m.ToolCalls {
				tcs = append(tcs, map[string]any{"id": tc.ID, "type": "function",
					"function": map[string]any{"name": tc.Name, "arguments": string(argsObject(tc.Arguments))}})
			}
			e["tool_calls"] = tcs
			if t, ok := m.Native.(openAITurn); ok && t.from == source {
				e["reasoning_details"] = t.details
			} else if m.Reasoning != "" {
				e["reasoning_content"] = m.Reasoning
			}
		}
		if m.Role == "tool" {
			e["tool_call_id"] = m.ToolCallID
		}
		out = append(out, e)
	}
	return out
}

func (o *openAI) Models(ctx context.Context) ([]string, error) {
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := o.list(ctx, o.base+"/models", &out); err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range out.Data {
		ids = append(ids, m.ID)
	}
	sort.Strings(ids)
	return ids, nil
}

// ---------- Ollama native API (local and ollama.com) ----------

type ollama struct {
	cfg  Config
	base string
	hc   *http.Client
}

func (o *ollama) do(ctx context.Context, method, u string, l jsonLimits, in, out any) error {
	h := http.Header{}
	if o.cfg.APIKey != "" {
		h.Set("Authorization", "Bearer "+o.cfg.APIKey)
	}
	return doJSON(ctx, o.hc, answerBounds{o.cfg.jsonLimit(), l}, method, u, h, in, out)
}

func (o *ollama) Chat(ctx context.Context, req Request) (*Response, error) {
	if o.cfg.Model == "" {
		return nil, errors.New("no model selected")
	}
	opts := map[string]any{"temperature": req.Temperature}
	if req.MaxTokens > 0 {
		opts["num_predict"] = req.MaxTokens
	}
	// Ollama's default context is small and it silently drops the start of
	// longer prompts, so local models get an explicit window. Cloud models
	// manage their own context.
	if o.cfg.Provider != "ollama-cloud" && o.cfg.ContextTokens > 0 {
		opts["num_ctx"] = o.cfg.ContextTokens
	}
	body := map[string]any{
		"model":    o.cfg.Model,
		"messages": ollamaMessages(req.Messages),
		"stream":   false,
		"options":  opts,
	}
	if req.Schema != nil && o.cfg.Structured {
		body["format"] = req.Schema
	}
	if len(req.Tools) > 0 {
		body["tools"] = toolDefs(req.Tools)
	}
	var out struct {
		Message struct {
			Content   string `json:"content"`
			Thinking  string `json:"thinking"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		DoneReason      string     `json:"done_reason"`
		PromptEvalCount tokenCount `json:"prompt_eval_count"`
		EvalCount       tokenCount `json:"eval_count"`
	}
	start := time.Now()
	if err := o.do(ctx, http.MethodPost, o.base+"/api/chat", docLimits, body, &out); err != nil {
		return nil, toolsRefused(req, err)
	}
	var calls []ToolCall
	for _, tc := range out.Message.ToolCalls {
		var err error
		if calls, err = addCall(calls, tc.ID, tc.Function.Name, tc.Function.Arguments); err != nil {
			return nil, err
		}
	}
	if len(calls) == 0 {
		if err := reasoningExhausted(out.Message.Content, out.Message.Thinking, out.DoneReason == "length", req.MaxTokens); err != nil {
			return nil, err
		}
	}
	return &Response{
		Content:          out.Message.Content,
		Reasoning:        out.Message.Thinking,
		ToolCalls:        calls,
		PromptTokens:     int(out.PromptEvalCount),
		CompletionTokens: int(out.EvalCount),
		Truncated:        out.DoneReason == "length",
		Duration:         time.Since(start),
	}, nil
}

// ollamaMessages encodes messages for /api/chat, where a call's arguments
// are an object and a tool result names its tool.
func ollamaMessages(msgs []Message) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		e := map[string]any{"role": m.Role, "content": m.Content}
		if len(m.ToolCalls) > 0 {
			var tcs []map[string]any
			for _, tc := range m.ToolCalls {
				tcs = append(tcs, map[string]any{"function": map[string]any{"name": tc.Name, "arguments": argsObject(tc.Arguments)}})
			}
			e["tool_calls"] = tcs
			if m.Reasoning != "" {
				e["thinking"] = m.Reasoning
			}
		}
		if m.Role == "tool" && m.ToolName != "" {
			e["tool_name"] = m.ToolName
		}
		out = append(out, e)
	}
	return out
}

func (o *ollama) Models(ctx context.Context) ([]string, error) {
	var out struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := o.do(ctx, http.MethodGet, o.base+"/api/tags", listLimits, nil, &out); err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range out.Models {
		ids = append(ids, m.Name)
	}
	sort.Strings(ids)
	return ids, nil
}

// ---------- model limits ----------

// Limits are a model's token limits as its server reports them; 0 means
// the server didn't say.
type Limits struct {
	Context int // the context window: prompt and output together
	Output  int // the most output tokens one answer can have
}

// LimitReader is a Client that can ask its server for the model's limits.
type LimitReader interface {
	Limits(ctx context.Context) (Limits, error)
}

// errNoLimits: the server answered but didn't report the model's limits.
var errNoLimits = errors.New("the server doesn't report the model's token limits")

// Limits asks the server for the model's limits. LM Studio reports them on
// its own REST API; other OpenAI-compatible servers on their model list, by
// whichever name they use (OpenRouter, vLLM, LiteLLM, ...), and llama.cpp's
// server on /props.
func (o *openAI) Limits(ctx context.Context) (Limits, error) {
	if o.cfg.Model == "" {
		return Limits{}, errors.New("no model selected")
	}
	root := strings.TrimSuffix(o.base, "/v1")
	var firstErr error
	note := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	if o.cfg.Provider == "lmstudio" {
		// The v1 REST API (LM Studio 0.4) lists each loaded instance's
		// window; v0 gives the model's own entry.
		var v1 struct {
			Models []json.RawMessage `json:"models"`
		}
		if err := o.list(ctx, root+"/api/v1/models", &v1); err == nil {
			for _, raw := range v1.Models {
				m := listEntry(raw)
				if key, _ := m["key"].(string); key == o.cfg.Model {
					if l := lmStudioLimits(m); l.Context > 0 {
						return l, nil
					}
				}
			}
		}
		var m map[string]any
		err := o.do(ctx, http.MethodGet, root+"/api/v0/models/"+strings.ReplaceAll(url.PathEscape(o.cfg.Model), "%2F", "/"), nil, &m)
		if err == nil {
			if l := lmStudioLimits(m); l.Context > 0 {
				return l, nil
			}
		}
		note(err)
	}
	var list struct {
		Data []json.RawMessage `json:"data"`
	}
	err := o.list(ctx, o.base+"/models", &list)
	listed := false
	if err == nil {
		for _, raw := range list.Data {
			m := listEntry(raw)
			if id, _ := m["id"].(string); id == o.cfg.Model {
				listed = true
				if l := limitsFrom(m); l.Context > 0 || l.Output > 0 {
					return l, nil
				}
			}
		}
	}
	note(err)
	// A model list without this model most likely means a misspelt name;
	// saying so beats the defaults' "not reported". (LM Studio lists only
	// loaded models there, and its own API was asked about this one above.)
	if err == nil && !listed && o.cfg.Provider != "lmstudio" {
		return Limits{}, fmt.Errorf("the server's model list has no model named %q; check the name", o.cfg.Model)
	}
	// llama.cpp's /props takes no model: it describes the model the server
	// has loaded. That's this one only when it's the one model listed;
	// otherwise another model's window would be taken for this one's.
	if !listed || len(list.Data) != 1 {
		if firstErr != nil {
			return Limits{}, firstErr
		}
		return Limits{}, errNoLimits
	}
	var props struct {
		Settings struct {
			NCtx tokenCount `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := o.do(ctx, http.MethodGet, root+"/props", nil, &props); err == nil && props.Settings.NCtx > 0 {
		return Limits{Context: int(props.Settings.NCtx)}, nil
	}
	if firstErr != nil {
		return Limits{}, firstErr
	}
	return Limits{}, errNoLimits
}

// listEntry decodes one entry of a model list; nil if it isn't an object.
// They're decoded one at a time, as a whole list of maps takes many times
// the memory of its text.
func listEntry(raw json.RawMessage) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

// limitsFrom reads the limits from one model's entry in a server's model
// list, under the names servers use for them.
func limitsFrom(m map[string]any) Limits {
	num := func(m map[string]any, keys ...string) int {
		for _, k := range keys {
			if f, ok := m[k].(float64); ok && f > 0 {
				return clampTokens(f)
			}
		}
		return 0
	}
	l := Limits{
		Context: num(m, "max_context_length", "context_length", "max_model_len", "context_window"),
		Output:  num(m, "max_completion_tokens", "max_output_tokens"),
	}
	if tp, ok := m["top_provider"].(map[string]any); ok { // OpenRouter
		l.Context = max(l.Context, num(tp, "context_length"))
		if l.Output == 0 {
			l.Output = num(tp, "max_completion_tokens")
		}
	}
	return l
}

// lmStudioLimits reads an LM Studio model entry. A loaded model answers in
// the window it was loaded with, which can be smaller than the model's
// maximum, so the context is capped at the smallest loaded window (v1's
// loaded_instances, v0's loaded_context_length).
func lmStudioLimits(m map[string]any) Limits {
	l := limitsFrom(m)
	loaded := func(f float64) {
		if n := clampTokens(f); n > 0 && (l.Context == 0 || n < l.Context) {
			l.Context = n
		}
	}
	if n, ok := m["loaded_context_length"].(float64); ok {
		loaded(n)
	}
	insts, _ := m["loaded_instances"].([]any)
	for _, in := range insts {
		inst, _ := in.(map[string]any)
		cfg, _ := inst["config"].(map[string]any)
		if n, ok := cfg["context_length"].(float64); ok {
			loaded(n)
		}
	}
	return l
}

// Limits asks Ollama for the model's context window, which /api/show gives
// in its model_info as "<architecture>.context_length". Ollama has no
// separate output cap: an answer can use what the prompt leaves.
func (o *ollama) Limits(ctx context.Context) (Limits, error) {
	if o.cfg.Model == "" {
		return Limits{}, errors.New("no model selected")
	}
	var out struct {
		ModelInfo map[string]any `json:"model_info"`
	}
	if err := o.do(ctx, http.MethodPost, o.base+"/api/show", docLimits, map[string]any{"model": o.cfg.Model}, &out); err != nil {
		return Limits{}, err
	}
	return ollamaLimits(out.ModelInfo)
}

// ollamaLimits reads the context window from /api/show's model_info. A
// model with more than one part (a vision model's projector, say) has more
// than one "*.context_length", so the main architecture's is read first,
// and failing that the first by name, never whichever a map gives first.
func ollamaLimits(info map[string]any) (Limits, error) {
	num := func(k string) int {
		f, _ := info[k].(float64)
		return clampTokens(f)
	}
	if arch, ok := info["general.architecture"].(string); ok && arch != "" {
		if n := num(arch + ".context_length"); n > 0 {
			return Limits{Context: n}, nil
		}
	}
	var keys []string
	for k := range info {
		if strings.HasSuffix(k, ".context_length") && num(k) > 0 {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return Limits{}, errNoLimits
	}
	sort.Strings(keys)
	return Limits{Context: num(keys[0])}, nil
}

// ---------- output helpers ----------

// ErrReasoningExhausted means a reasoning model spent its whole output budget
// thinking (servers return that separately) and never produced an answer.
var ErrReasoningExhausted = errors.New("the model used all its output tokens on reasoning and gave no answer")

func reasoningExhausted(content, reasoning string, truncated bool, maxTokens int) error {
	if strings.TrimSpace(StripThinking(content)) == "" && strings.TrimSpace(reasoning) != "" && truncated {
		return fmt.Errorf("%w (limit %d): raise 'Max output tokens' in Settings, or use a non-reasoning model", ErrReasoningExhausted, maxTokens)
	}
	return nil
}

var thinkRE = regexp.MustCompile(`(?s)<think>.*?</think>`)

// StripThinking removes <think>…</think> reasoning that some models (Qwen3,
// DeepSeek-R1, …) put in the content.
func StripThinking(s string) string {
	s = thinkRE.ReplaceAllString(s, "")
	// Some chat templates emit only the closing tag.
	if i := strings.Index(s, "</think>"); i >= 0 {
		s = s[i+len("</think>"):]
	}
	return strings.TrimSpace(s)
}

// DecodeJSON extracts the first JSON object from model output (tolerating
// reasoning blocks, markdown fences and chatter around it) into v. An object
// that is JSON but doesn't fit v is skipped whole: the objects nested in it
// aren't tried, or {"comments": {...one finding...}} would decode as the
// finding, read as an answer with no comments.
func DecodeJSON(s string, v any) error { return DecodeRequired(s, nil, v) }

// DecodeRequired is DecodeJSON for an object that must have every key in
// required, none of them null: one without them is skipped whole, like one
// that doesn't fit v.
//
// Commas left before a closing ']' or '}' are dropped. Any other malformed
// object ends the search with its error: a broken object is the answer gone
// wrong, and the objects in or after it (its findings, a fragment cut off
// with it) are not taken as the answer instead. Only braces in prose,
// "{like this}", which don't start with a key, are passed over. An object
// with far more in it than any answer needs also ends the search.
func DecodeRequired(s string, required []string, v any) error {
	if err := decodeRequired(s, required, v); err != nil {
		return badAnswer{err}
	}
	return nil
}

func decodeRequired(s string, required []string, v any) error {
	s = StripThinking(s)
	var lastErr error = errors.New("no JSON object found")
	tries := 0
	for i := 0; i < len(s) && tries < 25; i++ {
		if s[i] != '{' {
			continue
		}
		tries++
		raw, n, err := firstObject(s[i:])
		if err != nil {
			if startsWithKey(s[i:]) {
				return err
			}
			lastErr = err
			continue
		}
		if err := outputLimits.check(raw); err != nil {
			return err
		}
		if err := hasKeys(raw, required); err != nil {
			lastErr = err
			i += n - 1
			continue
		}
		if err := json.Unmarshal(raw, v); err != nil {
			lastErr = err
			i += n - 1
			continue
		}
		return nil
	}
	return lastErr
}

// firstObject decodes the JSON value s starts with, dropping trailing commas
// if that's all that's wrong with it. n is its length in s.
func firstObject(s string) (raw json.RawMessage, n int, err error) {
	dec := json.NewDecoder(strings.NewReader(s))
	if err = dec.Decode(&raw); err == nil {
		return raw, int(dec.InputOffset()), nil
	}
	if fixed := dropTrailingCommas(s); fixed != s {
		var fr json.RawMessage
		if json.NewDecoder(strings.NewReader(fixed)).Decode(&fr) == nil {
			// Commas don't change the braces, so the object ends where its
			// braces close in s.
			return fr, max(braceGroupEnd(s), 1), nil
		}
	}
	var se *json.SyntaxError
	switch {
	case errors.As(err, &se):
		return nil, 0, fmt.Errorf("%w, just after `%s`", err, before(s, int(se.Offset)))
	case errors.Is(err, io.ErrUnexpectedEOF):
		return nil, 0, fmt.Errorf("the JSON object is incomplete: %w", err)
	}
	return nil, 0, err
}

// hasKeys checks that the JSON object raw has every key in required, none
// of them null. Decoding into v rejects a value of the wrong type, but takes
// null for any field: "comments": null would read as an empty list.
func hasKeys(raw json.RawMessage, required []string) error {
	if len(required) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	for _, k := range required {
		v, ok := m[k]
		if !ok {
			return fmt.Errorf("the JSON object has no %q field", k)
		}
		if string(v) == "null" {
			return fmt.Errorf("the JSON object's %q field is null", k)
		}
	}
	return nil
}

// startsWithKey reports whether s, which starts with '{', goes on as a JSON
// object does, with a key: an object, not braces in prose.
func startsWithKey(s string) bool {
	return strings.HasPrefix(strings.TrimLeft(s[1:], " \t\r\n"), `"`)
}

// before is the text of s up to off (where the decoder stopped, the byte it
// stopped on included), at most 40 bytes of it, on one line: shown with a
// decoding error so the model can find the mistake.
func before(s string, off int) string {
	off = min(max(off, 0), len(s))
	t := strings.ToValidUTF8(s[max(0, off-40):off], "")
	return strings.NewReplacer("\n", " ", "\r", " ", "\t", " ", "`", "'").Replace(t)
}

// strScan follows JSON text byte by byte, telling bytes in strings apart.
type strScan struct{ in, esc bool }

// outside reports whether c, the next byte, is outside a string. Quotes
// count as inside.
func (sc *strScan) outside(c byte) bool {
	switch {
	case sc.esc:
		sc.esc = false
	case sc.in && c == '\\':
		sc.esc = true
	case c == '"':
		sc.in = !sc.in
	default:
		return !sc.in
	}
	return false
}

// dropTrailingCommas removes each comma outside strings that ends a value
// and comes right before a ']' or '}' (whitespace between is kept). One
// with no value before it, as in [,], isn't a trailing comma: something is
// missing there, and it's left for the decoder to refuse.
func dropTrailingCommas(s string) string {
	const space = " \t\r\n"
	var sc strScan
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if !sc.outside(s[i]) || s[i] != ',' {
			continue
		}
		j := i + 1
		for j < len(s) && strings.IndexByte(space, s[j]) >= 0 {
			j++
		}
		// Only whitespace lies between, so this byte is outside strings too
		// (a quote here closes a string: a value ends there).
		k := i - 1
		for k >= 0 && strings.IndexByte(space, s[k]) >= 0 {
			k--
		}
		afterValue := k >= 0 && strings.IndexByte("[{,", s[k]) < 0
		if afterValue && j < len(s) && (s[j] == ']' || s[j] == '}') {
			b.WriteString(s[last:i])
			last = i + 1
		}
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// braceGroupEnd is the length of the brace group s starts with, strings
// skipped; 0 if it never closes.
func braceGroupEnd(s string) int {
	var sc strScan
	depth := 0
	for i := 0; i < len(s); i++ {
		if !sc.outside(s[i]) {
			continue
		}
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}
