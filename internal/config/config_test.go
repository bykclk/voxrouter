package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestEnvExpansionAndDefaults(t *testing.T) {
	t.Setenv("VR_KEY", "gsk_123")
	t.Setenv("VR_BUDGET", "12.5")
	t.Setenv("VR_NUMERIC_KEY", "0123")
	t.Setenv("VR_ODD_KEY", "a: b # c")
	c, err := Parse([]byte(`
providers:
  - id: groq
    type: groq
    apiKey: ${VR_KEY}
    limits:
      monthlyBudgetUSD: "${VR_BUDGET}"
      rpm: ${VR_RPM:-20}
  - id: deepgram
    type: deepgram
    apiKey: ${VR_UNSET}
  - id: numeric
    type: mock
    apiKey: "${VR_NUMERIC_KEY}"
  - id: odd
    type: mock
    apiKey: ${VR_ODD_KEY}
`))
	if err != nil {
		t.Fatal(err)
	}
	g := c.Providers[0]
	if g.APIKey != "gsk_123" || g.Limits.RPM != 20 || g.Limits.MonthlyBudgetUSD != 12.5 {
		t.Fatalf("groq = %+v", g)
	}
	if c.Providers[1].APIKey != "" || !c.Providers[1].IsEnabled() {
		t.Fatalf("unset env should give an empty key: %+v", c.Providers[1])
	}
	if c.Providers[2].APIKey != "0123" || c.Providers[3].APIKey != "a: b # c" {
		t.Fatalf("keys changed by expansion: %q %q", c.Providers[2].APIKey, c.Providers[3].APIKey)
	}
	if c.Routing.Strategy != "balanced" || c.Routing.MaxAttempts != 3 || c.Routing.Timeout.Std() != 2*time.Minute || c.Server.Addr != ":8080" {
		t.Fatalf("defaults not applied: %+v %+v", c.Routing, c.Server)
	}
}

func TestStringList(t *testing.T) {
	t.Setenv("VR_LANGS", "ru-RU, en-US,tr-TR")
	c, err := Parse([]byte(`
providers:
  - id: aws
    type: aws-transcribe
    languageOptions: ${VR_LANGS}
    languages: [ru, en]
`))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Providers[0]
	if len(p.LanguageOptions) != 3 || p.LanguageOptions[1] != "en-US" || len(p.Languages) != 2 {
		t.Fatalf("got options=%q languages=%q", p.LanguageOptions, p.Languages)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"unknown key":    "providers: [{id: a, type: mock, apikey: x}]",
		"bad strategy":   "routing: {strategy: random}\nproviders: [{id: a, type: mock}]",
		"duplicate id":   "providers: [{id: a, type: mock}, {id: a, type: mock}]",
		"reserved id":    "providers: [{id: auto, type: mock}]",
		"no providers":   "server: {addr: ':1'}",
		"bad duration":   "routing: {timeout: soon}\nproviders: [{id: a, type: mock}]",
		"shared api key": "projects: [{name: a, apiKey: k}, {name: b, apiKey: k}]\nproviders: [{id: a, type: mock}]",
		"empty api key":  "projects: [{name: a, apiKey: '${VR_NOT_SET}'}]\nproviders: [{id: a, type: mock}]",
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestExampleConfigsParse(t *testing.T) {
	t.Setenv("VOXROUTER_ADMIN_KEY", "admin")
	t.Setenv("VOXROUTER_MYAPP_KEY", "app")
	for _, f := range []string{"../../voxrouter.example.yaml", "../../voxrouter.demo.yaml"} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		c, err := Parse(raw)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if len(c.Providers) < 3 || !strings.Contains(c.Routing.Strategy, "cheapest") {
			t.Fatalf("%s: unexpected %+v", f, c.Routing)
		}
	}
}
