// Package skillgithub reads one public GitHub Skill without a checkout or credentials.
package skillgithub

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	ErrURL     = errors.New("invalid public GitHub source: use https://github.com/owner/repo, a tree directory or a SKILL.md link (no credentials or query)")
	repoName   = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,99}$")
	refName    = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$")
	commitID   = regexp.MustCompile("^[a-fA-F0-9]{40}$")
	lineAnchor = regexp.MustCompile("^L[0-9]+(-L[0-9]+)?$")
	domainName = regexp.MustCompile(`(?i)^[a-z0-9-]+(?:\.[a-z0-9-]+)*\.[a-z]{2,}(?::[0-9]+)?$`)
	scheme     = regexp.MustCompile("^[a-zA-Z][a-zA-Z0-9+.-]*:")
)

type Source struct {
	URL            string
	repo, ref, dir string
}

func githubHost(host string) bool {
	switch strings.ToLower(host) {
	case "github.com", "www.github.com", "raw.githubusercontent.com":
		return true
	}
	return false
}

// Remote never probes the filesystem. Missing relative paths must stay local.
func Remote(input, mode string) (bool, error) {
	if mode != "auto" && mode != "github" && mode != "local" {
		return false, errors.New("--source must be auto, local or github")
	}
	s := strings.TrimSpace(input)
	host, _, _ := strings.Cut(s, "/")
	drive := len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))
	if drive || strings.HasPrefix(s, "\\") || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
		if mode == "github" {
			return false, ErrURL
		}
		return false, nil
	}
	if strings.Contains(s, "/") && domainName.MatchString(host) {
		if mode == "local" {
			return false, nil
		}
		if !githubHost(host) {
			return false, ErrURL
		}
	}
	if scheme.MatchString(s) || strings.Contains(host, "@") || githubHost(host) || strings.Contains(host, ":") {
		if mode == "local" {
			return false, ErrURL
		}
		return true, nil
	}
	return mode == "github", nil
}

func treeURL(repo, ref, dir string) string {
	p := "/" + repo + "/tree/" + ref
	if dir != "" {
		p += "/" + dir
	}
	return (&url.URL{Scheme: "https", Host: "github.com", Path: p}).String()
}

// Parse preserves the full ref/path suffix until the remote advertises its refs.
func Parse(input string) (Source, error) {
	s := strings.TrimPrefix(strings.TrimSpace(input), "gh:")
	if len(input) > 2048 || strings.IndexFunc(input, unicode.IsControl) >= 0 || strings.ContainsAny(s, "\\?") {
		return Source{}, ErrURL
	}
	host, _, _ := strings.Cut(s, "/")
	short := !strings.Contains(s, "://") && !githubHost(host)
	if short {
		if strings.ContainsAny(host, ".:@") || strings.ContainsAny(s, " \t@") {
			return Source{}, ErrURL
		}
		s = "https://github.com/" + s
	} else if githubHost(host) {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || !githubHost(u.Hostname()) || (u.Port() != "" && u.Port() != "443") || strings.HasSuffix(u.Host, ":") || (u.Fragment != "" && !lineAnchor.MatchString(u.Fragment)) {
		return Source{}, ErrURL
	}
	if !utf8.ValidString(u.Path) || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") || strings.ContainsAny(u.Path, "\\%:") || strings.IndexFunc(u.Path, unicode.IsControl) >= 0 {
		return Source{}, ErrURL
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), "/")
	if len(parts) < 2 {
		return Source{}, ErrURL
	}
	raw := strings.EqualFold(u.Hostname(), "raw.githubusercontent.com")
	if !raw {
		parts[1] = strings.TrimSuffix(parts[1], ".git")
	}
	if !repoName.MatchString(parts[0]) || !repoName.MatchString(parts[1]) {
		return Source{}, ErrURL
	}
	t := Source{repo: strings.Join(parts[:2], "/"), ref: "HEAD"}
	tail := parts[2:]
	switch {
	case raw:
	case len(tail) == 0:
		t.URL = "https://github.com/" + t.repo
		return t, nil
	case tail[0] == "tree" || tail[0] == "blob":
		raw = tail[0] == "blob"
		tail = tail[1:]
	case short:
		tail = append([]string{"HEAD"}, tail...)
	default:
		return Source{}, ErrURL
	}
	if raw {
		if len(tail) < 2 || !strings.EqualFold(tail[len(tail)-1], "SKILL.md") {
			return Source{}, ErrURL
		}
		tail = tail[:len(tail)-1]
	}
	n := 1
	if len(tail) >= 3 && tail[0] == "refs" && (tail[1] == "heads" || tail[1] == "tags") {
		n = 3
	}
	if len(tail) < n || !refName.MatchString(tail[n-1]) || strings.Contains(tail[n-1], "..") || len(tail)-n > 16 {
		return Source{}, ErrURL
	}
	for _, p := range tail[n:] {
		if p == "" || strings.HasPrefix(p, ".") {
			return Source{}, ErrURL
		}
	}
	t.ref = strings.Join(tail[:n], "/")
	t.dir = strings.Join(tail[n:], "/")
	t.URL = treeURL(t.repo, t.ref, t.dir)
	if len(t.URL) > 2048 {
		return Source{}, ErrURL
	}
	return t, nil
}
