package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/OMG-Software/omg-review-bot/internal/netguard"
)

// ---------- bounds on what a server's answer may cost ----------
//
// An organization chooses the servers of its own models, and every
// organization shares one process. So what one answer can take is bounded by
// fixed amounts, whatever the server sends: its size once unpacked, and the
// number of values in it, since a few bytes of JSON can decode into a struct
// of hundreds. The bounds are far above what real servers send.

const (
	// maxStream is the most read of any answer. A stream wraps each few
	// characters of text in an event, so it's many times the text's size.
	maxStream = 64 << 20
	// maxJSON is the most read of an answer sent as one JSON document, and
	// maxJSONPublic the same for an organization's own server.
	maxJSON       = 32 << 20
	maxJSONPublic = 16 << 20
	// maxErrorBody is the most read of a refusal: the rest is dropped.
	maxErrorBody = 1 << 20
	// maxAnswerText is the most text, reasoning and tool arguments kept of
	// one streamed answer, and the most one of its events can hold.
	maxAnswerText = 16 << 20
	// maxParts is the most content blocks or tool calls in one answer.
	maxParts = 1000
	// maxTokenCount is the most tokens a server is believed to have counted,
	// or its model to take: more than any model's window.
	maxTokenCount = 100_000_000
)

// maxDepth is the most JSON arrays and objects inside each other.
const maxDepth = 64

// jsonLimits bound the shape of a JSON document.
type jsonLimits struct {
	items  int // the elements of one array
	keys   int // the keys of one object
	values int // all values together
}

var (
	// listLimits are for model lists: some servers list thousands of models
	// with dozens of fields each.
	listLimits = jsonLimits{items: 20_000, keys: 5_000, values: 1_000_000}
	// docLimits are for a server's other answers.
	docLimits = jsonLimits{items: 20_000, keys: 5_000, values: 200_000}
	// outputLimits are for JSON the model itself wrote: its findings, or a
	// tool call's arguments.
	outputLimits = jsonLimits{items: 5_000, keys: 1_000, values: 100_000}
)

// check reports whether the JSON in data is past the limits. It runs before
// data is decoded, and only counts, so it takes no memory of its own. It
// doesn't check that data is JSON: a decoder stops at the first mistake, and
// up to there the two read it alike.
func (l jsonLimits) check(data []byte) error {
	type level struct {
		object bool
		n      int // commas so far
	}
	var stack [maxDepth]level
	depth, values := 0, 1
	inString := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			switch c {
			case '\\':
				i++
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[', '{':
			if depth == maxDepth {
				return badAnswerf("its JSON is nested more than %d levels deep", maxDepth)
			}
			stack[depth] = level{object: c == '{'}
			depth++
			values++
		case ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			values++
			if depth == 0 {
				continue
			}
			top := &stack[depth-1]
			top.n++
			if top.object && top.n >= l.keys {
				return badAnswerf("a JSON object in it has more than %d fields", l.keys)
			}
			if !top.object && top.n >= l.items {
				return badAnswerf("a JSON list in it has more than %d items", l.items)
			}
		}
		if values > l.values {
			return badAnswerf("its JSON has more than %d values", l.values)
		}
	}
	return nil
}

// decode is json.Unmarshal for JSON within the limits.
func (l jsonLimits) decode(data []byte, out any) error {
	if err := l.check(data); err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return badAnswer{err}
	}
	return nil
}

// badAnswer is an answer that arrived but can't be used.
type badAnswer struct{ err error }

func (e badAnswer) Error() string { return e.err.Error() }
func (e badAnswer) Unwrap() error { return e.err }

func badAnswerf(format string, args ...any) error {
	return badAnswer{fmt.Errorf("the answer can't be used: "+format, args...)}
}

func tooLarge(limit int64) error {
	return badAnswerf("it is larger than %d MB", limit>>20)
}

// readLimited reads all of r, which must hold no more than limit bytes.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, tooLarge(limit)
	}
	return data, nil
}

// readErrorBody reads the start of a refusal, which is all that's shown.
func readErrorBody(r io.Reader) []byte {
	data, _ := io.ReadAll(io.LimitReader(r, maxErrorBody))
	return data
}

// jsonLimit is the most read of a JSON answer from the configured server.
func (c Config) jsonLimit() int64 {
	if c.PublicOnly {
		return maxJSONPublic
	}
	return maxJSON
}

// transport is what every client's requests go through. It bounds each
// answer where all of them pass, after base has unpacked it, so a small
// compressed answer can't be read as a large one.
type transport struct {
	base http.RoundTripper
	// basic is the Authorization header for a base URL that held a user name
	// (see splitUser), sent with requests that have none of their own.
	basic string
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.basic != "" && req.Header.Get("Authorization") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", t.basic)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, left: maxStream}
	return resp, nil
}

// limitedBody is an answer's body that fails, rather than ends, past maxStream.
type limitedBody struct {
	io.ReadCloser
	left int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, tooLarge(maxStream)
	}
	// One byte more than allowed is asked for, to tell an answer that ends
	// at the limit from a longer one.
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return n - 1, tooLarge(maxStream)
	}
	return n, err
}

// splitUser takes a user name and password out of a server's address, and
// returns them as the Authorization header they stand for ("" if there are
// none). The address is part of many error texts, which more people can read
// than the settings.
func splitUser(u *url.URL) string {
	if u.User == nil {
		return ""
	}
	pw, _ := u.User.Password()
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pw))
	u.User = nil
	return basic
}

// tokenCount is a number of tokens as a server gives it: never negative or
// past maxTokenCount, and 0 if it isn't a number.
type tokenCount int

func (n *tokenCount) UnmarshalJSON(b []byte) error {
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		f = 0
	}
	*n = tokenCount(clampTokens(f))
	return nil
}

func clampTokens(f float64) int {
	switch {
	case !(f > 0):
		return 0
	case f > maxTokenCount:
		return maxTokenCount
	}
	return int(f)
}

// addCall adds a tool call of an answer to calls. A call without an ID gets
// one from its place in the answer.
func addCall(calls []ToolCall, id, name string, args json.RawMessage) ([]ToolCall, error) {
	if len(calls) == maxParts {
		return nil, badAnswerf("it has more than %d tool calls", maxParts)
	}
	if id == "" {
		id = fmt.Sprintf("call_%d", len(calls))
	}
	a := rawArgs(args)
	if err := outputLimits.check([]byte(a)); err != nil {
		return nil, err
	}
	return append(calls, ToolCall{ID: id, Name: name, Arguments: a}), nil
}

// PublicReason says in general terms why a model call failed: with no host,
// address or text from the server, for people who may not know which server
// it is. It completes a sentence such as "the model failed: ...", and is ""
// for a nil error.
func PublicReason(err error) string {
	var (
		he  *httpError
		bad badAnswer
		ne  net.Error
		ue  *url.Error
		oe  *net.OpError
	)
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "the request was stopped"
	case errors.As(err, &he):
		return fmt.Sprintf("HTTP %d", he.status)
	case errors.Is(err, ErrRateLimited):
		return "its usage limit is reached"
	case errors.Is(err, ErrRefused):
		return "it declined to answer"
	case errors.Is(err, ErrReasoningExhausted):
		return "it used all its output tokens on reasoning"
	case errors.Is(err, ErrToolsUnsupported):
		return "it doesn't support tool calls"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timed out"
	case errors.As(err, &bad):
		return "returned an unusable answer"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "the answer was cut off"
	case errors.As(err, &ue), errors.As(err, &oe), errors.Is(err, netguard.ErrNotPublic):
		return "could not reach the server"
	}
	return "the request failed"
}
