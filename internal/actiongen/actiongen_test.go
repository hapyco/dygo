package actiongen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hapyco/dygo/internal/hookgen"
	"github.com/hapyco/dygo/internal/runnergen"
)

func TestGenerateAndSynchronizeActions(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"dygo.yml":           "name: test\n",
		"go.mod":             "module example.com/acme\n\ngo 1.26.2\n",
		"apps/sales/app.yml": "name: sales\nlabel: Sales\nversion: 0.1.0\n",
		"apps/sales/entities/lead/lead.entity.yml": "label: Lead\nname:\n  strategy: random\nfields:\n  - name: title\n    label: Title\n    type: text\n",
	}
	for path, body := range files {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := Generate(root, "sales", "lead", "approve", true)
	if err != nil || plan.ActionStatus != "would create" || plan.RunnerStatus != "would create" {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	if _, err := os.Stat(plan.ActionFile); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote action: %v", err)
	}
	created, err := Generate(root, "sales", "lead", "approve", false)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := os.ReadFile(created.RunnerFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{`"example.com/acme/apps/sales/entities/lead/actions/approve"`, "EntityActions: []dygo.EntityActionRegistrar", "salesleadapproveaction.Register"} {
		if !strings.Contains(string(runner), value) {
			t.Fatalf("runner missing %q: %s", value, runner)
		}
	}
	if _, err := Generate(root, "sales", "lead", "reject", false); err != nil {
		t.Fatal(err)
	}
	runner, err = os.ReadFile(created.RunnerFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Index(string(runner), "salesleadapproveaction.Register") >= strings.Index(string(runner), "salesleadrejectaction.Register") {
		t.Fatal("actions are not ordered")
	}
	// Existing action code belongs to the App and survives repeated generation.
	custom, err := os.ReadFile(created.ActionFile)
	if err != nil {
		t.Fatal(err)
	}
	custom = append(custom, []byte("\n// App-owned change.\n")...)
	if err := os.WriteFile(created.ActionFile, custom, 0644); err != nil {
		t.Fatal(err)
	}
	again, err := Generate(root, "sales", "lead", "approve", false)
	if err != nil || again.ActionStatus != "existing" || again.RunnerStatus != "unchanged" {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
	after, _ := os.ReadFile(created.ActionFile)
	if string(after) != string(custom) {
		t.Fatal("App action was overwritten")
	}
	// Build a real generated project with this checkout as its framework.
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	mod := "module example.com/acme\n\ngo 1.26.2\n\nrequire github.com/hapyco/dygo v0.0.0\nreplace github.com/hapyco/dygo => " + filepath.ToSlash(repo) + "\n"
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-mod=mod", "./...")
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated project does not compile: %v\n%s", err, output)
	}
	problems, err := hookgen.Validate(root)
	if err != nil || len(problems) != 0 {
		t.Fatalf("validation = %v, %v", problems, err)
	}
	if err := os.Remove(created.ActionFile); err != nil {
		t.Fatal(err)
	}
	problems, err = hookgen.Validate(root)
	if err != nil || len(problems) == 0 {
		t.Fatalf("missing action validation = %v, %v", problems, err)
	}
	if err := os.Remove(filepath.Dir(created.ActionFile)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runnergen.Update(root); err != nil {
		t.Fatal(err)
	}
	runner, _ = os.ReadFile(created.RunnerFile)
	if strings.Contains(string(runner), "salesleadapproveaction") || !strings.Contains(string(runner), "salesleadrejectaction.Register") {
		t.Fatal("sync did not update action registrations")
	}
}
