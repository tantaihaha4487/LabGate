package machine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"labgate/internal/config"
)

var tailscaleIPv4 = netip.MustParsePrefix("100.64.0.0/10")

const maxMachineAPIBody = 4096

// plaintextTarget pins localhost and permits only IPv4 on either the loopback
// network or the Tailscale address range.
func plaintextTarget(ctx context.Context, host string, lookup func(context.Context, string) (netip.Addr, error)) (netip.Addr, bool, error) {
	if host == "localhost" {
		return netip.MustParseAddr("127.0.0.1"), false, nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4() && ip.IsLoopback() {
			return ip, false, nil
		}
		if tailscaleIPv4.Contains(ip) {
			return ip, true, nil
		}
		return netip.Addr{}, false, errors.New("HTTP machine API requires loopback or Tailscale; use HTTPS")
	}
	ip, err := lookup(ctx, host)
	if err == nil && tailscaleIPv4.Contains(ip) {
		return ip, true, nil
	}
	return netip.Addr{}, false, errors.New("HTTP machine API hostname must identify a Tailscale peer; use HTTPS")
}

func machineAPITransport(ctx context.Context, origin *url.URL) (*http.Transport, error) {
	dialer := &net.Dialer{}
	transport := &http.Transport{DisableKeepAlives: true, ForceAttemptHTTP2: true, DialContext: dialer.DialContext}
	if origin.Scheme == "https" {
		return transport, nil
	}

	ip, tailnet, err := plaintextTarget(ctx, origin.Hostname(), lookupTailnetHost)
	if err != nil {
		return nil, err
	}
	port := origin.Port()
	if port == "" {
		port = "80"
	}
	if tailnet {
		if _, err := os.Stat("/sys/class/net/tailscale0/tun_flags"); err != nil {
			return nil, errors.New("HTTP machine API requires the Tailscale kernel interface; use HTTPS")
		}
		dialer.ControlContext = func(_ context.Context, _, _ string, socket syscall.RawConn) error {
			var bindErr error
			if err := socket.Control(func(fd uintptr) {
				bindErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, "tailscale0")
			}); err != nil {
				return err
			}
			return bindErr
		}
	}
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		// Pin the vetted address so the transport cannot re-resolve a name or
		// fall back to a different route after the policy check.
		return dialer.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
	}
	return transport, nil
}

func machineAPIRequest(ctx context.Context, origin, method, path, token, proof string, body []byte) ([]byte, int, error) {
	if !config.Origin(origin) || strings.HasSuffix(origin, ":") {
		return nil, 0, errors.New("invalid machine API origin")
	}
	originURL, err := url.Parse(origin)
	if err != nil {
		return nil, 0, errors.New("invalid machine API origin")
	}
	transport, err := machineAPITransport(ctx, originURL)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, errors.New("invalid machine API request")
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if proof != "" {
		req.Header.Set("X-LabGate-Enrollment-Proof", proof)
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, errors.New("machine API connection failed; check the origin and transport")
	}
	defer res.Body.Close()
	response, err := io.ReadAll(io.LimitReader(res.Body, maxMachineAPIBody+1))
	if err != nil || len(response) > maxMachineAPIBody {
		return nil, res.StatusCode, errors.New("invalid or oversized machine API response")
	}
	return response, res.StatusCode, nil
}

// InstallerAPI exposes only the fixed machine API operations used by the
// packaged installer. Any bearer or enrollment proof is supplied on stdin.
func InstallerAPI(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	return installerAPI(ctx, args, input, output, machineAPIRequest)
}

func installerAPI(ctx context.Context, args []string, input io.Reader, output io.Writer, request func(context.Context, string, string, string, string, string, []byte) ([]byte, int, error)) error {
	if len(args) != 2 {
		return errors.New("invalid installer API operation")
	}
	operation, origin := args[0], args[1]
	method, path := http.MethodGet, "/api/health"
	var token, proof string
	var requestBody []byte
	if operation != "health" {
		path = "/api/admin/register-machine"
		raw, err := io.ReadAll(io.LimitReader(input, maxMachineAPIBody+515))
		if err != nil || len(raw) > maxMachineAPIBody+514 {
			return errors.New("invalid installer API input")
		}
		switch operation {
		case "readiness":
			token = string(bytes.TrimSuffix(raw, []byte("\n")))
		case "register":
			fields := bytes.SplitN(raw, []byte("\n"), 3)
			if len(fields) != 3 || len(fields[2]) == 0 || len(fields[2]) > maxMachineAPIBody || !config.ValidBearer(string(fields[1])) {
				return errors.New("invalid installer enrollment input")
			}
			method, token, proof, requestBody = http.MethodPost, string(fields[0]), string(fields[1]), fields[2]
		default:
			return errors.New("invalid installer API operation")
		}
		if !config.ValidBearer(token) {
			return errors.New("invalid registration secret")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	response, status, err := request(ctx, origin, method, path, token, proof, requestBody)
	if err != nil {
		return err
	}
	if status == http.StatusConflict && operation == "register" {
		return errors.New("machine identity already exists or conflicts; check the administrator console before retrying")
	}
	if status != http.StatusOK {
		return errors.New("installer API request was not accepted")
	}
	_, err = output.Write(response)
	return err
}
