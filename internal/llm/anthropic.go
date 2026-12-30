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
	"sort"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"

	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

// ---------- Anthropic Messages API (Claude), through its SDK ----------

// anthropicClient calls Claude's Messages API. Requests stream, so a large
// output cap (Claude's is up to 128K tokens) doesn't run into a timeout
// while the answer is written; the answer is read whole at the end.
type anthropicClient struct {
	cfg    Config
	client anthropic.Client
}

// defaultAnthropicMaxTokens is the output cap of a request that names none:
// the Messages API needs one.
const defaultAnthropicMaxTokens = 16384

func newAnthropic(cfg Config, base string, hc *http.Client) *anthropicClient {
	// The SDK adds /v1 itself.
	base = strings.TrimSuffix(base, "/v1")
	opts := []option.RequestOption{
		// Never the host's own credentials or address (ANTHROPIC_API_KEY,
		// profiles, ANTHROPIC_BASE_URL): a model without a key of its own,
		// an organization's above all, mustn't be billed to the instance's.
		option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(base),
		option.WithHTTPClient(hc),
		option.WithMiddleware(guardClaude),
	}
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	return &anthropicClient{cfg: cfg, client: anthropic.NewClient(opts...)}
}

func (a *anthropicClient) Chat(ctx context.Context, req Request) (*Response, error) {
	if a.cfg.Model == "" {
		return nil, errors.New("no model selected")
	}
	system, msgs := anthropicMessages(req.Messages, a.cfg.Model)
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	// No temperature: current Claude models refuse one (thinking decides).
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(a.cfg.Model),
		MaxTokens: int64(maxTokens),
		Messages:  msgs,
	}
	if system != "" {
		// The system prompt is the same for every part of a review and every
		// turn of its tool conversation: cached, it's read at a tenth of the
		// price. Prompts too short to cache simply aren't.
		params.System = []anthropic.TextBlockParam{{Text: system, CacheControl: anthropic.NewCacheControlEphemeralParam()}}
	}
	if len(req.Tools) > 0 {
		params.Tools = anthropicTools(req.Tools)
		// A tool conversation resends everything so far on every turn: the
		// cache keeps each turn's prefix for the next.
		params.CacheControl = anthropic.NewCacheControlEphemeralParam()
	}
	if req.Schema != nil && a.cfg.Structured {
		params.OutputConfig = anthropic.OutputConfigParam{Format: anthropic.JSONOutputFormatParam{Schema: req.Schema}}
	}
	start := time.Now()
	var resp *http.Response
	if err := a.client.Post(ctx, "v1/messages", params, &resp, option.WithJSONSet("stream", true)); err != nil {
		return nil, toolsRefused(req, anthropicError(err))
	}
	defer resp.Body.Close()
	var msg claudeMessage
	stopped, err := readSSE(resp.Body, maxAnswerText, func(name, data string) (bool, error) {
		return msg.event(name, data, resp)
	})
	if err != nil {
		return nil, toolsRefused(req, err)
	}
	// A stream can end cleanly part-way through, with no error: what came
	// before message_stop isn't the whole answer.
	if !stopped {
		return nil, badAnswer{errors.New("claude's answer stream ended before it was complete")}
	}
	if msg.stopReason == string(anthropic.StopReasonRefusal) {
		why := msg.stopDetails.Category
		if e := strings.TrimSpace(msg.stopDetails.Explanation); e != "" {
			why = strings.TrimSpace(why + ": " + e)
		}
		if why == "" {
			return nil, ErrRefused
		}
		return nil, fmt.Errorf("%w (%s)", ErrRefused, textutil.Truncate(why, 300))
	}
	var text, reasoning strings.Builder
	var calls []ToolCall
	thinking := false
	turn := make([]anthropic.ContentBlockParamUnion, 0, len(msg.blocks))
	for _, b := range msg.blocks {
		switch b.start.Type {
		case "text":
			text.WriteString(b.text.String())
		case "thinking":
			thinking = true
			reasoning.WriteString(b.thinking.String())
		case "redacted_thinking":
			thinking = true
		case "tool_use":
			if calls, err = addCall(calls, b.start.ID, b.start.Name, b.toolInput()); err != nil {
				return nil, err
			}
		}
		turn = append(turn, b.param())
	}
	truncated := msg.stopReason == string(anthropic.StopReasonMaxTokens) || msg.stopReason == string(anthropic.StopReasonModelContextWindowExceeded)
	if len(calls) == 0 {
		// Claude's thinking text is often left out of the answer (only a
		// signature is returned), so a cut-off answer with none is judged by
		// its thinking blocks being there at all.
		thought := reasoning.String()
		if thought == "" && thinking {
			thought = "(thinking)"
		}
		if err := reasoningExhausted(text.String(), thought, truncated, maxTokens); err != nil {
			return nil, err
		}
	}
	return &Response{
		Content:          text.String(),
		ToolCalls:        calls,
		Reasoning:        reasoning.String(),
		PromptTokens:     min(int(msg.input+msg.cacheRead+msg.cacheCreation), maxTokenCount),
		CompletionTokens: int(msg.output),
		Truncated:        truncated,
		Duration:         time.Since(start),
		// Sent back as it came, so the next turn keeps its signed thinking.
		Native: anthropicTurn{model: a.cfg.Model, param: anthropic.NewAssistantMessage(turn...)},
	}, nil
}

// claudeMessage is an answer put together from its stream's events. The bot
// does this itself, reading only the fields it uses: the SDK's own way costs
// far more memory than the events' size, and what it builds from them can't
// be bounded from outside.
type claudeMessage struct {
	blocks      []*claudeBlock
	size        int // the bytes of the blocks so far
	stopReason  string
	stopDetails claudeStopDetails

	input, output, cacheRead, cacheCreation tokenCount
}

type claudeStopDetails struct {
	Category    string `json:"category"`
	Explanation string `json:"explanation"`
}

// claudeUsage are the token counts an event gives: totals so far, not to be
// added up. One it leaves out hasn't changed.
type claudeUsage struct {
	Input         *tokenCount `json:"input_tokens"`
	Output        *tokenCount `json:"output_tokens"`
	CacheRead     *tokenCount `json:"cache_read_input_tokens"`
	CacheCreation *tokenCount `json:"cache_creation_input_tokens"`
}

func (m *claudeMessage) count(u claudeUsage) {
	set := func(to, from *tokenCount) {
		if from != nil {
			*to = *from
		}
	}
	set(&m.input, u.Input)
	set(&m.output, u.Output)
	set(&m.cacheRead, u.CacheRead)
	set(&m.cacheCreation, u.CacheCreation)
}

// claudeBlock is one content block: as its start event gave it, and what the
// events after it added.
type claudeBlock struct {
	raw   json.RawMessage // the start event's content_block
	start struct {
		Type        string          `json:"type"`
		ID          string          `json:"id"`
		Name        string          `json:"name"`
		Text        string          `json:"text"`
		Thinking    string          `json:"thinking"`
		Signature   string          `json:"signature"`
		Data        string          `json:"data"`
		Input       json.RawMessage `json:"input"`
		ToolsetName *string         `json:"toolset_name"`
		Caller      json.RawMessage `json:"caller"`
	}
	text, thinking, signature, input strings.Builder
}

// toolInput is a tool call's arguments. Ones cut off part-way aren't JSON,
// and are left out so the turn can still be sent back.
func (b *claudeBlock) toolInput() json.RawMessage {
	in := b.start.Input
	if b.input.Len() > 0 {
		in = json.RawMessage(b.input.String())
	}
	if !json.Valid(in) {
		return json.RawMessage("{}")
	}
	return in
}

// param is the block as it's sent back on the conversation's next turn.
func (b *claudeBlock) param() anthropic.ContentBlockParamUnion {
	switch b.start.Type {
	case "text":
		return anthropic.NewTextBlock(b.text.String())
	case "thinking":
		return anthropic.NewThinkingBlock(b.signature.String(), b.thinking.String())
	case "redacted_thinking":
		return anthropic.NewRedactedThinkingBlock(b.start.Data)
	case "tool_use":
		p := anthropic.NewToolUseBlock(b.start.ID, b.toolInput(), b.start.Name)
		if b.start.ToolsetName != nil {
			p.OfToolUse.ToolsetName = anthropic.String(*b.start.ToolsetName)
		}
		if len(b.start.Caller) > 0 && string(b.start.Caller) != "null" {
			p.OfToolUse.Caller = param.Override[anthropic.ToolUseBlockParamCallerUnion](b.start.Caller)
		}
		return p
	}
	// A kind the bot doesn't use goes back as it came.
	return param.Override[anthropic.ContentBlockParamUnion](b.raw)
}

// event adds one event of the stream resp to the message: done once the
// message is complete.
func (m *claudeMessage) event(name, data string, resp *http.Response) (done bool, err error) {
	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			Content []struct{}  `json:"content"`
			Usage   claudeUsage `json:"usage"`
		} `json:"message"`
		ContentBlock json.RawMessage `json:"content_block"`
		Delta        struct {
			Type        string            `json:"type"`
			Text        string            `json:"text"`
			PartialJSON string            `json:"partial_json"`
			Thinking    string            `json:"thinking"`
			Signature   string            `json:"signature"`
			StopReason  string            `json:"stop_reason"`
			StopDetails claudeStopDetails `json:"stop_details"`
		} `json:"delta"`
		Usage claudeUsage `json:"usage"`
	}
	if name == "ping" {
		return false, nil
	}
	if name == "error" {
		return false, claudeStreamError([]byte(data), resp)
	}
	if err := outputLimits.decode([]byte(data), &ev); err != nil {
		return false, fmt.Errorf("read Claude's answer: %w", err)
	}
	switch ev.Type {
	case "message_start":
		if len(ev.Message.Content) > 0 {
			return false, badAnswerf("its first event already has content")
		}
		*m = claudeMessage{size: m.size}
		m.count(ev.Message.Usage)
	case "message_delta":
		m.stopReason, m.stopDetails = ev.Delta.StopReason, ev.Delta.StopDetails
		m.count(ev.Usage)
	case "content_block_start":
		if ev.Index != len(m.blocks) {
			return false, badAnswerf("content block %d came where block %d was due", ev.Index, len(m.blocks))
		}
		if len(m.blocks) == maxParts {
			return false, badAnswerf("it has more than %d content blocks", maxParts)
		}
		b := &claudeBlock{raw: ev.ContentBlock}
		if json.Unmarshal(b.raw, &b.start) != nil || b.start.Type == "" {
			return false, badAnswerf("content block %d isn't one", ev.Index)
		}
		b.text.WriteString(b.start.Text)
		b.thinking.WriteString(b.start.Thinking)
		b.signature.WriteString(b.start.Signature)
		m.blocks = append(m.blocks, b)
		return false, m.grow(len(b.raw))
	case "content_block_delta":
		if ev.Index < 0 || ev.Index >= len(m.blocks) {
			return false, badAnswerf("an event is for content block %d of %d", ev.Index, len(m.blocks))
		}
		b, d := m.blocks[ev.Index], &ev.Delta
		var to *strings.Builder
		var add string
		switch d.Type {
		case "text_delta":
			to, add = &b.text, d.Text
		case "input_json_delta":
			to, add = &b.input, d.PartialJSON
		case "thinking_delta":
			to, add = &b.thinking, d.Thinking
		case "signature_delta":
			to, add = &b.signature, d.Signature
		default:
			return false, nil
		}
		if err := m.grow(len(add)); err != nil {
			return false, err
		}
		to.WriteString(add)
	case "message_stop":
		return true, nil
	case "error":
		return false, claudeStreamError([]byte(data), resp)
	}
	return false, nil
}

// grow counts n more bytes of the answer.
func (m *claudeMessage) grow(n int) error {
	if m.size += n; m.size > maxAnswerText {
		return tooLarge(maxAnswerText)
	}
	return nil
}

// claudeStatus is the HTTP status each kind of error has when it comes
// before the answer. One that comes in the stream gets the same, so it's
// handled alike (a rate limit, say).
var claudeStatus = map[string]int{
	"invalid_request_error": http.StatusBadRequest,
	"authentication_error":  http.StatusUnauthorized,
	"billing_error":         http.StatusPaymentRequired,
	"permission_error":      http.StatusForbidden,
	"not_found_error":       http.StatusNotFound,
	"request_too_large":     http.StatusRequestEntityTooLarge,
	"rate_limit_error":      http.StatusTooManyRequests,
	"api_error":             http.StatusInternalServerError,
	"timeout_error":         http.StatusGatewayTimeout,
	"overloaded_error":      529,
}

func claudeStreamError(data []byte, resp *http.Response) error {
	e := claudeErrorIn(data)
	status, ok := claudeStatus[e.Type]
	if !ok {
		status = http.StatusBadGateway
	}
	return claudeHTTPError(e.Type, e.Message, resp.Header.Get("request-id"), status, resp.Request, resp.Header)
}

// claudeHTTPError is an error the API reported, as the package's own.
func claudeHTTPError(kind, msg, requestID string, status int, req *http.Request, h http.Header) error {
	body := strings.TrimSpace(msg)
	if kind != "" {
		body = strings.TrimSpace(kind + ": " + body)
	}
	if requestID != "" {
		body += " (request " + requestID + ")"
	}
	var method, u string
	if req != nil {
		method, u = req.Method, req.URL.String()
	}
	return newHTTPError(method, u, status, body, h)
}

// maxRetryWait is the longest the SDK may wait before it asks again. A call
// holds a review slot while it waits.
const maxRetryWait = 10 * time.Second

// guardClaude sees each response before the SDK does. The SDK would wait as
// long as the server says before a retry; and it reads a refusal whole,
// decoding all of it, so it's given one with only the parts the bot shows.
func guardClaude(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	resp, err := next(req)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	h := resp.Header
	h.Del("Retry-After-Ms")
	switch wait := parseWait(strings.TrimSpace(h.Get("Retry-After")), now, false); {
	case resp.StatusCode == http.StatusTooManyRequests, wait.After(now.Add(maxRetryWait)):
		// A rate limit goes back to the caller at once, as from the other
		// clients: it pauses the account, and the job gives up its slot.
		h.Set("X-Should-Retry", "false")
	case wait.IsZero():
		h.Del("Retry-After") // not a time this package knows, so none for the SDK
	}
	if resp.StatusCode >= 400 {
		data := readErrorBody(resp.Body)
		resp.Body.Close()
		plain, _ := json.Marshal(map[string]any{"error": claudeErrorIn(data)})
		resp.Body = io.NopCloser(bytes.NewReader(plain))
	}
	return resp, nil
}

// claudeErrorDetail is what the bot shows of an error the API reports.
type claudeErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// claudeErrorIn reads an error's body or event. One of another form (a
// proxy's page, say) becomes the message.
func claudeErrorIn(data []byte) claudeErrorDetail {
	var e struct {
		Error claudeErrorDetail `json:"error"`
	}
	if docLimits.decode(data, &e) != nil || e.Error == (claudeErrorDetail{}) {
		return claudeErrorDetail{Message: textutil.Truncate(strings.TrimSpace(string(data)), 4000)}
	}
	return e.Error
}

// anthropicTurn is an answer as Claude gave it, sent back as it is on the
// next turn of a tool conversation, with the signed thinking it holds. Only
// the model that wrote it gets it back: after a failover to another model,
// the turn is rebuilt from its text and tool calls.
type anthropicTurn struct {
	model string
	param anthropic.MessageParam
}

// anthropicMessages splits messages into the system prompt and the
// conversation in the Messages API's shape for model: tool results are
// blocks of a user turn, all of one turn's results in the same one.
func anthropicMessages(msgs []Message, model string) (string, []anthropic.MessageParam) {
	var system []string
	var out []anthropic.MessageParam
	var results []anthropic.ContentBlockParamUnion
	flush := func() {
		if len(results) > 0 {
			out = append(out, anthropic.NewUserMessage(results...))
			results = nil
		}
	}
	// The API refuses empty text blocks.
	nonEmpty := func(s string) string {
		if strings.TrimSpace(s) == "" {
			return "(empty)"
		}
		return s
	}
	for _, m := range msgs {
		switch m.Role {
		case "system":
			system = append(system, m.Content)
		case "tool":
			results = append(results, anthropic.NewToolResultBlock(m.ToolCallID, nonEmpty(m.Content), false))
		case "assistant":
			flush()
			if t, ok := m.Native.(anthropicTurn); ok && t.model == model {
				out = append(out, t.param)
				continue
			}
			var blocks []anthropic.ContentBlockParamUnion
			if strings.TrimSpace(m.Content) != "" {
				blocks = append(blocks, anthropic.NewTextBlock(m.Content))
			}
			for _, tc := range m.ToolCalls {
				blocks = append(blocks, anthropic.NewToolUseBlock(tc.ID, argsObject(tc.Arguments), tc.Name))
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anthropic.NewTextBlock(nonEmpty("")))
			}
			out = append(out, anthropic.NewAssistantMessage(blocks...))
		default:
			if len(results) > 0 {
				// Text after tool results goes in the same user turn.
				results = append(results, anthropic.NewTextBlock(nonEmpty(m.Content)))
				flush()
				continue
			}
			out = append(out, anthropic.NewUserMessage(anthropic.NewTextBlock(nonEmpty(m.Content))))
		}
	}
	flush()
	return strings.Join(system, "\n\n"), out
}

func anthropicTools(tools []Tool) []anthropic.ToolUnionParam {
	out := make([]anthropic.ToolUnionParam, 0, len(tools))
	for _, t := range tools {
		schema := anthropic.ToolInputSchemaParam{Properties: t.Parameters["properties"]}
		if req, ok := t.Parameters["required"].([]string); ok {
			schema.Required = req
		}
		tp := anthropic.ToolParam{Name: t.Name, InputSchema: schema}
		if t.Description != "" {
			tp.Description = anthropic.String(t.Description)
		}
		out = append(out, anthropic.ToolUnionParam{OfTool: &tp})
	}
	return out
}

// anthropicError turns the SDK's API error into the package's own, so
// tool refusals, failover and the messages people see treat it like any
// other server's.
func anthropicError(err error) error {
	var ae *anthropic.Error
	if !errors.As(err, &ae) {
		return err
	}
	var h http.Header
	if ae.Response != nil {
		h = ae.Response.Header
	}
	return claudeHTTPError(string(ae.Type()), ae.Message, ae.RequestID, ae.StatusCode, ae.Request, h)
}

// get reads a JSON answer whole, for the caller to decode: the SDK's own
// decoding takes over a thousand times the memory of some answers' text.
func (a *anthropicClient) get(ctx context.Context, path string, opts ...option.RequestOption) ([]byte, error) {
	var resp *http.Response
	if err := a.client.Get(ctx, path, nil, &resp, opts...); err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readLimited(resp.Body, a.cfg.jsonLimit())
}

// maxModelPages is the most pages of a model list that are read. The API's
// have 20 models each.
const maxModelPages = 200

func (a *anthropicClient) Models(ctx context.Context) ([]string, error) {
	var ids []string
	var opts []option.RequestOption
	var size int64
	for range maxModelPages {
		data, err := a.get(ctx, "v1/models", opts...)
		if err != nil {
			return nil, anthropicError(err)
		}
		// All pages together may be as large as another server's one list.
		if size += int64(len(data)); size > a.cfg.jsonLimit() {
			return nil, tooLarge(a.cfg.jsonLimit())
		}
		var page struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
			HasMore *bool  `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		if err := listLimits.decode(data, &page); err != nil {
			return nil, fmt.Errorf("decode the model list: %w", err)
		}
		for _, m := range page.Data {
			ids = append(ids, m.ID)
		}
		if len(page.Data) == 0 || page.LastID == "" || page.HasMore != nil && !*page.HasMore {
			sort.Strings(ids)
			return ids, nil
		}
		opts = []option.RequestOption{option.WithQuery("after_id", page.LastID)}
	}
	return nil, badAnswerf("its model list has more than %d pages", maxModelPages)
}

// Limits reads the model's context window and output cap from the Models
// API.
func (a *anthropicClient) Limits(ctx context.Context) (Limits, error) {
	if a.cfg.Model == "" {
		return Limits{}, errors.New("no model selected")
	}
	data, err := a.get(ctx, "v1/models/"+url.PathEscape(a.cfg.Model))
	if err != nil {
		var ae *anthropic.Error
		if errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound {
			return Limits{}, fmt.Errorf("Anthropic has no model named %q; check the name", a.cfg.Model)
		}
		return Limits{}, anthropicError(err)
	}
	var m struct {
		Input  tokenCount `json:"max_input_tokens"`
		Output tokenCount `json:"max_tokens"`
	}
	if err := docLimits.decode(data, &m); err != nil {
		return Limits{}, fmt.Errorf("decode the model's limits: %w", err)
	}
	if m.Input == 0 && m.Output == 0 {
		return Limits{}, errNoLimits
	}
	return Limits{Context: int(m.Input), Output: int(m.Output)}, nil
}
