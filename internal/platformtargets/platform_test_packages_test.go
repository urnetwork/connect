// Type-checks every package of the repository, with its tests, for each
// platform target the tests and builds run on. A native run type-checks only
// the host's files, so a test or file that reaches a symbol another target
// lacks (syscall.Dup2 on linux/arm64, syscall.TCP_KEEPINTVL on darwin/amd64,
// unix.Fallocate on darwin) breaks that target's suite while every run on this
// host passes.
//
// The check is opt-in: URNETWORK_TEST_PLATFORM_TARGETS=1 turns it on. The
// nightly (build/all/run.sh) runs it in connect, sdk and server with the same
// variable and the same targets. Suite runs leave it off, since a cold run
// compiles every package once per target. Run it with -count=1: go vet reads
// packages this test binary does not, so a cached pass can hide a break.
//
// This package holds only the check, so it builds on a host where the
// repository's own test packages do not: a linux-only root test file stops
// the root test binary from building on macOS, and the check still reports
// each target.
package platformtargets

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const platformTestTargetsEnvName = "URNETWORK_TEST_PLATFORM_TARGETS"

type platformTestTarget struct {
	goos   string
	goarch string
}

// linux and macOS on both architectures, the hosts developers and the test
// suites run on, and android/arm64. cgo is off, so no target needs a cross C
// toolchain. ios is left out: its test binaries link with cgo, which needs
// Xcode's toolchain. connect, sdk and server vet these same five targets.
var platformTestTargets = []platformTestTarget{
	{goos: "linux", goarch: "amd64"},
	{goos: "linux", goarch: "arm64"},
	{goos: "darwin", goarch: "arm64"},
	{goos: "darwin", goarch: "amd64"},
	{goos: "android", goarch: "arm64"},
}

// Tracked modules the check leaves out, by directory, with the reason. Every
// other module is checked, so a new one is covered without a change here.
var platformTestExcludedModuleDirReasons = map[string]string{
	"sctp":         "pion/sctp's fork: connect's packages import it, so the root module's vet compiles it for every target; no suite runs its own tests, which need a dependency set no build uses",
	"yamux":        "go-yamux's fork: connect's packages import it, so the root module's vet compiles it for every target; no suite runs its own tests, which need a dependency set no build uses",
	"vlessinterop": "the Xray-core interop check, run by hand (doc.go) and by no suite; it keeps Xray-core's dependency set apart from connect's",
}

// Runs go vet with only its build tag analyzer, the cheapest whole
// type-check, in every module the repository tracks (the root and each nested
// go.mod outside testdata) but the excluded ones, so the tools beside the root
// module are covered too. Logs one line per target, "platform target
// <target>: ok" or "platform target <target>: failed", which the nightly
// reports.
func TestPlatformTestPackagesCompile(t *testing.T) {
	if os.Getenv(platformTestTargetsEnvName) != "1" {
		t.Skipf("%s=1 type-checks every test package for every platform target", platformTestTargetsEnvName)
	}
	goPath := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goPath); err != nil {
		t.Fatalf("go toolchain: %v", err)
	}

	topLevel, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse --show-toplevel: %v", err)
	}
	repositoryDir := strings.TrimSpace(string(topLevel))
	listing, err := exec.Command("git", "-C", repositoryDir, "ls-files", "-z", "--", ":(glob)**/go.mod").Output()
	if err != nil {
		t.Fatalf("git ls-files go.mod: %v", err)
	}
	moduleDirs := []string{}
	excludedModuleDirs := []string{}
	for _, goModPath := range strings.FieldsFunc(string(listing), func(r rune) bool { return r == 0 }) {
		moduleDir := filepath.ToSlash(filepath.Dir(goModPath))
		if slices.Contains(strings.Split(moduleDir, "/"), "testdata") {
			continue
		}
		if reason, ok := platformTestExcludedModuleDirReasons[moduleDir]; ok {
			t.Logf("not vetted: %s: %s", moduleDir, reason)
			excludedModuleDirs = append(excludedModuleDirs, moduleDir)
			continue
		}
		moduleDirs = append(moduleDirs, moduleDir)
	}
	if !slices.Contains(moduleDirs, ".") {
		t.Fatalf("git ls-files lists no root go.mod: %q", moduleDirs)
	}
	for moduleDir := range platformTestExcludedModuleDirReasons {
		if !slices.Contains(excludedModuleDirs, moduleDir) {
			t.Errorf("%s is excluded but is not a tracked module", moduleDir)
		}
	}

	for _, target := range platformTestTargets {
		label := target.goos + "/" + target.goarch
		env := append(os.Environ(), "GOOS="+target.goos, "GOARCH="+target.goarch, "CGO_ENABLED=0")
		start := time.Now()
		failedModuleDirs := []string{}
		emptyModuleDirs := []string{}
		for _, moduleDir := range moduleDirs {
			command := exec.CommandContext(t.Context(), goPath, "vet", "-buildtag", "./...")
			command.Dir = filepath.Join(repositoryDir, moduleDir)
			command.Env = env
			output, err := command.CombinedOutput()
			if err == nil {
				continue
			}
			// vet fails on a module with no package for the target, which
			// has nothing to break there
			list := exec.CommandContext(t.Context(), goPath, "list", "-e", "./...")
			list.Dir = command.Dir
			list.Env = env
			if packages, listErr := list.Output(); listErr == nil && strings.TrimSpace(string(packages)) == "" {
				emptyModuleDirs = append(emptyModuleDirs, moduleDir)
				continue
			}
			failedModuleDirs = append(failedModuleDirs, moduleDir)
			t.Errorf("%s: go vet -buildtag ./... in %s: %v\n%s", label, moduleDir, err, output)
		}
		elapsed := time.Since(start).Round(time.Second)
		if len(failedModuleDirs) == 0 {
			emptyNote := ""
			if len(emptyModuleDirs) != 0 {
				emptyNote = "; no package for it in " + strings.Join(emptyModuleDirs, ", ")
			}
			t.Logf("platform target %s: ok in %s (%d modules%s)", label, elapsed, len(moduleDirs)-len(emptyModuleDirs), emptyNote)
		} else {
			t.Errorf("platform target %s: failed in %s (%s)", label, elapsed, strings.Join(failedModuleDirs, ", "))
		}
	}
}
