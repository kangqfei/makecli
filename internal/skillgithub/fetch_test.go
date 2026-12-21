package skillgithub

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
)

type transport func(*http.Request) (*http.Response, error)

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }

func TestSmartHTTP(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("fixture requires git upload-pack")
	}
	d := t.TempDir()
	command := func(args ...string) *exec.Cmd {
		cmd := exec.Command("git", args...)
		cmd.Dir = d
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_PROTOCOL=version=2")
		return cmd
	}
	run := func(args ...string) string {
		b, err := command(args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git fixture: %v %s", err, b)
		}
		return strings.TrimSpace(string(b))
	}
	run("init", "--quiet", "--initial-branch=feature/demo")
	for _, name := range []string{"demo/SKILL.md", "demo/scripts/run.sh", "demo/.makeignore", "demo/node_modules/ignore", "other/SKILL.md", "other/big"} {
		p := filepath.Join(d, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		data := []byte(name)
		if name == "other/big" {
			data = make([]byte, 9<<20)
		}
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	run("add", ".")
	run("-c", "user.name=test", "-c", "user.email=t@example.org", "commit", "--quiet", "-m", "fixture")
	id := run("rev-parse", "HEAD")
	run("-c", "user.name=test", "-c", "user.email=t@example.org", "tag", "-a", "release/demo", "-m", "fixture")
	client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Git-Protocol") != "version=2" || r.URL.Host != "github.com" {
			t.Fatal("unexpected transport")
		}
		args := []string{"-c", "uploadpack.allowFilter=true", "-c", "uploadpack.allowAnySHA1InWant=true", "upload-pack", "--stateless-rpc"}
		switch r.URL.RequestURI() {
		case "/org/repo.git/info/refs?service=git-upload-pack":
			args = append(args, "--advertise-refs")
		case "/org/repo.git/git-upload-pack":
		default:
			t.Fatal("unexpected endpoint")
		}
		cmd := command(append(args, ".")...)
		cmd.Stdin = r.Body
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("upload-pack: %v %s", err, out)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(out))}, nil
	})}
	for _, s := range []string{"github.com/org/repo/tree/" + id + "/demo", "https://www.github.com/org/repo/blob/feature/demo/demo/SKILL.md", "raw.githubusercontent.com/org/repo/refs/heads/feature/demo/demo/SKILL.md", "org/repo/tree/refs/tags/release/demo/demo", "gh:org/repo/demo", "org/repo"} {
		source, err := Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		pkg, err := fetch(t.Context(), source, client)
		if s == "org/repo" {
			var sub *Subdirs
			if !errors.As(err, &sub) || len(sub.Candidates) != 2 || sub.Candidates[0].PinnedURL != "https://github.com/org/repo/tree/"+id+"/demo" {
				t.Fatalf("missing candidates %v", err)
			}
			continue
		}
		if err != nil || pkg.Commit != id || pkg.Subdir != "demo" || len(pkg.Files) != 2 || string(pkg.Files[1].Data) != "demo/scripts/run.sh" {
			t.Fatalf("%s: %+v %v", s, pkg, err)
		}
	}
}

func TestBoundedTransport(t *testing.T) {
	for _, ip := range []string{"::1", "127.0.0.1", "::ffff:127.0.0.1", "10.1.2.3", "100.64.0.1", "169.254.169.254", "::", "fc00::1", "fe80::1", "0.0.0.0", "0.1.2.3", "172.16.0.1", "192.168.1.1"} {
		if allowedGitHubIP(netip.MustParseAddr(ip)) {
			t.Fatal(ip)
		}
	}
	for _, ip := range []string{"140.82.112.4", "198.18.1.2", "198.19.255.255"} {
		if !allowedGitHubIP(netip.MustParseAddr(ip)) {
			t.Fatal(ip)
		}
	}
	fake := netip.MustParseAddr("198.18.1.2")
	ula := netip.MustParseAddr("fc00::1")
	for _, ips := range [][]netip.Addr{{fake, ula}, {ula, fake}} {
		got, err := checkedGitHubIPs(ips)
		if err != nil || len(got) != 1 || got[0] != fake {
			t.Fatalf("TUN answer %v: %v %v", ips, got, err)
		}
	}
	for _, ips := range [][]netip.Addr{{ula}, {fake, netip.MustParseAddr("127.0.0.1")}, {fake, ula, netip.MustParseAddr("169.254.169.254")}, {netip.MustParseAddr("140.82.112.4"), ula}} {
		if got, err := checkedGitHubIPs(ips); !errors.Is(err, errNonPublic) || len(got) != 0 {
			t.Fatalf("unexpectedly accepted %v", ips)
		}
	}
	for _, data := range []string{"", "0003", "000800", "xxxx", "00000000", "0005a"} {
		if packets([]byte(data), func([]byte) error { return nil }) == nil {
			t.Fatalf("accepted %q", data)
		}
	}
	if _, err := decodePack(context.Background(), []byte("PACK"), true); err == nil {
		t.Fatal("malformed pack accepted")
	}
	c := anonymousClient()
	cfg := c.Transport.(*http.Transport).TLSClientConfig
	if cfg == nil || cfg.MinVersion != tls.VersionTLS12 || cfg.ServerName != "github.com" || cfg.InsecureSkipVerify {
		t.Fatal("expected verified TLS 1.2+ for github.com")
	}
	c.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"https://example.org"}}, Body: http.NoBody}, nil
	})
	src, _ := Parse("org/repo")
	if _, err := fetch(t.Context(), src, c); !errors.Is(err, ErrNetwork) {
		t.Fatal(err)
	}
}

func TestGitTreeGuards(t *testing.T) {
	// A shared tree is legal. Limit candidate count independently of traversal.
	db := objects{}
	add := func(kind plumbing.ObjectType, data []byte) plumbing.Hash {
		id := plumbing.ComputeHash(kind, data)
		db[id] = object{kind, data}
		return id
	}
	line := func(mode, name string, id plumbing.Hash) []byte {
		return append([]byte(mode+" "+name+"\x00"), id[:]...)
	}
	blob := add(plumbing.BlobObject, []byte("# demo"))
	root := line("100644", "SKILL.md", blob)
	check := func(data []byte) ([]entry, error) {
		tree := add(plumbing.TreeObject, data)
		commit := add(plumbing.CommitObject, []byte("tree "+tree.String()+"\n"))
		return db.selectFiles("owner/repo", commit.String(), "")
	}
	for _, mode := range []string{"120000", "160000"} {
		if _, err := check(append(bytes.Clone(root), line(mode, "asset", blob)...)); err == nil || !strings.Contains(err.Error(), "invalid_skill_archive") {
			t.Fatal(mode, err)
		}
	}
	sub := add(plumbing.TreeObject, root)
	var dirs, files []byte
	for i := range 257 {
		name := fmt.Sprintf("skill-%03d", i)
		dirs = append(dirs, line("40000", name, sub)...)
		files = append(files, line("100644", name, blob)...)
	}
	_, err := check(dirs)
	var candidates *Subdirs
	if !errors.As(err, &candidates) || len(candidates.Candidates) != 8 {
		t.Fatal(err)
	}
	if _, err := check(append(bytes.Clone(root), dirs...)); err == nil || !strings.Contains(err.Error(), "multiple_skill_entries") {
		t.Fatal(err)
	}
	if _, err := check(append(bytes.Clone(root), files...)); err == nil || !strings.Contains(err.Error(), "skill_too_large") {
		t.Fatal(err)
	}
}

func TestTransferLimits(t *testing.T) {
	for _, length := range []int64{-1, 9} {
		c := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, ContentLength: length, Body: io.NopCloser(strings.NewReader("123456789"))}, nil
		})}
		s := session{client: c, origin: "https://github.com/o/r.git", remaining: 8}
		if _, err := s.exchange(t.Context(), "fetch"); !errors.Is(err, ErrLimit) {
			t.Fatal(err)
		}
	}
	s := session{calls: 4, remaining: 1}
	if _, err := s.exchange(t.Context(), "fetch"); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
	// One blob declares 16 MiB. Reject before reading compressed data.
	if _, err := decodePack(t.Context(), []byte("PACK\x00\x00\x00\x02\x00\x00\x00\x01\xb0\x80\x80\x40"), false); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
}
