package app

import (
	"strings"
	"testing"
	"time"
)

func TestUpstreamAddr(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://upstream:80", "upstream:80"},
		{"http://upstream", "upstream:80"},
		{"http://upstream:8000/", "upstream:8000"},
		{"http://10.0.0.7:9000", "10.0.0.7:9000"},
		{"http://[::1]:8000", "[::1]:8000"},
		{"https://upstream:443", ""}, // no TLS to the upstream
		{"http://upstream/api", ""},  // the request URI is forwarded as is
		{"http://upstream?x=1", ""},
		{"http://user:pw@upstream", ""},
		{"upstream:80", ""},
		{"http://", ""},
		{"://bad", ""},
	}
	for _, tc := range cases {
		got, err := upstreamAddr(tc.in)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%q: accepted as %q", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestPort(t *testing.T) {
	cases := []struct {
		env        string
		set        bool
		configured int
		want       int
		wantErr    bool
	}{
		{set: false, configured: 0, want: 8080},
		{set: false, configured: 3000, want: 3000},
		{set: true, env: "", configured: 3000, want: 3000},
		{set: true, env: "0", configured: 3000, want: 0},
		{set: true, env: "9090", want: 9090},
		{set: true, env: "65536", wantErr: true},
		{set: true, env: "-1", wantErr: true},
		{set: true, env: "http", wantErr: true},
	}
	for _, tc := range cases {
		if tc.set {
			t.Setenv("TEST_PORT", tc.env)
		}
		got, err := port("TEST_PORT", tc.configured, 8080)
		if tc.wantErr != (err != nil) || (!tc.wantErr && got != tc.want) {
			t.Errorf("env %q (set %v), configured %d: got %d, %v; want %d", tc.env, tc.set, tc.configured, got, err, tc.want)
		}
	}
}

func TestShieldSettings(t *testing.T) {
	th, win, block, err := shieldSettings()
	if err != nil || th != defaultShield401s || win != defaultShieldWindow || block != defaultShieldBlockFor {
		t.Fatalf("defaults = %d %v %v %v", th, win, block, err)
	}
	t.Setenv("SHIELD_401_THRESHOLD", "7")
	t.Setenv("SHIELD_401_WINDOW", "3s")
	t.Setenv("SHIELD_BLOCK_FOR", "2m")
	if th, win, block, err = shieldSettings(); err != nil || th != 7 || win != 3*time.Second || block != 2*time.Minute {
		t.Fatalf("overrides = %d %v %v %v", th, win, block, err)
	}
	for env, bad := range map[string]string{"SHIELD_401_THRESHOLD": "-2", "SHIELD_401_WINDOW": "0s", "SHIELD_BLOCK_FOR": "later"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, bad)
			if _, _, _, err := shieldSettings(); err == nil || !strings.Contains(err.Error(), env) {
				t.Fatalf("%s=%s: err = %v", env, bad, err)
			}
		})
	}
}

func TestOverloadSettings(t *testing.T) {
	if l, err := overloadSettings(); l != nil || err != nil {
		t.Fatalf("unset = %v %v, want shedding off", l, err)
	}
	t.Setenv("OVERLOAD_MAX_INFLIGHT", "4")
	l, err := overloadSettings()
	if err != nil || l.Limit() != 4 {
		t.Fatalf("max 4 = %v %v", l, err)
	}
	for i := 0; i < 50; i++ { // the default floor of 8 is capped at the max
		l.Fail()
		l.Tick()
	}
	if l.Limit() != 4 {
		t.Fatalf("limit %d after failures, want the floor min(8, 4)", l.Limit())
	}
	for env, bad := range map[string]string{
		"OVERLOAD_MAX_INFLIGHT":      "0",
		"OVERLOAD_MIN_INFLIGHT":      "5",
		"OVERLOAD_LATENCY_TOLERANCE": "NaN",
	} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, bad)
			if _, err := overloadSettings(); err == nil || !strings.Contains(err.Error(), env) {
				t.Fatalf("%s=%s: err = %v", env, bad, err)
			}
		})
	}
}
