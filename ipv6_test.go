package main

import (
	"testing"
	"time"
)

func TestListenAddrForAlwaysIPv4(t *testing.T) {
	cases := []struct {
		addr        string
		wantNetwork string
		wantBind    string
		wantErr     bool
	}{
		{"0.0.0.0:18099", "tcp4", "0.0.0.0:18099", false},
		{":18099", "tcp4", "0.0.0.0:18099", false},
		{"[::]:18099", "tcp4", "0.0.0.0:18099", false},
		{"127.0.0.1:18099", "tcp4", "127.0.0.1:18099", false},
		{"[::1]:18099", "", "", true},
	}
	for _, c := range cases {
		netw, bind, err := listenAddrFor(c.addr)
		if c.wantErr {
			if err == nil {
				t.Errorf("listenAddrFor(%q): expected error", c.addr)
			}
			continue
		}
		if err != nil {
			t.Errorf("listenAddrFor(%q): unexpected error: %v", c.addr, err)
			continue
		}
		if netw != c.wantNetwork || bind != c.wantBind {
			t.Errorf("listenAddrFor(%q) = (%q, %q), want (%q, %q)", c.addr, netw, bind, c.wantNetwork, c.wantBind)
		}
	}
}

func TestCompactDuration(t *testing.T) {
	cases := map[time.Duration]string{
		168 * time.Hour:            "168h",
		10 * time.Minute:           "10m",
		30 * time.Second:           "30s",
		time.Hour + 30*time.Minute: "1h30m",
		time.Hour + 5*time.Second:  "1h5s",
		1500 * time.Millisecond:    "1s500ms",
		0:                          "0s",
	}
	for d, want := range cases {
		if got := compactDuration(d); got != want {
			t.Errorf("compactDuration(%v) = %q, want %q", d, got, want)
		}
	}
}
