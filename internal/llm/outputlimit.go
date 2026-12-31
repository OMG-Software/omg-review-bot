package llm

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
)

// outputLimitPatterns are how servers refuse a request whose output cap is
// above the model's, each capturing the model's maximum:
//
//	Ollama:                max_tokens (131073) exceeds model's maximum output tokens (131072) for model x
//	OpenAI:                This model supports at most 16384 completion tokens, whereas you provided 20000.
//	OpenAI (older models): max_tokens must be less than or equal to 4096
//	Anthropic:             max_tokens: 100000 > 64000, which is the maximum allowed number of output tokens for x
var outputLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)exceeds model's maximum output tokens \((\d+)\)`),
	regexp.MustCompile(`(?i)supports at most (\d+) completion tokens`),
	regexp.MustCompile(`(?i)max(?:_completion)?_tokens must be less than or equal to (\d+)`),
	regexp.MustCompile(`(?i)max_tokens: \d+ > (\d+), which is the maximum allowed number of output tokens`),
}

// OutputLimit reports the model's maximum output tokens when err is a
// server's refusal of a request for more, as the server states it. Any other
// error, and a refusal that names no maximum, gives false.
func OutputLimit(err error) (int, bool) {
	var he *httpError
	if !errors.As(err, &he) || he.status != http.StatusBadRequest {
		return 0, false
	}
	if he.outputMax > 0 {
		return he.outputMax, true
	}
	return outputLimitIn(he.body)
}

// outputLimitIn finds the model's maximum in a refusal's body.
func outputLimitIn(body string) (int, bool) {
	for _, re := range outputLimitPatterns {
		if m := re.FindStringSubmatch(body); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				return n, true
			}
		}
	}
	return 0, false
}

// BadRequest reports whether the server may have refused a request for what it
// is (its shape or its size), so that another one, asking the same differently,
// may do. HTTP 500 counts: some servers answer that when the model's chat
// template rejects the messages.
func BadRequest(err error) bool {
	var he *httpError
	if !errors.As(err, &he) {
		return false
	}
	switch he.status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity,
		http.StatusInternalServerError:
		return true
	}
	return false
}
