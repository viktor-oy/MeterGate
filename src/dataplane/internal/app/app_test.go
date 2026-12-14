package app

import "testing"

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
