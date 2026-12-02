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
		delay  bool
		force  bool
		probes string
	}{
		{name: "healthy", probes: "--version\n-dumpmachine\n"},
		{name: "readiness_timeout", delay: true, probes: "--version\n--version\n-dumpmachine\n"},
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
			t.Setenv("TRESTLE_TEST_CXX_DELAY", fmt.Sprint(tc.delay))
			wrapper := filepath.Join(root, "readiness-probe-g++")
			const version = "Trestle test GCC 42.7.1"
			const triple = "x86_64-trestle-linux-gnu"
			script := fmt.Sprintf(`#!/bin/sh
case "$1" in
--version)
    printf '%%s\n' "$1" >> "$TRESTLE_TEST_CXX_LOG"
    if [ "$TRESTLE_TEST_CXX_DELAY" = true ] && [ ! -f "$TRESTLE_TEST_CXX_LOG.delayed" ]; then
        : > "$TRESTLE_TEST_CXX_LOG.delayed"
        exec sleep 30
    fi
    printf '%%s\n' '%s'
    ;;
-dumpmachine)
    printf '%%s\n' "$1" >> "$TRESTLE_TEST_CXX_LOG"
    printf '%%s\n' '%s'
    ;;
*)
    exec "$TRESTLE_TEST_REAL_CXX" "$@"
    ;;
esac
`, version, triple)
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
