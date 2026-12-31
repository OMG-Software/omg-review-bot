package bot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
)

// Every state of the review notice, and the review itself, starts with the
// header, once, and a notice is still found by its marker.
func TestCommentsStartWithTheHeader(t *testing.T) {
	n := reviewNotice{head: "ccc3330000", model: "m", skill: "s", started: time.Unix(0, 0)}
	review, _ := reviewBody(reviewInfo{head: n.head, summary: "Fine."})
	notices := map[string]string{
		"queued":      queuedBody(n.head, n.started, false),
		"not started": notStartedBody(n.head, "The pull request was closed.", false),
		"started":     n.startedBody(),
		"posted":      n.postedBody("https://github.example/r/1", ""),
		"failed":      n.failedBody(true),
	}
	for name, body := range notices {
		if id := findNotice([]github.IssueComment{{ID: 7, Body: body}}, ""); id != 7 {
			t.Errorf("%s: the notice isn't found by its marker", name)
		}
	}
	notices["review"] = review
	for name, body := range notices {
		if !strings.HasPrefix(body, commentHeader) || strings.Count(body, commentHeader) != 1 {
			t.Errorf("%s: doesn't start with one header:\n%s", name, body)
		}
	}
}

// The header's icon is served from this path on the main branch, so moving
// the file would break it, in comments already posted too.
func TestHeaderIconExists(t *testing.T) {
	if _, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(iconPath))); err != nil {
		t.Fatal(err)
	}
}
