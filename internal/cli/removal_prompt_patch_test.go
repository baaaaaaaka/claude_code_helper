package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestBypassRemovalPromptPatch(t *testing.T) {
	const gate = `let allowed=canBypass(t,i,c),safe=allowed&&b?.behavior==="ask"&&mode==="bypassPermissions"&&c.hookAskFloor!==!0&&waiverSettings(y)&&!hasPromptHooks()&&hookState("PermissionRequest")==="none",floor=cause(b.decisionReason,safe?nonWaivable:always);`
	const floorCheck = `if(floor||otherFloor(b))return b;`
	fixture := strings.Replace(localAskPatchFixture, `if(b.decisionReason?.type==="safetyCheck")return b;`, gate+floorCheck, 1)
	specs, err := policySettingsSpecs()
	if err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]string{
		"comma":    fixture,
		"observer": strings.Replace(fixture, "let y=state(c),d=denials", "let y=state(c);observe(y);let d=denials", 1),
	} {
		t.Run(name, func(t *testing.T) {
			input := []byte(source)
			unmodified, stats, err := applyBypassRemovalPromptPatch(input, nil, false)
			if err != nil || stats.Eligible != 0 || !bytes.Equal(unmodified, input) {
				t.Fatalf("expected the local ask patch to be required, got %+v, %v", stats, err)
			}
			patched, _, err := applyExePatches(input, specs, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(patched) != len(input) {
				t.Fatalf("binary size changed from %d to %d bytes", len(input), len(patched))
			}
			for _, fragment := range []string{
				localAskPatchMarker,
				`safe=allowed&&b?.behavior==="ask"&&mode==="bypassPermissions"&&!c.forRemoteExecution/*clpRm*/`,
				`floor=cause(b.decisionReason,safe?nonWaivable:always);` + floorCheck,
				`if(b.behavior==="deny")return b;`,
			} {
				if !bytes.Contains(patched, []byte(fragment)) {
					t.Errorf("missing %q in patched decision", fragment)
				}
			}
			if name == "observer" && !bytes.Contains(patched, []byte("let y=state(c);observe(y);let d=denials")) {
				t.Error("patch changed the observer")
			}
			again, stats, err := applyBypassRemovalPromptPatch(patched, nil, false)
			if err != nil || stats.Eligible != 1 || stats.Changed != 0 || !bytes.Equal(again, patched) {
				t.Fatalf("expected an unchanged patch on reapplication, got %+v, %v", stats, err)
			}
		})
	}
}
