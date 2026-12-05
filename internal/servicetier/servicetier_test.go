package servicetier

import "testing"

func TestSplitModel(t *testing.T) {
	cases := []struct{ model, base, tier string }{
		{"claude-opus-5:fast", "claude-opus-5", Fast},
		{"gpt-6.2-sol:ultrafast", "gpt-6.2-sol", Ultrafast},
		{"gpt-5.5:fast(high)", "gpt-5.5(high)", Fast},
		{"gpt-5.5(high)", "gpt-5.5(high)", ""},
		{"gpt-5.5:slow", "gpt-5.5:slow", ""},
		{":fast", ":fast", ""},
	}
	for _, tc := range cases {
		if base, tier := SplitModel(tc.model); base != tc.base || tier != tc.tier {
			t.Fatalf("SplitModel(%q) = (%q, %q), want (%q, %q)", tc.model, base, tier, tc.base, tc.tier)
		}
	}
}

func TestFromBody(t *testing.T) {
	cases := map[string]string{
		`{"service_tier":"fast"}`:      Fast,
		`{"service_tier":"Priority"}`:  Fast,
		`{"service_tier":"ultrafast"}`: Ultrafast,
		`{"speed":"fast"}`:             Fast,
		`{"service_tier":"flex"}`:      "",
		`{"service_tier":"default"}`:   "",
		`{"service_tier":"auto"}`:      "",
		`{}`:                           "",
	}
	for body, want := range cases {
		if got := FromBody([]byte(body)); got != want {
			t.Fatalf("FromBody(%s) = %q, want %q", body, got, want)
		}
	}
}

func TestCopyBody(t *testing.T) {
	out := CopyBody([]byte(`{"model":"X"}`), []byte(`{"service_tier":"priority","speed":"fast","other":1}`))
	if string(out) != `{"model":"X","service_tier":"priority","speed":"fast"}` {
		t.Fatalf("CopyBody = %s", out)
	}
}
