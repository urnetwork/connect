// Builds connect as a module outside our repositories gets it.
//
// go.mod replaces some modules with our own versions of them, and go ignores a
// dependency's replace lines. A module that requires a published connect
// therefore builds it with the public gvisor, sctp and yamux, and a call of
// something only ours have breaks its build while every build of ours passes
// (EnableCarrierPacing, 2026-12-03 to 2026-12-22). So connect asks for such a
// thing through an interface, and has to work without it.
//
// Our modules under names of their own (github.com/urnetwork/...) are not in
// question: a published connect requires their published versions, and gets them.
package publicmodules

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const ownModulePrefix = "github.com/urnetwork/"

type moduleVersion struct {
	Path    string
	Version string
}

// What `go mod edit -json` tells of a go.mod.
type moduleFile struct {
	Module  moduleVersion
	Go      string
	Require []moduleVersion
	Replace []struct {
		Old moduleVersion
		New moduleVersion
	}
}

// An empty project that requires connect builds every package of it that can be
// imported, with the public version of each module go.mod replaces.
func TestConnectBuildsWithPublicModules(t *testing.T) {
	goPath := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goPath); err != nil {
		t.Fatalf("go toolchain: %v", err)
	}
	repositoryDir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	env := append(os.Environ(), "GOWORK=off")
	runGo := func(dir string, arguments ...string) string {
		t.Helper()
		command := exec.CommandContext(t.Context(), goPath, arguments...)
		command.Dir = dir
		command.Env = env
		var stderr strings.Builder
		command.Stderr = &stderr
		stdout, err := command.Output()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(arguments[:min(3, len(arguments))], " "), err, stderr.String())
		}
		return string(stdout)
	}
	if strings.TrimSpace(runGo(repositoryDir, "env", "GOPROXY")) == "off" {
		// nothing is downloaded, and go checked what the module cache holds
		// when it was. A module the cache lacks fails the build by its name
		env = append(env, "GOSUMDB=off")
	}

	var connect moduleFile
	if err := json.Unmarshal([]byte(runGo(repositoryDir, "mod", "edit", "-json")), &connect); err != nil {
		t.Fatal(err)
	}
	replaced := map[string]moduleVersion{}
	publicPaths := []string{}
	for _, replace := range connect.Replace {
		if strings.HasPrefix(replace.Old.Path, ownModulePrefix) {
			replaced[replace.Old.Path] = replace.New
		} else {
			publicPaths = append(publicPaths, replace.Old.Path)
		}
	}
	replaced[connect.Module.Path] = moduleVersion{Path: repositoryDir}

	var project strings.Builder
	fmt.Fprintf(&project, "module outside.example/project\n\ngo %s\n\n", connect.Go)
	fmt.Fprintf(&project, "require %s v0.0.0\n", connect.Module.Path)
	for _, require := range connect.Require {
		fmt.Fprintf(&project, "require %s %s\n", require.Path, require.Version)
	}
	for path, target := range replaced {
		if target.Version == "" && !filepath.IsAbs(target.Path) {
			target.Path = filepath.Join(repositoryDir, target.Path)
		}
		fmt.Fprintf(&project, "replace %s => %s %s\n", path, strconv.Quote(target.Path), target.Version)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "go.mod"), []byte(project.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	sums, err := os.ReadFile(filepath.Join(repositoryDir, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "go.sum"), sums, 0o644); err != nil {
		t.Fatal(err)
	}

	// connect's go.sum does not list the public versions, so go adds them (-mod=mod)
	packages := []string{}
	for line := range strings.Lines(runGo(projectDir, "list", "-mod=mod", "-f", "{{if or .GoFiles .CgoFiles}}{{.Name}} {{.ImportPath}}{{end}}", connect.Module.Path+"/...")) {
		name, path, _ := strings.Cut(strings.TrimSpace(line), " ")
		if path != "" && name != "main" && !strings.Contains(path+"/", "/internal/") {
			packages = append(packages, path)
		}
	}
	if len(packages) == 0 {
		t.Fatal("no packages of connect to build")
	}
	runGo(projectDir, append([]string{"build", "-mod=mod"}, packages...)...)

	for _, path := range publicPaths {
		module := strings.TrimSpace(runGo(projectDir, "list", "-mod=mod", "-m", "-f", "{{.Version}}{{with .Replace}} replaced by {{.Path}}{{end}}", path))
		if strings.Contains(module, "replaced") {
			t.Errorf("%s %s: the project did not build with the public module", path, module)
		}
		t.Logf("%s %s: %d packages build", path, module, len(packages))
	}
}
