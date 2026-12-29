package settings

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSingleModelMigrates: settings saved before there could be several
// models keep theirs, as the only one in the set.
func TestSingleModelMigrates(t *testing.T) {
	v := Defaults()
	if err := json.Unmarshal([]byte(`{"llm":{"provider":"ollama","base_url":"http://gpu:11434","model":"qwen","context_tokens":16384}}`), &v); err != nil {
		t.Fatal(err)
	}
	v.Normalize()
	m := v.Models
	if len(m.Configs) != 1 || m.Configs[0].ID != "m1" || m.Configs[0].Model != "qwen" || m.Configs[0].BaseURL != "http://gpu:11434" ||
		m.Strategy != StrategySingle || m.Active != "m1" || v.LLM.Model != "qwen" || v.Limits.OrgSlotPercent != DefaultOrgSlotPercent || v.Limits.Slots != DefaultSlots {
		t.Errorf("migrated settings = %+v", v)
	}
}

func TestModelsNormalize(t *testing.T) {
	m := Models{Strategy: "bogus", Active: "gone", Configs: []LLM{
		{ID: "m2", Model: "a"}, {ID: "m2", Model: "b"}, {Model: "c", ContextTokens: 1, MaxOutputTokens: 1 << 30},
	}}
	m.Normalize()
	ids := []string{m.Configs[0].ID, m.Configs[1].ID, m.Configs[2].ID}
	if ids[0] != "m2" || ids[1] != "m1" || ids[2] != "m3" {
		t.Errorf("IDs = %v, want unique m2 m1 m3", ids)
	}
	if m.Strategy != StrategySingle || m.Active != "m2" || m.Primary().Model != "a" || len(m.InUse()) != 1 {
		t.Errorf("strategy/active = %q/%q", m.Strategy, m.Active)
	}
	if c := m.Configs[2]; c.ContextTokens != 4096 || c.MaxOutputTokens != 2048 {
		t.Errorf("limits not clamped: %+v", c)
	}
	m.Strategy = StrategyCollate
	if len(m.InUse()) != 3 || m.Primary().Model != "a" {
		t.Errorf("collate uses %d models", len(m.InUse()))
	}
	if got := Tightest(m.InUse()); got.Model != "c" {
		t.Errorf("tightest = %s, want c", got.Model)
	}
}

func TestOrgSlots(t *testing.T) {
	for _, tc := range []struct{ pct, want int }{{50, 2}, {25, 1}, {1, 1}, {75, 3}, {100, 4}} {
		if got := (Limits{Slots: 4, OrgSlotPercent: tc.pct}).OrgSlots(); got != tc.want {
			t.Errorf("%d%% of 4 slots = %d, want %d", tc.pct, got, tc.want)
		}
	}
}

// TestSlotsNormalize: the number of review slots stays within the slider's
// range, and settings saved before it existed get the default.
func TestSlotsNormalize(t *testing.T) {
	for _, tc := range []struct{ in, want int }{{0, DefaultSlots}, {-3, 1}, {1, 1}, {9, 9}, {16, 16}, {17, 16}} {
		v := Defaults()
		v.Limits.Slots = tc.in
		v.Normalize()
		if v.Limits.Slots != tc.want {
			t.Errorf("%d slots normalized to %d, want %d", tc.in, v.Limits.Slots, tc.want)
		}
	}
}

// TestLimitsRaisedFrom: more slots, or a larger share of them, let more jobs
// run at once; fewer, or the same, don't.
func TestLimitsRaisedFrom(t *testing.T) {
	old := Limits{Slots: 4, OrgSlotPercent: 50}
	for _, tc := range []struct {
		slots, pct int
		want       bool
	}{{4, 50, false}, {5, 50, true}, {4, 100, true}, {2, 100, false}, {3, 100, true}, {1, 50, false}, {8, 25, true}} {
		if got := (Limits{Slots: tc.slots, OrgSlotPercent: tc.pct}).RaisedFrom(old); got != tc.want {
			t.Errorf("%d slots at %d%%: raised = %v, want %v", tc.slots, tc.pct, got, tc.want)
		}
	}
}

func TestCheckOwn(t *testing.T) {
	ok := LLM{BaseURL: "https://api.openai.com/v1", Model: "gpt"}
	if err := CheckOwn(ok); err != nil {
		t.Errorf("public https model refused: %v", err)
	}
	for _, bad := range []LLM{
		{BaseURL: "https://api.openai.com/v1"},
		{BaseURL: "http://api.openai.com/v1", Model: "gpt"},
		{BaseURL: "https://192.168.1.2/v1", Model: "gpt"},
		{BaseURL: "https://localhost/v1", Model: "gpt"},
		{Model: "gpt"},
		{Provider: "ollama-cloud", BaseURL: "https://ollama.com", Model: "gpt"}, // no API key
	} {
		if CheckOwn(bad) == nil {
			t.Errorf("CheckOwn(%+v) accepted", bad)
		}
	}
}

func TestSetMaximums(t *testing.T) {
	for _, c := range []struct {
		name             string
		ctxMax, outMax   int
		setCtx, setOut   bool
		wantCtx, wantOut int
	}{
		{"both reported", 200000, 64000, true, true, 200000, 64000},
		{"window only: half for output", 262144, 0, true, true, 262144, 131072},
		{"output cap above half the window", 32768, 32768, true, true, 32768, 16384},
		{"nothing reported", 0, 0, true, true, FallbackContextTokens, FallbackOutputTokens},
		{"only output blank", 0, 8192, false, true, 50000, 8192},
		{"only context blank", 128000, 0, true, false, 128000, 1000},
		// The context kept (50000 here, below; 131072 in the review) is
		// larger than the server's window: output is half the server's.
		{"only output blank, smaller window", 40960, 0, false, true, 50000, 20480},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := NewLLM()
			l.ContextTokens, l.MaxOutputTokens = 50000, 1000
			l.SetMaximums(c.ctxMax, c.outMax, c.setCtx, c.setOut)
			if l.ContextTokens != c.wantCtx || l.MaxOutputTokens != c.wantOut {
				t.Errorf("limits = %d/%d, want %d/%d", l.ContextTokens, l.MaxOutputTokens, c.wantCtx, c.wantOut)
			}
		})
	}
	if d := NewLLM(); d.ContextTokens != FallbackContextTokens || d.MaxOutputTokens != FallbackOutputTokens {
		t.Errorf("a new model's limits = %d/%d", d.ContextTokens, d.MaxOutputTokens)
	}
}

// TestProviders: every provider has a label; hosted ones need a key; the
// ChatGPT plan takes none, is pinned to OpenAI's address, and needs a
// sign-in; a sign-in doesn't outlive a change of provider.
func TestProviders(t *testing.T) {
	for _, p := range Providers {
		if p.ID == "" || p.Label == "" {
			t.Errorf("provider %+v has no ID or label", p)
		}
		if _, ok := ProviderInfo(p.ID); !ok {
			t.Errorf("ProviderInfo(%q) not found", p.ID)
		}
	}
	for _, id := range []string{ProviderOpenRouter, ProviderAnthropic, ProviderOpenAI, "ollama-cloud"} {
		if p, _ := ProviderInfo(id); !p.Key || p.Base == "" {
			t.Errorf("%s: %+v, want a key and a default address", id, p)
		}
		m := Models{Configs: []LLM{{Provider: id, Model: "x"}}}
		m.Normalize()
		if c := m.Configs[0]; c.BaseURL != DefaultBaseURL(id) {
			t.Errorf("%s: base URL %q", id, c.BaseURL)
		}
		if issues := m.Issues(); len(issues) != 1 || !strings.Contains(issues[0], "API key") {
			t.Errorf("%s without a key: issues %v", id, issues)
		}
		if err := CheckOwn(m.Configs[0]); err == nil || !strings.Contains(err.Error(), "API key") {
			t.Errorf("%s without a key: CheckOwn = %v", id, err)
		}
		m.Configs[0].APIKey = "k"
		if issues := m.Issues(); len(issues) != 0 {
			t.Errorf("%s with a key: issues %v", id, issues)
		}
		if err := CheckOwn(m.Configs[0]); err != nil {
			t.Errorf("%s with a key: CheckOwn = %v", id, err)
		}
	}

	c := LLM{Provider: ProviderChatGPT, BaseURL: "https://evil.example.com/v1", APIKey: "sk-x", Model: "gpt-b",
		Account: "a1", AccountEmail: "dev@example.com", ChatGPTClient: "client-abc"}
	c.Normalize()
	if c.BaseURL != ChatGPTBaseURL || c.APIKey != "" || c.Account != "a1" || !c.SignedIn() {
		t.Errorf("ChatGPT plan model = %+v, want OpenAI's address, no key, its sign-in kept", c)
	}
	if err := CheckOwn(c); err != nil {
		t.Errorf("CheckOwn(ChatGPT plan) = %v", err)
	}
	out := Models{Configs: []LLM{{Provider: ProviderChatGPT, Model: "gpt-b"}}}
	out.Normalize()
	if issues := out.Issues(); len(issues) != 1 || !strings.Contains(issues[0], "Sign in with ChatGPT") {
		t.Errorf("ChatGPT plan without a sign-in: issues %v", issues)
	}
	if err := CheckOwn(out.Configs[0]); err != nil {
		t.Errorf("a ChatGPT plan model can't be added before its sign-in: %v", err)
	}
	c.Provider = ProviderOpenAI
	c.Normalize()
	if c.Account != "" || c.AccountEmail != "" || c.ChatGPTClient != "" || c.SignedIn() {
		t.Errorf("sign-in kept after the provider changed: %+v", c)
	}
	u := LLM{Provider: "something-new"}
	u.Normalize()
	if u.Provider != "lmstudio" {
		t.Errorf("unknown provider became %q", u.Provider)
	}
}

// TestCheckBaseURLUser: a user name or password in the address is refused,
// for the instance's models too, and the message doesn't repeat it.
func TestCheckBaseURLUser(t *testing.T) {
	for _, ok := range []string{"http://gpu:1234/v1", "https://api.example.com/v1/@cf"} {
		if err := CheckBaseURL(ok); err != nil {
			t.Errorf("CheckBaseURL(%s) = %v", ok, err)
		}
	}
	for _, bad := range []string{"http://svc:hunter2@gpu:1234/v1", "http://svc@gpu/v1", "http://svc:hun/hunter2@gpu/v1", "svc:hunter2@gpu/v1"} {
		c := NewLLM()
		c.Provider, c.BaseURL, c.APIKey, c.Model = "openai", bad, "k", "m"
		for name, err := range map[string]error{"CheckBaseURL": CheckBaseURL(bad), "CheckOwn": CheckOwn(c)} {
			if err == nil || strings.Contains(err.Error(), "svc") || strings.Contains(err.Error(), "hun") {
				t.Errorf("%s(%s) = %v, want an error without the user", name, bad, err)
			}
		}
	}
}
