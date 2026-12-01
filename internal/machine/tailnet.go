package machine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"golang.org/x/sys/unix"
)

type tailnetPeer struct {
	DNSName      string
	TailscaleIPs []netip.Addr
}

type tailnetStatus struct {
	MagicDNSSuffix string
	CurrentTailnet *struct{ MagicDNSSuffix string }
	Self           tailnetPeer
	Peer           map[string]tailnetPeer
}

func (s tailnetStatus) addressForName(host string) (netip.Addr, error) {
	if !strings.Contains(host, ".") {
		suffix := s.MagicDNSSuffix
		if s.CurrentTailnet != nil && s.CurrentTailnet.MagicDNSSuffix != "" {
			suffix = s.CurrentTailnet.MagicDNSSuffix
		}
		host += "." + strings.Trim(suffix, ".")
	}
	var result netip.Addr
	peers := make([]tailnetPeer, 0, len(s.Peer)+1)
	peers = append(peers, s.Self)
	for _, peer := range s.Peer {
		peers = append(peers, peer)
	}
	for _, peer := range peers {
		if !strings.EqualFold(strings.TrimSuffix(peer.DNSName, "."), host) {
			continue
		}
		for _, ip := range peer.TailscaleIPs {
			if !tailscaleIPv4.Contains(ip) {
				continue
			}
			if result.IsValid() && result != ip {
				return netip.Addr{}, errors.New("ambiguous Tailscale peer name")
			}
			result = ip
		}
	}
	if !result.IsValid() {
		return result, errors.New("no matching Tailscale IPv4 peer")
	}
	return result, nil
}

func lookupTailnetHost(ctx context.Context, host string) (netip.Addr, error) {
	dialer := &net.Dialer{}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, "unix", "/var/run/tailscale/tailscaled.sock")
		if err != nil {
			return nil, err
		}
		socket, err := conn.(*net.UnixConn).SyscallConn()
		if err != nil {
			conn.Close()
			return nil, err
		}
		var cred *unix.Ucred
		var credErr error
		err = socket.Control(func(fd uintptr) {
			cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		})
		if err != nil || credErr != nil || cred == nil || cred.Uid != 0 {
			conn.Close()
			return nil, errors.New("Tailscale daemon must be a local root peer")
		}
		return conn, nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status", nil)
	if err != nil {
		return netip.Addr{}, err
	}
	// RoundTrip has no redirects and cannot leave the local Unix socket.
	res, err := transport.RoundTrip(req)
	if err != nil {
		return netip.Addr{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return netip.Addr{}, errors.New("could not read local Tailscale status")
	}
	var status tailnetStatus
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&status); err != nil {
		return netip.Addr{}, err
	}
	return status.addressForName(host)
}
