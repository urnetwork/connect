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
// question here: a published connect requires their published versions, and gets
// them. This test builds with the checkouts beside connect, as go.mod says. Run in
// a release's own tree, whose go.mod requires the published versions, it builds
// with those.
package publicmodules

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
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

// The systems the project is built for beside this host's: a call only ours have
// can sit in one system's files.
var projectSystems = []string{"linux", "windows"}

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
		// when it was. A module the cache lacks fails the build by its name.
		// GONOPROXY could otherwise name modules to fetch without a proxy
		env = append(env, "GOSUMDB=off", "GONOPROXY=none")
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

	// a release's module path ends in its year (/v2026), and its version starts
	// with it
	connectVersion := "v0.0.0"
	if major := path.Base(connect.Module.Path); regexp.MustCompile(`^v[0-9]+$`).MatchString(major) {
		connectVersion = major + ".0.0"
	}
	var project strings.Builder
	fmt.Fprintf(&project, "module outside.example/project\n\ngo %s\n\n", connect.Go)
	fmt.Fprintf(&project, "require %s %s\n", connect.Module.Path, connectVersion)
	for _, require := range connect.Require {
		fmt.Fprintf(&project, "require %s %s\n", require.Path, require.Version)
	}
	for replacedPath, target := range replaced {
		if target.Version == "" && !filepath.IsAbs(target.Path) {
			target.Path = filepath.Join(repositoryDir, target.Path)
		}
		fmt.Fprintf(&project, "replace %s => %s %s\n", replacedPath, strconv.Quote(target.Path), target.Version)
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
	hostEnv := env
	for _, system := range append([]string{runtime.GOOS}, projectSystems...) {
		if system != runtime.GOOS {
			env = append(slices.Clone(hostEnv), "GOOS="+system, "CGO_ENABLED=0")
		} else {
			env = hostEnv
		}
		packages := []string{}
		for line := range strings.Lines(runGo(projectDir, "list", "-mod=mod", "-f", "{{if or .GoFiles .CgoFiles}}{{.Name}} {{.ImportPath}}{{end}}", connect.Module.Path+"/...")) {
			name, importPath, _ := strings.Cut(strings.TrimSpace(line), " ")
			if importPath != "" && name != "main" && !strings.Contains(importPath+"/", "/internal/") {
				packages = append(packages, importPath)
			}
		}
		if !slices.Contains(packages, connect.Module.Path) {
			t.Fatalf("%s: connect itself is not among the %d packages to build", system, len(packages))
		}
		runGo(projectDir, append([]string{"build", "-mod=mod"}, packages...)...)
		t.Logf("%s: %d packages build", system, len(packages))
	}
	env = hostEnv

	for _, publicPath := range publicPaths {
		module := strings.TrimSpace(runGo(projectDir, "list", "-mod=mod", "-m", "-f", "{{.Version}}{{with .Replace}} replaced by {{.Path}}{{end}}", publicPath))
		if strings.Contains(module, "replaced") {
			t.Errorf("%s %s: the project did not build with the public module", publicPath, module)
		}
		t.Logf("with the public %s %s", publicPath, module)
	}
}
