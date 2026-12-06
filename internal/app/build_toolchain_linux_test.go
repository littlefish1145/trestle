//go:build linux

package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"trestle/internal/policy"
	"trestle/internal/state"
	"trestle/internal/toolchain"
)

func TestBuildToolchainReadinessReuse(t *testing.T) {
	for _, tool := range []string{"ninja", "sleep"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required: %v", tool, err)
		}
	}
	compiler, err := exec.LookPath("g++")
	if err != nil {
		t.Skipf("g++ is required: %v", err)
	}
	t.Setenv("TRESTLE_TEST_REAL_CXX", compiler)

	for _, tc := range []struct {
		name   string
		fault  string
		force  bool
		probes string
	}{
		{name: "healthy", probes: "--version\n-dumpmachine\n"},
		{name: "readiness_timeout", fault: "timeout", probes: "--version\n--version\n-dumpmachine\n"},
		{name: "version_error", fault: "version_error", probes: "--version\n(no arguments)\n-dumpmachine\n--version\n-dumpmachine\n"},
		{name: "blank_version", fault: "blank_version", probes: "--version\n-dumpmachine\n--version\n-dumpmachine\n"},
		{name: "target_error", fault: "target_error", probes: "--version\n-dumpmachine\n--version\n--version\n-dumpmachine\n"},
		{name: "target_fallback", fault: "target_fallback", probes: "--version\n-dumpmachine\n--version\n"},
		{name: "force", force: true, probes: "--version\n-dumpmachine\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cache := filepath.Join(root, "inventory")
			t.Setenv("TRESTLE_TOOLCHAIN_CACHE", cache)
			if err := toolchain.NewCache(cache).Save(toolchain.Inventory{}); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(root, "probes.log")
			t.Setenv("TRESTLE_TEST_CXX_LOG", log)
			t.Setenv("TRESTLE_TEST_CXX_FAULT", tc.fault)
			wrapper := filepath.Join(root, "readiness-probe-g++")
			const version = "Trestle test GCC 42.7.1"
			const triple = "x86_64-trestle-linux-gnu"
			script := fmt.Sprintf(`#!/bin/sh
fault=$TRESTLE_TEST_CXX_FAULT
log=$TRESTLE_TEST_CXX_LOG
case "$1" in
--version)
    printf '%%s\n' "$1" >> "$log"
    if [ ! -f "$log.failed" ]; then
        case "$fault" in
        timeout) : > "$log.failed"; exec sleep 30 ;;
        version_error) : > "$log.failed"; exit 7 ;;
        blank_version) : > "$log.failed"; printf ' \t\n'; exit 0 ;;
        esac
    fi
    printf '%%s\n' '%s'
    if [ "$fault" = target_fallback ]; then
        printf 'Target: %%s\n' '%s'
    fi
    ;;
-dumpmachine)
    printf '%%s\n' "$1" >> "$log"
    if [ "$fault" = target_fallback ]; then
        exit 7
    fi
    if [ "$fault" = target_error ] && [ ! -f "$log.failed" ]; then
        : > "$log.failed"
        exit 7
    fi
    printf '%%s\n' '%s'
    ;;
'')
    printf '%%s\n' '(no arguments)' >> "$log"
    exit 8
    ;;
*)
    exec "$TRESTLE_TEST_REAL_CXX" "$@"
    ;;
esac
`, version, triple, triple)
			if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "main.cpp"), []byte("int main() { return 0; }\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "trestle.toml")
			manifest := fmt.Sprintf(`schema_version = 7
[project]
name = "readiness"
[toolchain]
cxx = %q
[targets.app]
type = "executable"
sources = ["main.cpp"]
`, wrapper)
			if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			ctx := policy.WithReadinessToolchainTimeout(t.Context(), 500*time.Millisecond)
			if err := BuildTargetsWithOptions(ctx, path, nil, true, tc.force, nil); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			generation, err := state.Load(filepath.Join(root, "build", "debug", ".trestle", "generation.json"))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.probes || generation.Toolchain.Version != version || generation.Toolchain.Target != triple {
				t.Fatalf("probes = %q, version = %q, target = %q; want %q, %q, %q",
					data, generation.Toolchain.Version, generation.Toolchain.Target, tc.probes, version, triple)
			}
		})
	}
}
