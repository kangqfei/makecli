package skillgithub

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	ErrNetwork  = errors.New("github_fetch_failed: GitHub unavailable; check the public repository, network or proxy")
	ErrProtocol = errors.New("github_fetch_failed: invalid or incomplete Git v2 response")
	ErrLimit    = errors.New("github_fetch_limit: GitHub transfer or object limit exceeded")
)

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"),
}

var errNonPublic = fmt.Errorf("%w: GitHub resolved to a disallowed address", ErrNetwork)

// Local TUN clients (Clash, Surge, Mihomo) use RFC 2544 addresses as DNS
// placeholders. Only the anonymous, TLS-verified github.com endpoint uses this policy.
var tunFakeIP = netip.MustParsePrefix("198.18.0.0/15")

func allowedGitHubIP(a netip.Addr) bool {
	a = a.Unmap()
	for _, prefix := range nonPublic {
		if prefix.Contains(a) {
			return false
		}
	}
	return a.IsGlobalUnicast() && !a.IsPrivate()
}

// Some TUN resolvers also provide a ULA alongside the synthetic IPv4
// address. Never dial the ULA. Any other disallowed answer rejects the set.
func checkedGitHubIPs(ips []netip.Addr) ([]netip.Addr, error) {
	allowed := make([]netip.Addr, 0, len(ips))
	var fake, ula bool
	for _, addr := range ips {
		ip := addr.Unmap()
		if ip.Is6() && ip.IsPrivate() {
			ula = true
			continue
		}
		if !allowedGitHubIP(ip) {
			return nil, errNonPublic
		}
		fake = fake || tunFakeIP.Contains(ip)
		allowed = append(allowed, ip)
	}
	if len(allowed) == 0 || ula && !fake {
		return nil, errNonPublic
	}
	return allowed, nil
}

// Only a proxy explicitly configured in the environment may resolve the origin
// on our behalf. Direct requests dial the checked address, never a second lookup.
func anonymousClient() *http.Client {
	d := &net.Dialer{Timeout: 8 * time.Second}
	tr := &http.Transport{
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, ServerName: "github.com"},
		TLSHandshakeTimeout:    8 * time.Second,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
		ForceAttemptHTTP2:      true,
	}
	proxy, proxyErr := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: "github.com"}})
	if proxy != nil || proxyErr != nil {
		tr.Proxy = http.ProxyFromEnvironment
		if proxy != nil && proxy.Scheme == "https" {
			// Authenticate the proxy itself with its own hostname before CONNECT.
			// The inner TLS connection still uses the fixed GitHub server name.
			tr.DialTLSContext = (&tls.Dialer{NetDialer: d, Config: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: proxy.Hostname()}}).DialContext
		}
	} else {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "github.com:443" {
				return nil, ErrNetwork
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", "github.com")
			if err != nil {
				return nil, ErrNetwork
			}
			ips, err = checkedGitHubIPs(ips)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), "443"))
				if err == nil {
					return conn, nil
				}
			}
			return nil, ErrNetwork
		}
	}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type session struct {
	client    *http.Client
	origin    string
	remaining int64
	calls     int
}

func (s *session) exchange(ctx context.Context, cmd string, args ...string) ([]byte, error) {
	s.calls++
	if s.calls > 4 || s.remaining <= 0 {
		return nil, ErrLimit
	}
	method, endpoint := http.MethodGet, s.origin+"/info/refs?service=git-upload-pack"
	limit := int64(64 << 10)
	var body bytes.Buffer
	if cmd != "" {
		method, endpoint = http.MethodPost, s.origin+"/git-upload-pack"
		packet := func(value string) { fmt.Fprintf(&body, "%04x%s\n", len(value)+5, value) }
		packet("command=" + cmd)
		body.WriteString("0001")
		for _, arg := range args {
			packet(arg)
		}
		body.WriteString("0000")
		limit = 1 << 20
		if cmd == "fetch" {
			limit = s.remaining
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, &body)
	if err != nil {
		return nil, ErrNetwork
	}
	req.Header.Set("Git-Protocol", "version=2")
	req.Header.Set("User-Agent", "git/makecli")
	if cmd != "" {
		req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
		req.Header.Set("Accept", "application/x-git-upload-pack-result")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, errNonPublic) {
			return nil, errNonPublic
		}
		return nil, ErrNetwork
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w (HTTP %d)", ErrNetwork, resp.StatusCode)
	}
	limit = min(limit, s.remaining)
	if resp.ContentLength > limit {
		return nil, ErrLimit
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, ErrNetwork
	}
	if int64(len(data)) > limit {
		return nil, ErrLimit
	}
	s.remaining -= int64(len(data))
	return data, nil
}

// A command response ends in a flush packet. A delimiter separates sections.
func packets(data []byte, visit func([]byte) error) error {
	for len(data) >= 4 {
		n := 0
		for _, b := range data[:4] {
			i := strings.IndexByte("0123456789abcdef", b)
			if i < 0 {
				return ErrProtocol
			}
			n = n*16 + i
		}
		if n == 0 && len(data) == 4 {
			return nil
		}
		if n == 1 {
			data = data[4:]
			continue
		}
		if n <= 4 || n > len(data) || n > 65520 {
			return ErrProtocol
		}
		if err := visit(data[4:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return ErrProtocol
}

func (s *session) discover(ctx context.Context) error {
	data, err := s.exchange(ctx, "")
	if err != nil {
		return err
	}
	data = bytes.TrimPrefix(data, []byte("001e# service=git-upload-pack\n0000"))
	var v2, filter, shallow bool
	err = packets(data, func(b []byte) error {
		line := strings.TrimSpace(string(b))
		if line == "version 2" {
			v2 = true
		}
		if features, ok := strings.CutPrefix(line, "fetch="); ok {
			for _, f := range strings.Fields(features) {
				filter = filter || f == "filter"
				shallow = shallow || f == "shallow"
			}
		}
		return nil
	})
	if err != nil || !v2 || !filter || !shallow {
		return fmt.Errorf("%w: Git v2 partial clone unavailable", ErrProtocol)
	}
	return nil
}

func (s *session) resolve(ctx context.Context, t Source) (string, string, error) {
	if commitID.MatchString(t.ref) {
		return strings.ToLower(t.ref), t.dir, nil
	}
	args := []string{"peel"}
	explicit := strings.HasPrefix(t.ref, "refs/")
	if explicit || t.ref == "HEAD" {
		args = append(args, "ref-prefix "+t.ref)
	} else {
		args = append(args, "ref-prefix refs/heads/"+t.ref, "ref-prefix refs/tags/"+t.ref)
	}
	data, err := s.exchange(ctx, "ls-refs", args...)
	if err != nil {
		return "", "", err
	}
	full := strings.TrimSuffix(t.ref+"/"+t.dir, "/")
	best, id := "", ""
	err = packets(data, func(b []byte) error {
		fields := strings.Fields(string(b))
		if len(fields) < 2 || !commitID.MatchString(fields[0]) {
			return ErrProtocol
		}
		name := fields[1]
		if !explicit {
			name = strings.TrimPrefix(strings.TrimPrefix(name, "refs/heads/"), "refs/tags/")
		}
		if len(name) <= len(best) || (name != full && !strings.HasPrefix(full, name+"/")) {
			return nil
		}
		best, id = name, fields[0]
		for _, a := range fields[2:] {
			if peeled, ok := strings.CutPrefix(a, "peeled:"); ok {
				if !commitID.MatchString(peeled) {
					return ErrProtocol
				}
				id = peeled
			}
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	if id == "" {
		return "", "", errors.New("github_skill_not_found: public branch or tag not found")
	}
	return id, strings.TrimPrefix(strings.TrimPrefix(full, best), "/"), nil
}
