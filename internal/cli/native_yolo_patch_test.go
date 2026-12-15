package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeYoloPolicySources(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	fixture := "BUNAOT01\x00" + nativeManagedSettingsRoot + "\x00"
	for _, pair := range nativePolicyPaths {
		fixture += pair[0] + "\x00"
	}
	spec := nativeYoloPolicyPatchSpec()
	patched, stats, err := spec.apply([]byte(fixture), io.Discard, false)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Changed != len(nativePolicyPaths)+1 || len(patched) != len(fixture) {
		t.Fatalf("native patch stats=%+v length=%d", stats, len(patched))
	}
	for _, pair := range nativePolicyPaths {
		if strings.EqualFold(pair[0], pair[1]) {
			t.Fatalf("case-insensitive source still resolves: %q", pair)
		}
		if bytes.Contains(patched, []byte(pair[0])) || !bytes.Contains(patched, []byte(pair[1])) {
			t.Fatalf("source remains: %q", pair[0])
		}
	}
	again, stats, err := spec.apply(patched, io.Discard, false)
	if err != nil || stats.Changed != 0 || stats.Eligible == 0 || !bytes.Equal(patched, again) {
		t.Fatalf("cached native patch not recognized: %+v %v", stats, err)
	}
	legacy := []byte(fixture + localAskPatchAnchor)
	got, stats, err := spec.apply(legacy, io.Discard, false)
	if err != nil || stats.Changed != 0 || !bytes.Equal(got, legacy) {
		t.Fatalf("source bundle changed by native patch: %+v %v", stats, err)
	}
}

func TestNativeYoloCachedLaunch(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	root, err := nativeYoloPolicyRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatal("test policy directory already exists")
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	fixture := []byte("BUNAOT01\x00" + nativeManagedSettingsRoot + "\x00" + nativePolicyPaths[0][0] + "\x00" + nativePolicyPaths[1][0])
	patched, _, err := nativeYoloPolicyPatchSpec().apply(fixture, io.Discard, false)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), claudeBinaryName())
	if err := os.WriteFile(path, patched, 0700); err != nil {
		t.Fatal(err)
	}
	outcome := &patchOutcome{TargetPath: path, AlreadyPatched: true}
	if err := configureNativeYoloLaunch(outcome); err != nil {
		t.Fatal(err)
	}
	if len(outcome.PatchStats) != 1 || outcome.PatchStats[0].Label != nativeYoloPatchLabel || outcome.PatchStats[0].Eligible == 0 {
		t.Fatalf("cached native backend not detected: %+v", outcome.PatchStats)
	}
	policy, err := os.ReadFile(filepath.Join(root, nativePolicyPaths[0][1]))
	if err != nil || !bytes.Contains(policy, []byte("clp-yolo@clp-native")) {
		t.Fatalf("cached adapter not prepared: %q %v", policy, err)
	}
	if os.Getuid() == 0 && !strings.Contains(strings.Join(outcome.LaunchEnv, "\n"), "IS_SANDBOX=1") {
		t.Fatal("cached root launch lost bypass environment")
	}
}
