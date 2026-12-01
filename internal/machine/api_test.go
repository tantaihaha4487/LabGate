package machine

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

func TestPlaintextMachineTargets(t *testing.T) {
	lookup := func(_ context.Context, host string) (netip.Addr, error) {
		if host == "node.tail.example" {
			return netip.MustParseAddr("100.64.0.2"), nil
		}
		return netip.Addr{}, errors.New("unknown host")
	}
	for _, tc := range []struct {
		host, address string
		tailnet       bool
	}{
		{"localhost", "127.0.0.1", false},
		{"127.0.0.2", "127.0.0.2", false},
		{"node.tail.example", "100.64.0.2", true},
		{"100.127.255.254", "100.127.255.254", true},
		{"192.168.1.1", "", false},
		{"100.128.0.1", "", false},
		{"remote.example", "", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			ip, tailnet, err := plaintextTarget(t.Context(), tc.host, lookup)
			if tc.address == "" {
				if err == nil {
					t.Fatal("expected plaintext target to be refused")
				}
				return
			}
			if err != nil || ip.String() != tc.address || tailnet != tc.tailnet {
				t.Fatalf("unexpected target: %v %t %v", ip, tailnet, err)
			}
		})
	}
}

func TestTailnetPeerNames(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.2")
	s := tailnetStatus{MagicDNSSuffix: "tail.example", Peer: map[string]tailnetPeer{
		"local-node":  {DNSName: "node.tail.example.", TailscaleIPs: []netip.Addr{ip}},
		"shared-node": {DNSName: "node.other.example.", TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.3")}},
	}}
	for _, host := range []string{"node", "node.tail.example"} {
		if addr, err := s.addressForName(host); err != nil || addr != ip {
			t.Fatalf("trusted peer %s did not resolve: %v %v", host, addr, err)
		}
	}
	if _, err := s.addressForName("node.unrelated.example"); err == nil {
		t.Fatal("unrelated hostname resolved")
	}
	s.Peer["ambiguous"] = tailnetPeer{DNSName: "node.tail.example.", TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.4")}}
	if _, err := s.addressForName("node"); err == nil {
		t.Fatal("ambiguous tailnet name resolved")
	}
}

func TestInstallerMachineAPICompatibility(t *testing.T) {
	const registration = "synthetic-registration-credential"
	claim := strings.Repeat("a", 64)
	oldToken := strings.Repeat("b", 43)
	request := func(_ context.Context, origin, method, path, token, proof string, body []byte) ([]byte, int, error) {
		if origin != "http://127.0.0.1:3000" {
			t.Error("API origin changed")
		}
		switch {
		case path == "/api/health" && method == http.MethodGet:
			if token != "" || proof != "" {
				t.Error("health must remain unauthenticated")
			}
			return []byte("healthy"), http.StatusOK, nil
		case path == "/api/admin/register-machine" && method == http.MethodGet:
			if token != registration || proof != "" {
				t.Error("missing registration credential")
			}
			return []byte("ready"), http.StatusOK, nil
		case path == "/api/admin/register-machine" && method == http.MethodPost:
			if token != registration || proof != claim {
				t.Error("pending proof not forwarded")
			}
			if string(body) != `{"name":"Test machine"}` {
				t.Error("enrollment JSON shape changed")
			}
			return []byte(`{"webhookToken":"` + oldToken + `"}`), http.StatusOK, nil
		default:
			return nil, http.StatusNotFound, nil
		}
	}
	for _, tc := range []struct{ operation, input, expected string }{
		{"health", "", "healthy"},
		{"readiness", registration + "\n", "ready"},
		{"register", registration + "\n" + claim + "\n" + `{"name":"Test machine"}`, `{"webhookToken":"` + oldToken + `"}`},
	} {
		var out bytes.Buffer
		err := installerAPI(t.Context(), []string{tc.operation, "http://127.0.0.1:3000"}, strings.NewReader(tc.input), &out, request)
		if err != nil || out.String() != tc.expected {
			t.Fatalf("%s: expected normal API result, got %v", tc.operation, err)
		}
	}
}
