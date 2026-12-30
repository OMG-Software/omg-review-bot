package bot

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OMG-Software/omg-review-bot/internal/settings"
)

const cleanReview = `{"summary":"Looks fine.","comments":[]}`

// failingModel is a model server whose errors say something about it.
func failingModel(t *testing.T) (url string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"worker inference-7.internal fell over"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// orgText is everything an organization is shown about its PR's review.
func (e *reviewEnv) orgText(t *testing.T) string {
	t.Helper()
	pr, _ := e.st.GetPR("acme/web", 7)
	r := lastReview(t, e.st)
	if pr.Status == "reviewed" || r.Status != "error" {
		t.Fatalf("PR %s, review %s; want a failure", pr.Status, r.Status)
	}
	parts := append([]string{pr.LastError, r.Error}, e.gh.posted...)
	acts, err := e.st.RecentActivity(500, 200, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range acts {
		parts = append(parts, a.Message)
	}
	for _, body := range e.gh.edited {
		parts = append(parts, body)
	}
	return strings.Join(parts, "\n")
}

// What the instance's model server said, and where it is, stays with the
// administrators. The organization is told in general terms.
func TestInstanceModelErrorsAreGeneral(t *testing.T) {
	url := failingModel(t)
	e := newReviewEnv(t, cleanReview, func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.LLM.BaseURL = url
	})
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	shown := e.orgText(t)
	if strings.Contains(shown, "inference-7") || strings.Contains(shown, "127.0.0.1") || !strings.Contains(shown, "HTTP 500") {
		t.Errorf("the organization is shown:\n%s", shown)
	}
	if activity(t, e.st, "warn", "inference-7") == 0 {
		t.Error("the administrators' activity doesn't have the whole error")
	}

	// A server that can't be reached: the error names its address.
	e = newReviewEnv(t, cleanReview, func(cfg *settings.Settings) {
		noApproval(cfg)
		cfg.LLM.BaseURL = "http://127.0.0.1:1/v1"
	})
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if shown := e.orgText(t); strings.Contains(shown, "127.0.0.1") {
		t.Errorf("the organization is shown the address:\n%s", shown)
	}
}

// An organization's own model is its own to fix: it gets the whole error.
// So are errors that aren't a model's.
func TestOwnModelErrorsAreWhole(t *testing.T) {
	ownPublicOnly = false // served by httptest, on loopback
	t.Cleanup(func() { ownPublicOnly = true })
	e := newReviewEnv(t, cleanReview, noApproval)
	if err := e.st.UpsertOrg(500, "acme", "Organization", 10); err != nil {
		t.Fatal(err)
	}
	box, err := e.b.secretBox()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(settings.Models{Configs: []settings.LLM{modelAt("own-model", failingModel(t))}})
	sealed, _ := box.Seal(raw, modelsContext(500))
	if err := e.st.SetOrgModels(500, sealed); err != nil {
		t.Fatal(err)
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if shown := e.orgText(t); !strings.Contains(shown, "inference-7") {
		t.Errorf("the organization isn't shown its own model's error:\n%s", shown)
	}
	acts, _ := e.st.RecentActivity(0, 200, "", 0)
	for _, a := range acts {
		if strings.Contains(a.Message, "inference-7") {
			t.Errorf("logged for the instance: %s", a.Message)
		}
	}

	e = newReviewEnv(t, cleanReview, noApproval)
	e.gh.failReview = true
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if shown := e.orgText(t); !strings.Contains(shown, "400") {
		t.Errorf("GitHub's error isn't shown:\n%s", shown)
	}
}
