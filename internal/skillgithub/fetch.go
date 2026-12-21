package skillgithub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing"
)

type Candidate struct {
	Subdir    string `json:"subdir"`
	PinnedURL string `json:"pinnedUrl"`
}
type File struct {
	Path string
	Data []byte
}
type Package struct {
	Candidate
	Commit string
	Files  []File
}

type Subdirs struct{ Candidates []Candidate }

func (*Subdirs) Error() string {
	return "github_skill_subdir_required: select one Skill directory from candidates"
}

func Fetch(ctx context.Context, t Source) (Package, error) {
	client := anonymousClient()
	defer client.CloseIdleConnections()
	return fetch(ctx, t, client)
}

func fetch(parent context.Context, t Source, client *http.Client) (Package, error) {
	var pkg Package
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	s := session{client: client, origin: "https://github.com/" + t.repo + ".git", remaining: 30 << 20}
	if err := s.discover(ctx); err != nil {
		return pkg, err
	}
	id, dir, err := s.resolve(ctx, t)
	if err != nil {
		return pkg, err
	}
	trees, err := s.fetch(ctx, []string{id}, true)
	if err != nil {
		return pkg, err
	}
	pkg.Commit = id
	pkg.Candidate = Candidate{dir, treeURL(t.repo, id, dir)}
	if len(pkg.PinnedURL) > 2048 {
		return pkg, ErrURL
	}
	selected, err := trees.selectFiles(t.repo, id, dir)
	if err != nil {
		return pkg, err
	}
	var ids []string
	for _, f := range selected {
		ids = append(ids, f.id.String())
	}
	slices.Sort(ids)
	blobs, err := s.fetch(ctx, slices.Compact(ids), false)
	if err != nil {
		return pkg, err
	}
	total := 0
	for _, f := range selected {
		b, ok := blobs[f.id]
		if !ok {
			return pkg, ErrProtocol
		}
		total += len(b.data)
		if len(b.data) > 5<<20 || total > 20<<20 || f.name == "SKILL.md" && len(b.data) > 256<<10 {
			return pkg, errors.New("skill_too_large: file or package exceeds Skill limits")
		}
		pkg.Files = append(pkg.Files, File{f.name, b.data})
	}
	return pkg, nil
}

type entry struct {
	mode, name string
	id         plumbing.Hash
}

func (o objects) entries(id plumbing.Hash, visit func(entry) error) error {
	tree := o[id]
	if tree.kind != plumbing.TreeObject {
		return ErrProtocol
	}
	rest := tree.data
	for len(rest) > 0 {
		head, tail, ok := bytes.Cut(rest, []byte{0})
		mode, name, sep := bytes.Cut(head, []byte{' '})
		if !ok || !sep || len(tail) < 20 || len(name) == 0 || bytes.ContainsAny(name, "/\\") || !utf8.Valid(name) {
			return ErrProtocol
		}
		e := entry{string(mode), string(name), plumbing.Hash(tail[:20])}
		if e.name == "." || e.name == ".." || strings.IndexFunc(e.name, unicode.IsControl) >= 0 {
			return ErrProtocol
		}
		if err := visit(e); err != nil {
			return err
		}
		rest = tail[20:]
	}
	return nil
}

func skip(e entry) bool {
	if strings.HasPrefix(e.name, ".") || e.name == "__MACOSX" {
		return true
	}
	if e.mode == "40000" {
		switch strings.ToLower(e.name) {
		case "node_modules", "__pycache__", "venv", "target", "vendor", "dist", "build":
			return true
		}
	}
	return false
}

func (o objects) selectFiles(repo, commit, dir string) ([]entry, error) {
	c := o[plumbing.NewHash(commit)]
	line, _, _ := bytes.Cut(c.data, []byte{'\n'})
	root, ok := strings.CutPrefix(string(line), "tree ")
	if c.kind != plumbing.CommitObject || !ok || !commitID.MatchString(root) {
		return nil, ErrProtocol
	}
	tree := plumbing.NewHash(root)
	if dir != "" {
		for _, part := range strings.Split(dir, "/") {
			var child plumbing.Hash
			err := o.entries(tree, func(e entry) error {
				if e.name == part && e.mode == "40000" {
					child = e.id
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			if child.IsZero() {
				return nil, errors.New("github_skill_not_found: directory not found at this revision")
			}
			tree = child
		}
	}
	// Walk the selected tree only. Bound visits too, since trees can be shared.
	var files []entry
	var candidates []Candidate
	var found, nested, invalid bool
	visits := 0
	var walk func(plumbing.Hash, string, int) error
	walk = func(id plumbing.Hash, prefix string, depth int) error {
		return o.entries(id, func(e entry) error {
			visits++
			if visits > 100000 {
				return ErrLimit
			}
			if skip(e) || depth > 16 {
				return nil
			}
			name := prefix + e.name
			if len(name) > 2048 {
				return ErrLimit
			}
			switch e.mode {
			case "40000":
				return walk(e.id, name+"/", depth+1)
			case "100644", "100755":
			default:
				invalid = true
				return nil
			}
			if strings.EqualFold(e.name, "SKILL.md") {
				if prefix == "" {
					found = true
					name = "SKILL.md"
				} else {
					nested = true
					sub := strings.TrimSuffix(prefix, "/")
					link := treeURL(repo, commit, sub)
					if len(candidates) < 8 {
						if _, err := Parse(link); err != nil {
							return nil
						}
						candidates = append(candidates, Candidate{sub, link})
					}
				}
			} else if e.id == plumbing.ComputeHash(plumbing.BlobObject, nil) {
				return nil
			}
			e.name = name
			if len(files) <= 256 {
				files = append(files, e)
			}
			return nil
		})
	}
	if err := walk(tree, "", 1); err != nil {
		return nil, err
	}
	if !found {
		if dir == "" && len(candidates) > 0 {
			return nil, &Subdirs{candidates}
		}
		return nil, errors.New("skill_entry_missing: selected directory has no root SKILL.md")
	}
	if nested {
		return nil, errors.New("multiple_skill_entries: select one Skill directory")
	}
	if invalid {
		return nil, errors.New("invalid_skill_archive: symlinks and submodules are not allowed")
	}
	if len(files) > 256 {
		return nil, fmt.Errorf("skill_too_large: at most 256 files")
	}
	slices.SortFunc(files, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	return files, nil
}
