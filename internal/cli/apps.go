package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/hapyco/dygo/internal/app/manifest"
	"github.com/hapyco/dygo/internal/hookgen"
	"github.com/hapyco/dygo/internal/project"
	"github.com/hapyco/dygo/internal/runnergen"
	"github.com/spf13/cobra"
)

func newAppCommand(stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	cmd := newCommandGroup("app", "Manage dygo apps")

	cmd.AddCommand(newAppsListCommand(stdout))
	cmd.AddCommand(newAppsValidateCommand(stdout))
	cmd.AddCommand(newAppInstallCommand(stdin, stdout, stderr))

	return cmd
}

func newAppsListCommand(stdout io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List discovered dygo apps",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			root, err := workingRootPath()
			if err != nil {
				return err
			}
			apps, err := project.LoadApps(root)
			if err != nil {
				return err
			}
			if len(apps) == 0 {
				if _, err := fmt.Fprintln(stdout, "No apps found."); err != nil {
					return fmt.Errorf("write apps output: %w", err)
				}
				return nil
			}

			table := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
			if _, err := fmt.Fprintln(table, "NAME\tVERSION\tLABEL\tPATH"); err != nil {
				return fmt.Errorf("write apps header: %w", err)
			}
			for _, app := range apps {
				if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", app.Manifest.Name, app.Manifest.Version, app.Manifest.Label, filepath.ToSlash(relToWorkingRoot(app.Dir))); err != nil {
					return fmt.Errorf("write app row: %w", err)
				}
			}
			if err := table.Flush(); err != nil {
				return fmt.Errorf("flush apps output: %w", err)
			}

			return nil
		},
	}
}

func newAppsValidateCommand(stdout io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "validate",
		Short: "Validate discovered dygo apps",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			root, err := workingRootPath()
			if err != nil {
				return err
			}
			apps, err := project.LoadApps(root)
			if err != nil {
				return err
			}
			if err := validateActionWiring(root, apps); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(stdout, "%d apps are valid\n", len(apps)); err != nil {
				return fmt.Errorf("write apps validation output: %w", err)
			}
			return nil
		},
	}
}

// A custom runner owns its own wiring. Manifest-only projects do not
// need Entity metadata or a generated runner.
func validateActionWiring(root string, apps []manifest.LoadedApp) error {
	if _, err := os.Stat(filepath.Join(root, "go.mod")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	current, err := os.ReadFile(filepath.Join(root, "cmd", "dygo", "main.go"))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read runner: %w", err)
	}
	if current != nil && !runnergen.IsGeneratedSource(current) {
		return nil
	}
	hasActions, err := runnergen.HasActionPackages(root, apps)
	if err != nil {
		return err
	}
	if !hasActions && !bytes.Contains(current, []byte("EntityActions:")) {
		return nil
	}
	entities, err := project.LoadEntities(apps)
	if err != nil {
		return err
	}
	check, err := hookgen.CheckWiring(root, apps, entities, current)
	if err != nil {
		return fmt.Errorf("validate action wiring: %w", err)
	}
	if len(check.Problems) > 0 {
		return fmt.Errorf("validate action wiring: %s", strings.Join(check.Problems, "; "))
	}
	return nil
}
