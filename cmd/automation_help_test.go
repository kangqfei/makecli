package cmd

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// Exercise the rendered help and parse its examples without running any actions.
func TestAutomationHelpExamples(t *testing.T) {
	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "makecli"}
		root.AddCommand(newAutomationCmd())
		installUsageTemplate(root)
		return root
	}
	for _, path := range []string{"automation", "automation create", "automation validate", "automation get", "automation list", "automation update", "automation enable", "automation disable", "automation run", "automation run list", "automation run get", "automation run retry", "automation run replay"} {
		t.Run(path, func(t *testing.T) {
			root := newRoot()
			c, _, err := root.Find(strings.Fields(path))
			if err != nil || c.CommandPath() != "makecli "+path {
				t.Fatalf("missing %s: %v", path, err)
			}
			var buf bytes.Buffer
			root.SetOut(&buf)
			if err := c.Help(); err != nil {
				t.Fatal(err)
			}
			if c.Example == "" || !strings.Contains(buf.String(), "EXAMPLES") {
				t.Fatal("missing user-facing example")
			}
			for _, line := range strings.Split(c.Example, "\n") {
				args := strings.Fields(line)
				if len(args) < 3 || args[0] != "makecli" {
					t.Fatalf("invalid example: %s", line)
				}
				leaf, rest, err := newRoot().Find(args[1:])
				if err != nil || leaf.HasSubCommands() || (!c.HasSubCommands() && leaf.CommandPath() != c.CommandPath()) {
					t.Fatalf("incorrect example target: %s", line)
				}
				if err := leaf.ParseFlags(rest); err != nil {
					t.Fatal(err)
				}
				if err := leaf.ValidateArgs(leaf.Flags().Args()); err != nil {
					t.Fatal(err)
				}
				if err := leaf.ValidateRequiredFlags(); err != nil {
					t.Fatal(err)
				}
				if role := leaf.Flag("appRole"); role.DefValue != "beta" {
					t.Fatalf("unexpected default app environment: %s", line)
				}
			}
		})
	}
}

func TestAutomationGroupArguments(t *testing.T) {
	for _, path := range []string{"automation", "automation run"} {
		for _, suffix := range []string{"", " --help", " unknown-op", " unknown-op 6819 --app demo --appRole beta --output json"} {
			t.Run(path+suffix, func(t *testing.T) {
				root := &cobra.Command{Use: "makecli", SilenceErrors: true}
				root.AddCommand(newAutomationCmd())
				var out bytes.Buffer
				root.SetOut(&out)
				root.SetErr(&out)
				root.SetArgs(strings.Fields(path + suffix))
				err := root.Execute()
				if strings.Contains(suffix, "unknown-op") {
					if err == nil || !strings.Contains(err.Error(), "unknown-op") || out.Len() != 0 {
						t.Fatalf("expected unknown command error without help, got err=%v output=%q", err, out.String())
					}
					return
				}
				if err != nil || !strings.Contains(out.String(), "makecli "+path+" [command]") {
					t.Fatalf("expected group help, got err=%v output=%q", err, out.String())
				}
			})
		}
	}
}

func TestAutomationActivationExamples(t *testing.T) {
	for _, path := range []string{"../README.md", "../docs/automation.md"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			if strings.HasPrefix(line, "makecli automation enable ") && !strings.Contains(line, "--confirm") {
				t.Errorf("%s: missing confirmation: %s", path, line)
			}
		}
	}
}
