package main

import "testing"

func TestListenAddrForIPv6DefaultOff(t *testing.T) {
	cases := []struct {
		addr        string
		allowIPv6   bool
		wantNetwork string
		wantBind    string
		wantErr     bool
	}{
		{"0.0.0.0:18099", false, "tcp4", "0.0.0.0:18099", false},
		{":18099", false, "tcp4", "0.0.0.0:18099", false},
		{"[::]:18099", false, "tcp4", "0.0.0.0:18099", false},
		{"127.0.0.1:18099", false, "tcp4", "127.0.0.1:18099", false},
		{"[::1]:18099", false, "", "", true},
		{"0.0.0.0:18099", true, "tcp", "0.0.0.0:18099", false},
		{"[::]:18099", true, "tcp", "[::]:18099", false},
	}
	for _, c := range cases {
		netw, bind, err := listenAddrFor(c.addr, c.allowIPv6)
		if c.wantErr {
			if err == nil {
				t.Errorf("listenAddrFor(%q, %v): expected error", c.addr, c.allowIPv6)
			}
			continue
		}
		if err != nil {
			t.Errorf("listenAddrFor(%q, %v): unexpected error: %v", c.addr, c.allowIPv6, err)
			continue
		}
		if netw != c.wantNetwork || bind != c.wantBind {
			t.Errorf("listenAddrFor(%q, %v) = (%q, %q), want (%q, %q)", c.addr, c.allowIPv6, netw, bind, c.wantNetwork, c.wantBind)
		}
	}
}

func TestConfigAllowIPv6DefaultsFalse(t *testing.T) {
	c, _ := configFromDoc(configDoc{Listen: "0.0.0.0:18099"})
	if c.allowIPv6 {
		t.Fatal("allowIPv6 must default to false")
	}
	if c.docOf().AllowIPv6 {
		t.Fatal("docOf().AllowIPv6 must be false by default")
	}
}
