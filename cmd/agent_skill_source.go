// Skill input selection is lexical. Neither push nor manifest parsing calls GitHub.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/skillgithub"
	"github.com/spf13/cobra"
)

const skillSourceHelp = "auto (local paths or public GitHub links), local, or github (owner/repo[/dir])"

func resolveSkillInput(input, mode string) (skillgithub.Source, error) {
	remote, err := skillgithub.Remote(input, mode)
	if err != nil || !remote {
		return skillgithub.Source{}, err
	}
	src, err := skillgithub.Parse(input)
	if err != nil || containsSecretText(src.URL) {
		return skillgithub.Source{}, skillgithub.ErrURL
	}
	return src, nil
}

func localSkillInput(input, mode string) (api.PluginSource, []string, error) {
	src, files, err := skillSource(input)
	if mode == "auto" && errors.Is(err, os.ErrNotExist) {
		if _, parseErr := skillgithub.Parse(input); parseErr == nil {
			return src, nil, fmt.Errorf("%w; relative paths are local, use gh:owner/repo or --source github for a public repository", err)
		}
	}
	return src, files, err
}

func skillValidateCommand(fetch func(context.Context, skillgithub.Source) (skillgithub.Package, error)) *cobra.Command {
	var mode string
	cmd := &cobra.Command{Use: "validate <path|url>", Short: "Check a local Skill or fetch a public GitHub Skill anonymously (no Make login or --app)",
		Long:    "No Make login or --app required. Local paths are checked offline. Public GitHub links use anonymous Git over HTTPS (supports HTTPS_PROXY). GitHub tree, blob and raw SKILL.md links select the whole directory. Use pinnedUrl for push --dry-run to run the Make security scan.",
		Example: "  makecli agent skill validate gh:owner/repo/skills/demo\n  makecli agent skill validate https://github.com/owner/repo/tree/main/skills/demo",
		Args:    cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			src, err := resolveSkillInput(args[0], mode)
			if err != nil {
				return err
			}
			if src.URL == "" {
				source, files, err := localSkillInput(args[0], mode)
				if err != nil {
					return err
				}
				notifyAgentValidated()
				return writeJSON(map[string]any{"files": files, "count": len(files), "sourceKind": source.Kind, "base64Length": len(source.Archive)})
			}
			pkg, err := fetch(cmd.Context(), src)
			if err != nil {
				var sub *skillgithub.Subdirs
				if errors.As(err, &sub) {
					for _, candidate := range sub.Candidates {
						if containsSecretText(candidate.Subdir) {
							return fmt.Errorf("sensitive directory name in GitHub Skill")
						}
					}
					if writeErr := writeJSON(map[string]any{"sourceKind": "github", "reason": "github_skill_subdir_required", "resolvedCommit": pkg.Commit, "candidates": sub.Candidates}); writeErr != nil {
						return writeErr
					}
				}
				if errors.Is(err, skillgithub.ErrNetwork) || errors.Is(err, skillgithub.ErrProtocol) || errors.Is(err, skillgithub.ErrLimit) || errors.Is(err, context.DeadlineExceeded) {
					return fmt.Errorf("%w; for server-side preview use makecli agent skill push \"<url>\" --dry-run --app <appKey>", err)
				}
				return err
			}
			limits := packageLimits{}
			files := make([]string, 0, len(pkg.Files))
			for _, file := range pkg.Files {
				if containsSecretText(file.Path) {
					return fmt.Errorf("sensitive file name in GitHub Skill")
				}
				if err := checkSkillFile(&limits, file.Path, file.Data); err != nil {
					return err
				}
				files = append(files, file.Path)
			}
			if !limits.entry {
				return fmt.Errorf("missing root SKILL.md")
			}
			notifyAgentValidated()
			return writeJSON(map[string]any{
				"sourceKind": "github", "scope": "directory", "resolvedCommit": pkg.Commit, "subdir": pkg.Subdir, "pinnedUrl": pkg.PinnedURL, "replaceAllFiles": true,
				"files": files, "count": len(files), "size": limits.total,
				"security": map[string]string{"localCredentialCheck": "passed", "serverScan": "not_run"},
			})
		}}
	cmd.Flags().StringVar(&mode, "source", "auto", skillSourceHelp)
	return cmd
}
