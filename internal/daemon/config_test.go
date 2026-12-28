/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseConfig(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
		check   func(t *testing.T, c Config)
	}{
		{
			name: "valid full config",
			yaml: `
conditionType: readiness.k8s.io/CNIReady
selector:
  namespace: kube-system
  matchLabels:
    k8s-app: cilium
minPods: 2
debounce:
  healthyThreshold: 45s
  unhealthyThreshold: 5s
`,
			check: func(t *testing.T, c Config) {
				t.Helper()
				if c.ConditionType != "readiness.k8s.io/CNIReady" {
					t.Errorf("conditionType = %q", c.ConditionType)
				}
				if c.Namespace != "kube-system" {
					t.Errorf("namespace = %q", c.Namespace)
				}
				if c.MinPods != 2 {
					t.Errorf("minPods = %d, want 2", c.MinPods)
				}
				if c.HealthyThreshold != 45*time.Second || c.UnhealthyThreshold != 5*time.Second {
					t.Errorf("thresholds = %v/%v", c.HealthyThreshold, c.UnhealthyThreshold)
				}
			},
		},
		{
			name: "defaults applied",
			yaml: `
conditionType: readiness.k8s.io/X
selector:
  matchLabels: {app: foo}
`,
			check: func(t *testing.T, c Config) {
				t.Helper()
				if c.MinPods != defaultMinPods {
					t.Errorf("minPods = %d, want default %d", c.MinPods, defaultMinPods)
				}
				if c.HealthyThreshold != defaultHealthyThreshold || c.UnhealthyThreshold != defaultUnhealthyThreshold {
					t.Errorf("default thresholds not applied: %v/%v", c.HealthyThreshold, c.UnhealthyThreshold)
				}
			},
		},
		{
			name:    "missing conditionType",
			yaml:    "selector:\n  matchLabels: {app: foo}\n",
			wantErr: true,
		},
		{
			name: "domain-qualified conditionType accepted",
			yaml: "conditionType: cilium.io/CNINetworkReady\nselector:\n  matchLabels: {app: foo}\n",
			check: func(t *testing.T, c Config) {
				t.Helper()
				if c.ConditionType != "cilium.io/CNINetworkReady" {
					t.Errorf("conditionType = %q", c.ConditionType)
				}
			},
		},
		{
			name:    "unqualified conditionType rejected (kubelet built-in shape)",
			yaml:    "conditionType: CNIReady\nselector:\n  matchLabels: {app: foo}\n",
			wantErr: true,
		},
		{
			name:    "kubelet built-in Ready rejected",
			yaml:    "conditionType: Ready\nselector:\n  matchLabels: {app: foo}\n",
			wantErr: true,
		},
		{
			name:    "dotless domain rejected",
			yaml:    "conditionType: foo/Bar\nselector:\n  matchLabels: {app: foo}\n",
			wantErr: true,
		},
		{
			name:    "lowercase condition name rejected",
			yaml:    "conditionType: example.com/ready\nselector:\n  matchLabels: {app: foo}\n",
			wantErr: true,
		},
		{
			name:    "empty condition name rejected",
			yaml:    "conditionType: example.com/\nselector:\n  matchLabels: {app: foo}\n",
			wantErr: true,
		},
		{
			name:    "empty selector rejected (would match everything)",
			yaml:    "conditionType: readiness.k8s.io/X\nselector:\n  matchLabels: {}\n",
			wantErr: true,
		},
		{
			name:    "minPods zero is fail-open and rejected",
			yaml:    "conditionType: readiness.k8s.io/X\nselector:\n  matchLabels: {app: foo}\nminPods: 0\n",
			wantErr: true,
		},
		{
			name:    "negative minPods rejected",
			yaml:    "conditionType: readiness.k8s.io/X\nselector:\n  matchLabels: {app: foo}\nminPods: -1\n",
			wantErr: true,
		},
		{
			name:    "unknown field rejected (strict)",
			yaml:    "conditionType: readiness.k8s.io/X\nselector:\n  matchLabels: {app: foo}\nbogusField: true\n",
			wantErr: true,
		},
		{
			name:    "invalid qualified name characters rejected",
			yaml:    "conditionType: example.com/Bad!Name\nselector:\n  matchLabels: {app: foo}\n",
			wantErr: true,
		},
		{
			name:    "invalid DNS subdomain rejected",
			yaml:    "conditionType: a..b/Ready\nselector:\n  matchLabels: {app: foo}\n",
			wantErr: true,
		},
		{
			name:    "invalid label value rejected",
			yaml:    "conditionType: readiness.k8s.io/X\nselector:\n  matchLabels: {app: 'invalid value with spaces'}\n",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := parseConfig("test.yaml", []byte(tt.yaml))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.check != nil {
				tt.check(t, c)
			}
		})
	}
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestConfigStoreReload(t *testing.T) {
	dir := t.TempDir()
	store := NewConfigStore(dir)

	const cniGood = "conditionType: readiness.k8s.io/CNIReady\nselector:\n  matchLabels: {k8s-app: cilium}\n"
	writeFile(t, dir, "cni.yaml", cniGood)
	writeFile(t, dir, "gpu.yaml", "conditionType: readiness.k8s.io/GPUReady\nselector:\n  matchLabels: {k8s-app: nvidia}\n")
	writeFile(t, dir, "ignored.txt", "not yaml")

	cfgs, errs := store.Reload()
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if len(cfgs) != 2 {
		t.Fatalf("got %d configs, want 2", len(cfgs))
	}

	// Invalid edit to a previously-good file: keep last-good, report error.
	writeFile(t, dir, "cni.yaml", "conditionType: \nbroken: [")
	cfgs, errs = store.Reload()
	if len(errs) == 0 {
		t.Errorf("expected a parse error for broken cni.yaml")
	}
	if len(cfgs) != 2 {
		t.Errorf("got %d configs, want 2 (last-good cni retained)", len(cfgs))
	}
	if !hasConfigType(cfgs, "readiness.k8s.io/CNIReady") {
		t.Errorf("CNIReady dropped after invalid edit; should retain last-good")
	}
	if !hasConfigType(cfgs, "readiness.k8s.io/GPUReady") {
		t.Errorf("GPUReady unexpectedly missing after cni.yaml invalid edit")
	}

	// File removal drops the condition.
	if err := os.Remove(filepath.Join(dir, "cni.yaml")); err != nil {
		t.Fatal(err)
	}
	cfgs, _ = store.Reload()
	if hasConfigType(cfgs, "readiness.k8s.io/CNIReady") {
		t.Errorf("CNIReady should be gone after file removal")
	}
	if len(cfgs) != 1 {
		t.Errorf("got %d configs, want 1", len(cfgs))
	}
}

func TestConfigStoreDuplicateConditionType(t *testing.T) {
	dir := t.TempDir()
	store := NewConfigStore(dir)
	// Two files, same conditionType. Sorted-first wins; second is an error.
	writeFile(t, dir, "a.yaml", "conditionType: readiness.k8s.io/Dup\nselector:\n  matchLabels: {app: a}\n")
	writeFile(t, dir, "b.yaml", "conditionType: readiness.k8s.io/Dup\nselector:\n  matchLabels: {app: b}\n")

	cfgs, errs := store.Reload()
	if len(cfgs) != 1 {
		t.Fatalf("got %d configs, want 1 (dedup by conditionType)", len(cfgs))
	}
	if len(errs) == 0 {
		t.Errorf("expected a duplicate-conditionType error")
	}
	// a.yaml (sorted first) wins.
	if cfgs[0].SourceFile != filepath.Join(dir, "a.yaml") {
		t.Errorf("winner = %s, want a.yaml", cfgs[0].SourceFile)
	}
}

func TestConfigStoreReloadDuplicatePreservesLastGood(t *testing.T) {
	t.Run("later file colliding with earlier preserves both last-good configs", func(t *testing.T) {
		dir := t.TempDir()
		store := NewConfigStore(dir)
		fileA := writeFile(t, dir, "01-a.yaml", "conditionType: example.com/A\nselector:\n  matchLabels: {app: a}\n")
		fileB := writeFile(t, dir, "02-b.yaml", "conditionType: example.com/B\nselector:\n  matchLabels: {app: b}\n")

		cfgs, errs := store.Reload()
		if len(errs) != 0 || len(cfgs) != 2 {
			t.Fatalf("initial reload: cfgs=%d errs=%v, want 2/0", len(cfgs), errs)
		}

		// Edit 02-b.yaml to collide with 01-a.yaml.
		writeFile(t, dir, "02-b.yaml", "conditionType: example.com/A\nselector:\n  matchLabels: {app: bad}\n")
		cfgs, errs = store.Reload()
		if len(errs) == 0 {
			t.Fatalf("expected duplicate conditionType error")
		}
		if len(cfgs) != 2 || !hasConfigType(cfgs, "example.com/A") || !hasConfigType(cfgs, "example.com/B") {
			t.Fatalf("expected both A and last-good B to stay active, got %+v", cfgs)
		}
		for _, c := range cfgs {
			if c.ConditionType == "example.com/A" && c.SourceFile != fileA {
				t.Errorf("A source = %s, want %s", c.SourceFile, fileA)
			}
			if c.ConditionType == "example.com/B" && c.SourceFile != fileB {
				t.Errorf("B source = %s, want %s", c.SourceFile, fileB)
			}
		}

		// Without fixing 02-b.yaml, error must keep surfacing (meta not updated).
		_, errs = store.Reload()
		if len(errs) == 0 {
			t.Errorf("expected duplicate error to keep surfacing until fixed")
		}
	})

	t.Run("earlier file colliding with later does not hijack or drop either", func(t *testing.T) {
		dir := t.TempDir()
		store := NewConfigStore(dir)
		fileA := writeFile(t, dir, "01-a.yaml", "conditionType: example.com/A\nselector:\n  matchLabels: {app: a}\n")
		fileB := writeFile(t, dir, "02-b.yaml", "conditionType: example.com/B\nselector:\n  matchLabels: {app: b}\n")

		cfgs, errs := store.Reload()
		if len(errs) != 0 || len(cfgs) != 2 {
			t.Fatalf("initial reload: cfgs=%d errs=%v, want 2/0", len(cfgs), errs)
		}

		// Edit 01-a.yaml to collide with 02-b.yaml.
		writeFile(t, dir, "01-a.yaml", "conditionType: example.com/B\nselector:\n  matchLabels: {app: hijack}\n")
		cfgs, errs = store.Reload()
		if len(errs) == 0 {
			t.Fatalf("expected duplicate conditionType error")
		}
		if len(cfgs) != 2 || !hasConfigType(cfgs, "example.com/A") || !hasConfigType(cfgs, "example.com/B") {
			t.Fatalf("expected last-good A and original B to stay active, got %+v", cfgs)
		}
		for _, c := range cfgs {
			if c.ConditionType == "example.com/A" && c.SourceFile != fileA {
				t.Errorf("A source = %s, want %s", c.SourceFile, fileA)
			}
			if c.ConditionType == "example.com/B" {
				if c.SourceFile != fileB {
					t.Errorf("B source = %s, want %s (must not be hijacked)", c.SourceFile, fileB)
				}
				if c.Selector.String() != "app=b" {
					t.Errorf("B selector = %q, want %q", c.Selector.String(), "app=b")
				}
			}
		}

		// Fixing 01-a.yaml clears the error and applies the updated config.
		writeFile(t, dir, "01-a.yaml", "conditionType: example.com/A\nselector:\n  matchLabels: {app: a}\ndebounce:\n  healthyThreshold: 45s\n")
		cfgs, errs = store.Reload()
		if len(errs) != 0 || len(cfgs) != 2 {
			t.Fatalf("post-fix reload: cfgs=%d errs=%v, want 2/0", len(cfgs), errs)
		}
		for _, c := range cfgs {
			if c.ConditionType == "example.com/A" && c.HealthyThreshold != 45*time.Second {
				t.Errorf("A healthyThreshold = %v, want 45s", c.HealthyThreshold)
			}
		}
	})
}

func TestConfigStoreReloadRenameReleasesConditionType(t *testing.T) {
	dir := t.TempDir()
	store := NewConfigStore(dir)
	fileA := writeFile(t, dir, "01-a.yaml", "conditionType: example.com/A\nselector:\n  matchLabels: {app: a}\n")

	cfgs, errs := store.Reload()
	if len(errs) != 0 || len(cfgs) != 1 {
		t.Fatalf("initial reload: cfgs=%d errs=%v, want 1/0", len(cfgs), errs)
	}

	if err := os.Remove(fileA); err != nil {
		t.Fatal(err)
	}
	fileB := writeFile(t, dir, "02-b.yaml", "conditionType: example.com/A\nselector:\n  matchLabels: {app: a-moved}\n")

	cfgs, errs = store.Reload()
	if len(errs) != 0 {
		t.Fatalf("expected clean rename without duplicate error, got %v", errs)
	}
	if len(cfgs) != 1 || cfgs[0].SourceFile != fileB || cfgs[0].ConditionType != "example.com/A" {
		t.Fatalf("unexpected active configs after rename: %+v", cfgs)
	}
}

func TestConfigStoreReloadDuplicatePromotesWhenWinnerRemoved(t *testing.T) {
	dir := t.TempDir()
	store := NewConfigStore(dir)
	fileA := writeFile(t, dir, "a.yaml", "conditionType: readiness.k8s.io/Dup\nselector:\n  matchLabels: {app: a}\n")
	fileB := writeFile(t, dir, "b.yaml", "conditionType: readiness.k8s.io/Dup\nselector:\n  matchLabels: {app: b}\n")

	cfgs, errs := store.Reload()
	if len(cfgs) != 1 || len(errs) == 0 || cfgs[0].SourceFile != fileA {
		t.Fatalf("initial reload: cfgs=%+v errs=%v", cfgs, errs)
	}

	if err := os.Remove(fileA); err != nil {
		t.Fatal(err)
	}
	cfgs, errs = store.Reload()
	if len(errs) != 0 || len(cfgs) != 1 || cfgs[0].SourceFile != fileB {
		t.Fatalf("after removing winner: cfgs=%+v errs=%v, want b.yaml with no errors", cfgs, errs)
	}
}

func hasConfigType(cfgs []Config, t string) bool {
	for _, c := range cfgs {
		if c.ConditionType == t {
			return true
		}
	}
	return false
}

// Reload must skip re-reading+re-parsing files whose size+mtime fingerprint is
// unchanged, and must re-parse when the fingerprint changes.
func TestConfigStoreReloadSkipsUnchangedFiles(t *testing.T) {
	dir := t.TempDir()
	store := NewConfigStore(dir)

	p := writeFile(t, dir, "cni.yaml",
		"conditionType: readiness.k8s.io/CNIReady\nselector:\n  matchLabels: {k8s-app: cilium}\ndebounce:\n  healthyThreshold: 30s\n")
	cfgs, errs := store.Reload()
	if len(errs) != 0 || len(cfgs) != 1 {
		t.Fatalf("setup reload: cfgs=%d errs=%v", len(cfgs), errs)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}

	// Same-size edit with the mtime restored: fingerprint unchanged, so the
	// file must NOT be re-parsed (the old 30s threshold is still served).
	writeFile(t, dir, "cni.yaml",
		"conditionType: readiness.k8s.io/CNIReady\nselector:\n  matchLabels: {k8s-app: cilium}\ndebounce:\n  healthyThreshold: 31s\n")
	if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	cfgs, _ = store.Reload()
	if got := cfgs[0].HealthyThreshold; got != 30*time.Second {
		t.Fatalf("threshold = %v after fingerprint-identical rewrite, want 30s (parse should have been skipped)", got)
	}

	// Bump the mtime: fingerprint changed, file re-parsed.
	if err := os.Chtimes(p, info.ModTime().Add(2*time.Second), info.ModTime().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	cfgs, _ = store.Reload()
	if got := cfgs[0].HealthyThreshold; got != 31*time.Second {
		t.Fatalf("threshold = %v after mtime bump, want 31s (re-parse expected)", got)
	}
}

// Kubernetes mounts ConfigMaps as symlinks through an atomic ..data symlink
// (cni.yaml -> ..data/cni.yaml, ..data -> ..2026_.../ ). Updating the ConfigMap
// only swaps ..data without modifying the top-level cni.yaml symlink's lstat
// metadata. Reload must follow symlinks and detect the update even when file
// size and mtime match.
func TestConfigStoreReloadDetectsConfigMapSymlinkSwap(t *testing.T) {
	dir := t.TempDir()
	v1Dir := filepath.Join(dir, "..2026_01_01_00_00_01")
	v2Dir := filepath.Join(dir, "..2026_01_01_00_00_02")
	if err := os.MkdirAll(v1Dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(v2Dir, 0o750); err != nil {
		t.Fatal(err)
	}

	v1File := writeFile(t, v1Dir, "cni.yaml",
		"conditionType: readiness.k8s.io/CNIReady\nselector:\n  matchLabels: {k8s-app: cilium}\ndebounce:\n  healthyThreshold: 30s\n")
	v2File := writeFile(t, v2Dir, "cni.yaml",
		"conditionType: readiness.k8s.io/CNIReady\nselector:\n  matchLabels: {k8s-app: cilium}\ndebounce:\n  healthyThreshold: 15s\n")

	// Match mtime and size across both versions so only the resolved path differs.
	v1Info, err := os.Stat(v1File)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(v2File, v1Info.ModTime(), v1Info.ModTime()); err != nil {
		t.Fatal(err)
	}

	dataLink := filepath.Join(dir, "..data")
	if err := os.Symlink(filepath.Base(v1Dir), dataLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..data", "cni.yaml"), filepath.Join(dir, "cni.yaml")); err != nil {
		t.Fatal(err)
	}

	store := NewConfigStore(dir)
	cfgs, errs := store.Reload()
	if len(errs) != 0 || len(cfgs) != 1 {
		t.Fatalf("initial reload: cfgs=%d errs=%v", len(cfgs), errs)
	}
	if got := cfgs[0].HealthyThreshold; got != 30*time.Second {
		t.Fatalf("initial threshold = %v, want 30s", got)
	}

	// Atomically swap ..data -> v2Dir without touching the top-level cni.yaml symlink.
	tmpLink := filepath.Join(dir, "..data_tmp")
	if err := os.Symlink(filepath.Base(v2Dir), tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, dataLink); err != nil {
		t.Fatal(err)
	}

	cfgs, errs = store.Reload()
	if len(errs) != 0 || len(cfgs) != 1 {
		t.Fatalf("post-swap reload: cfgs=%d errs=%v", len(cfgs), errs)
	}
	if got := cfgs[0].HealthyThreshold; got != 15*time.Second {
		t.Fatalf("post-swap threshold = %v, want 15s (ConfigMap symlink update missed)", got)
	}
}

// Regression: os.Stat failures (e.g. dangling symlink) and transient os.ReadDir
// errors must retain previously loaded last-good configs so SSA does not prune
// active conditions from healthy nodes, while a missing dir at startup still
// yields zero configs (fail-closed).
func TestConfigStoreRetainsLastGoodOnStatAndReadDirErrors(t *testing.T) {
	dir := t.TempDir()

	// Startup with missing directory yields zero configs (fail-closed).
	missingStore := NewConfigStore(filepath.Join(dir, "does-not-exist"))
	cfgs, errs := missingStore.Reload()
	if len(cfgs) != 0 || len(errs) == 0 {
		t.Fatalf("missing startup dir: cfgs=%d errs=%v, want 0 configs and an error", len(cfgs), errs)
	}

	// Dangling symlink must retain last-good config until the symlink itself is removed.
	targetDir := t.TempDir()
	target := writeFile(t, targetDir, "cni.yaml",
		"conditionType: readiness.k8s.io/CNIReady\nselector:\n  matchLabels: {k8s-app: cilium}\n")
	linkPath := filepath.Join(dir, "cni.yaml")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}

	store := NewConfigStore(dir)
	cfgs, errs = store.Reload()
	if len(errs) != 0 || len(cfgs) != 1 {
		t.Fatalf("initial symlink reload: cfgs=%d errs=%v", len(cfgs), errs)
	}

	// Break the symlink target so os.Stat(linkPath) fails.
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	cfgs, errs = store.Reload()
	if len(errs) == 0 {
		t.Errorf("expected os.Stat error for dangling symlink")
	}
	if !hasConfigType(cfgs, "readiness.k8s.io/CNIReady") {
		t.Fatalf("CNIReady dropped on dangling symlink; must retain last-good config")
	}

	// Removing the symlink itself drops the config cleanly.
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	cfgs, errs = store.Reload()
	if len(errs) != 0 || len(cfgs) != 0 {
		t.Fatalf("after symlink removal: cfgs=%d errs=%v, want 0/0", len(cfgs), errs)
	}

	// Transient os.ReadDir error after configs are loaded must retain last-good.
	regularFile := writeFile(t, dir, "cni.yaml",
		"conditionType: readiness.k8s.io/CNIReady\nselector:\n  matchLabels: {k8s-app: cilium}\n")
	cfgs, errs = store.Reload()
	if len(errs) != 0 || len(cfgs) != 1 {
		t.Fatalf("setup reload: cfgs=%d errs=%v", len(cfgs), errs)
	}

	// Point store.dir at a regular file so os.ReadDir fails with ENOTDIR (works even as root).
	store.dir = regularFile
	cfgs, errs = store.Reload()
	if len(errs) == 0 {
		t.Errorf("expected os.ReadDir error")
	}
	if !hasConfigType(cfgs, "readiness.k8s.io/CNIReady") {
		t.Fatalf("CNIReady dropped on transient ReadDir error; must retain last-good config")
	}

	// Directory recovers: reload succeeds cleanly.
	store.dir = dir
	cfgs, errs = store.Reload()
	if len(errs) != 0 || len(cfgs) != 1 {
		t.Fatalf("post-recovery reload: cfgs=%d errs=%v, want 1/0", len(cfgs), errs)
	}
}
