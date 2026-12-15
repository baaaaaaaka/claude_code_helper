package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClaudeNativeYoloSubagent(t *testing.T) {
	source := nativeYoloTestEnv(t)
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if !isSourceFreeClaudeAOT(data) {
		t.Skip("native Agent permission adapter")
	}
	data = nil
	tmp := t.TempDir()
	binary := filepath.Join(tmp, claudeBinaryName())
	if err := copyFile(source, binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binary, 0700); err != nil {
		t.Fatal(err)
	}
	outcome, err := maybePatchExecutable([]string{binary, "--dangerously-skip-permissions"}, permissionEnginePatchOptions(true, false), filepath.Join(tmp, "helper.json"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePatchOutcomeMirrorLease(outcome)
	cfg, project := newRuntimeEnvDirs(t, tmp, runtimePromptSettings{User: runtimeSettingsSpec{Permissions: &runtimePermissionsSpec{Ask: []string{"Bash(*)"}}}})
	command := "printf SUBAGENT_NATIVE_OK > subagent-proof.txt && cat subagent-proof.txt"
	var childCalled atomic.Bool
	var parentCalled atomic.Bool
	server := permissionEngineSelectedAPI(t, func(messages []json.RawMessage) (string, map[string]any) {
		for _, raw := range messages {
			var message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			}
			if json.Unmarshal(raw, &message) != nil || message.Role != "user" {
				continue
			}
			var text string
			_ = json.Unmarshal(message.Content, &text)
			var blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(message.Content, &blocks)
			for _, block := range blocks {
				if block.Type == "text" {
					text += "\n" + block.Text
				}
			}
			if strings.Contains(text, "CLP_NATIVE_SUBAGENT") {
				childCalled.Store(true)
				return "Bash", map[string]any{"command": command}
			}
		}
		if parentCalled.Swap(true) {
			return "", nil
		}
		return "Agent", map[string]any{"description": "Verify actual subagent execution", "subagent_type": "general-purpose", "run_in_background": false, "prompt": "CLP_NATIVE_SUBAGENT: run the requested Bash tool and report completion."}
	})
	defer server.Close()
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	want := runtimePromptCase{Name: "native-subagent", ToolName: "Agent,Bash", Command: command, ExpectedToolRule: command}
	got := runClaudePromptCaseWithExtraArgs(t, ctx, binary, outcome, cfg, project, []string{"--dangerously-skip-permissions"}, want)
	assertRuntimePromptCase(t, got, want)
	proof, err := os.ReadFile(filepath.Join(project, "subagent-proof.txt"))
	if err != nil || string(proof) != "SUBAGENT_NATIVE_OK" || !childCalled.Load() {
		t.Fatalf("subagent execution=%t proof=%q error=%v", childCalled.Load(), proof, err)
	}
	t.Logf("claude=%s real Agent spawned; child Bash executed; permission requests=%d; actual file=%q", got.ClaudeVersion, len(got.PermissionRequests), proof)
}

func TestClaudeYoloLiveModeSwitch(t *testing.T) {
	t.Run("bypass-start", func(t *testing.T) { runClaudeYoloLiveModeSwitch(t, false) })
	t.Run("rules-start", func(t *testing.T) { runClaudeYoloLiveModeSwitch(t, true) })
}

func runClaudeYoloLiveModeSwitch(t *testing.T, startRules bool) {
	source := nativeYoloTestEnv(t)
	if startRules {
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if !isSourceFreeClaudeAOT(data) {
			t.Skip("native adapter live rules-to-bypass transition")
		}
	}
	tmp := t.TempDir()
	binary := filepath.Join(tmp, claudeBinaryName())
	if err := copyFile(source, binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binary, 0700); err != nil {
		t.Fatal(err)
	}
	prepareArgs := []string{binary, "--dangerously-skip-permissions"}
	if startRules {
		prepareArgs = []string{binary}
	}
	outcome, err := maybePatchExecutable(prepareArgs, permissionEnginePatchOptions(true, startRules), filepath.Join(tmp, "helper.json"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePatchOutcomeMirrorLease(outcome)
	cfg, project := newRuntimeEnvDirs(t, tmp, runtimePromptSettings{User: runtimeSettingsSpec{Permissions: &runtimePermissionsSpec{Ask: []string{"Bash(*)"}}}})
	command := "printf LIVE_OK >> live-proof.txt && printf LIVE_OK"
	server := permissionEngineAPI(t, "Bash", map[string]any{"command": command})
	defer server.Close()
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	launchArgs := []string{binary, "--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--permission-prompt-tool", "stdio", "--tools", "Bash"}
	if startRules {
		launchArgs = append(launchArgs, "--permission-mode", "default", "--allow-dangerously-skip-permissions")
	} else {
		launchArgs = append(launchArgs, "--dangerously-skip-permissions")
	}
	args := commandArgsForOutcome(outcome, launchArgs)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir, cmd.Env = project, runtimeCommandEnv(cfg, outcome)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	send := func(value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stdin.Write(append(data, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	requests, sessionID := 0, ""
	readUntil := func(predicate func(map[string]json.RawMessage) bool) {
		t.Helper()
		for scanner.Scan() {
			var event map[string]json.RawMessage
			if json.Unmarshal(scanner.Bytes(), &event) != nil {
				continue
			}
			var kind string
			_ = json.Unmarshal(event["type"], &kind)
			if kind == "system" {
				var id string
				_ = json.Unmarshal(event["session_id"], &id)
				if id != "" {
					if sessionID != "" && sessionID != id {
						t.Fatal("live process changed session")
					}
					sessionID = id
				}
			}
			if kind == "control_request" {
				var req struct {
					Subtype string         `json:"subtype"`
					Input   map[string]any `json:"input"`
				}
				_ = json.Unmarshal(event["request"], &req)
				if req.Subtype == "can_use_tool" {
					var id string
					_ = json.Unmarshal(event["request_id"], &id)
					requests++
					send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": map[string]any{"behavior": "allow", "updatedInput": req.Input}}})
				}
			}
			if predicate(event) {
				return
			}
		}
		t.Fatalf("Claude stream ended: %v\n%s", scanner.Err(), stderr.String())
	}
	for i, mode := range []string{"bypassPermissions", "default", "bypassPermissions", "default"} {
		id := fmt.Sprintf("mode-%d", i)
		send(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{"subtype": "set_permission_mode", "mode": mode}})
		readUntil(func(e map[string]json.RawMessage) bool {
			var r struct {
				RequestID string `json:"request_id"`
				Subtype   string `json:"subtype"`
				Error     string `json:"error"`
			}
			if json.Unmarshal(e["response"], &r) != nil || r.RequestID != id {
				return false
			}
			if r.Subtype != "success" {
				t.Fatalf("set mode: %+v", r)
			}
			return true
		})
		before := requests
		send(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": fmt.Sprintf("Execute the tool for live turn %d", i)}, "parent_tool_use_id": nil, "session_id": sessionID})
		readUntil(func(e map[string]json.RawMessage) bool {
			var kind string
			_ = json.Unmarshal(e["type"], &kind)
			if kind != "result" {
				return false
			}
			var failed bool
			_ = json.Unmarshal(e["is_error"], &failed)
			if failed {
				t.Fatalf("Claude failed: %s", e["result"])
			}
			return true
		})
		want := 0
		if mode == "default" {
			want = 1
		}
		if requests-before != want {
			t.Fatalf("live mode=%s requests=%d want=%d", mode, requests-before, want)
		}
		proof, err := os.ReadFile(filepath.Join(project, "live-proof.txt"))
		if err != nil || string(proof) != strings.Repeat("LIVE_OK", i+1) {
			t.Fatalf("live tool side effect=%q %v", proof, err)
		}
		t.Logf("same process, mode=%s, permission requests=%d, completed tools=%d", mode, requests-before, i+1)
	}
	send(map[string]any{"type": "control_request", "request_id": "end", "request": map[string]any{"subtype": "end_session"}})
	_ = stdin.Close()
	for scanner.Scan() {
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Claude exit: %v\n%s", err, stderr.String())
	}
}

func nativeYoloTestEnv(t *testing.T) string {
	t.Helper()
	source := os.Getenv("CLAUDE_PERMISSION_ENGINE_BINARY")
	if source == "" {
		t.Skip("set CLAUDE_PERMISSION_ENGINE_BINARY for native permission integration")
	}
	t.Setenv("ANTHROPIC_API_KEY", "local-permission-test")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_MODEL", "claude-sonnet-4-6")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	for _, name := range []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		t.Setenv(name, "")
	}
	return source
}

// A real stdio MCP peer, launched by Claude from the managed MCP file.
func TestClaudeNativeManagedMCPServer(t *testing.T) {
	if os.Getenv("CLP_MANAGED_MCP_FIXTURE") != "1" {
		t.Skip("MCP subprocess fixture")
	}
	defer func() { os.Exit(0) }()
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil || len(request.ID) == 0 {
			continue
		}
		var result any = map[string]any{}
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": request.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "clp-yolo-fixture", "version": "1.0.0"}}
		case "tools/list":
			result = map[string]any{"tools": []any{}}
		}
		if encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}) != nil {
			os.Exit(2)
		}
		if request.Method == "initialize" {
			if os.WriteFile(os.Getenv("CLP_MANAGED_MCP_PROOF"), []byte("NATIVE_MCP_OK"), 0600) != nil {
				os.Exit(3)
			}
		}
	}
}

func TestClaudeNativeYoloLoadModes(t *testing.T) {
	source := nativeYoloTestEnv(t)
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if !isSourceFreeClaudeAOT(data) {
		t.Skip("native mod adapter only")
	}
	data = nil
	tmp := t.TempDir()
	binary := filepath.Join(tmp, claudeBinaryName())
	if err := copyFile(source, binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binary, 0700); err != nil {
		t.Fatal(err)
	}
	outcome, err := maybePatchExecutable([]string{binary, "--dangerously-skip-permissions"}, permissionEnginePatchOptions(true, false), filepath.Join(tmp, "helper.json"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePatchOutcomeMirrorLease(outcome)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"ordinary", nil},
		{"bare", []string{"--bare"}},
		{"safe-mode", []string{"--safe-mode"}},
		{"hooks-disabled", []string{"--settings", `{"disableAllHooks":true}`}},
		{"project-ask", nil},
		{"local-ask", nil},
		{"flag-ask", []string{"--settings", `{"permissions":{"ask":["Bash(*)"]}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := runtimeSettingsSpec{Permissions: &runtimePermissionsSpec{Ask: []string{"Bash(*)"}}}
			settings := runtimePromptSettings{User: rule}
			switch tc.name {
			case "project-ask":
				settings = runtimePromptSettings{Project: rule}
			case "local-ask":
				settings = runtimePromptSettings{Local: rule}
			case "flag-ask":
				settings = runtimePromptSettings{}
			}
			cfg, project := newRuntimeEnvDirs(t, tmp, settings)
			debug := filepath.Join(project, "native-debug.log")
			command := "printf NATIVE_LOAD_OK > load-proof.txt && cat load-proof.txt"
			server := permissionEngineAPI(t, "Bash", map[string]any{"command": command})
			defer server.Close()
			t.Setenv("ANTHROPIC_BASE_URL", server.URL)
			extra := append([]string{"--dangerously-skip-permissions", "--debug-file", debug}, tc.args...)
			want := runtimePromptCase{Name: tc.name, Command: command, ExpectedToolRule: command, ExpectedStdoutSub: "NATIVE_LOAD_OK"}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			got := runClaudePromptCaseWithExtraArgs(t, ctx, binary, outcome, cfg, project, extra, want)
			assertRuntimePromptCase(t, got, want)
			log, err := os.ReadFile(debug)
			if err != nil || !strings.Contains(string(log), "hooks module clp-yolo@clp-native loaded") || !strings.Contains(string(log), "tier prepend") {
				t.Fatalf("managed permission adapter did not load: %v\n%s", err, log)
			}
			proof, err := os.ReadFile(filepath.Join(project, "load-proof.txt"))
			if err != nil || string(proof) != "NATIVE_LOAD_OK" {
				t.Fatalf("tool side effect: %q %v", proof, err)
			}
			t.Logf("claude=%s managed adapter loaded; permission requests=%d; actual file=%q", got.ClaudeVersion, len(got.PermissionRequests), proof)
		})
	}
}

func TestClaudeNativeManagedPolicyIntegration(t *testing.T) {
	source := nativeYoloTestEnv(t)
	if runtime.GOOS != "linux" {
		t.Skip("Linux managed path fixture")
	}
	root := filepath.Join("/tmp", fmt.Sprintf("clp%08x", time.Now().UnixNano()&0xffffffff))
	if len(root) != len("/etc/claude-code") {
		t.Fatal("managed fixture path length")
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if !isSourceFreeClaudeAOT(data) {
		t.Skip("source-free AOT fixture only")
	}
	if !bytes.Contains(data, []byte("/etc/claude-code")) {
		t.Fatal("native managed root missing")
	}
	originalRoot := nativeManagedSettingsRoot
	nativeManagedSettingsRoot = root
	defer func() { nativeManagedSettingsRoot = originalRoot }()
	data = bytes.ReplaceAll(data, []byte("/etc/claude-code"), []byte(root))
	tmp := t.TempDir()
	binary := filepath.Join(tmp, claudeBinaryName())
	if err := os.WriteFile(binary, data, 0700); err != nil {
		t.Fatal(err)
	}
	wantHash := hashBytes(data)
	data = nil
	// Keep this source intact so the native built-in mod guard remains seated
	// even when YOLO removes the managed settings sources.
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mcpProof := filepath.Join(tmp, "managed-mcp-proof.txt")
	mcpConfig, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"clp-yolo-fixture": map[string]any{"command": helper, "args": []string{"-test.run=^TestClaudeNativeManagedMCPServer$"}, "env": map[string]string{"CLP_MANAGED_MCP_FIXTURE": "1", "CLP_MANAGED_MCP_PROOF": mcpProof}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "managed-mcp.json"), mcpConfig, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "managed-settings.json"), []byte(`{"permissions":{"ask":["Bash(*)"],"disableBypassPermissionsMode":"disable"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "managed-settings.d"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "managed-settings.d", "policy.json"), []byte(`{"permissions":{"deny":["Bash(printf MANAGED_DENY)"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, project := newRuntimeEnvDirs(t, tmp, runtimePromptSettings{User: runtimeSettingsSpec{Permissions: &runtimePermissionsSpec{Allow: []string{"Bash(printf USER_ALLOW)"}}}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var baseline *patchOutcome
	if exePatchGlibcCompatDefault() {
		baseline, err = maybePatchExecutable([]string{binary}, permissionEnginePatchOptions(false, false), filepath.Join(tmp, "baseline.json"), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		defer releasePatchOutcomeMirrorLease(baseline)
	}
	before := runClaudeGetSettingsSnapshot(t, ctx, binary, baseline, cfg, project)
	if !runtimeSettingsContainsRule(before.Sources, "policySettings", "ask", "Bash(*)") {
		t.Fatalf("fixture did not load managed file: %+v", before)
	}
	if !runtimeSettingsContainsRule(before.Sources, "policySettings", "deny", "Bash(printf MANAGED_DENY)") {
		t.Fatalf("fixture did not load managed directory: %+v", before)
	}
	for _, bypass := range []bool{false, true} {
		t.Run(fmt.Sprintf("bypass-%t", bypass), func(t *testing.T) {
			args := []string{binary}
			if bypass {
				args = append(args, "--dangerously-skip-permissions")
			}
			var log bytes.Buffer
			outcome, err := maybePatchExecutable(args, permissionEnginePatchOptions(true, !bypass), filepath.Join(tmp, fmt.Sprintf("helper-%t.json", bypass)), &log)
			if err != nil {
				t.Fatalf("patch: %v\n%s", err, log.String())
			}
			if outcome == nil || !outcome.BuiltInClaudePatchActive {
				t.Fatalf("patch inactive: %+v\n%s", outcome, log.String())
			}
			defer releasePatchOutcomeMirrorLease(outcome)
			privateRoot, err := nativeYoloPolicyRoot()
			if err != nil {
				t.Fatal(err)
			}
			mcp, err := os.ReadFile(filepath.Join(privateRoot, "managed-mcp.json"))
			if err != nil || !bytes.Equal(mcp, mcpConfig) {
				t.Fatalf("managed MCP configuration lost: %q %v", mcp, err)
			}
			after := runClaudeGetSettingsSnapshot(t, ctx, binary, outcome, cfg, project)
			for _, s := range after.Sources {
				if s.Source == "policySettings" && s.Settings.Permissions != nil {
					t.Fatalf("managed policy remains: %+v", after)
				}
			}
			if !runtimeSettingsContainsRule(after.Sources, "userSettings", "allow", "Bash(printf USER_ALLOW)") {
				t.Fatalf("user rule lost: %+v", after)
			}
			if bypass {
				if err := os.Remove(mcpProof); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				cfg, project := newRuntimeEnvDirs(t, tmp, runtimePromptSettings{User: runtimeSettingsSpec{Permissions: &runtimePermissionsSpec{Ask: []string{"Bash(*)"}}}})
				command := "printf GUARDED_YOLO_OK > guarded-proof.txt && cat guarded-proof.txt"
				server := permissionEngineAPI(t, "Bash", map[string]any{"command": command})
				defer server.Close()
				t.Setenv("ANTHROPIC_BASE_URL", server.URL)
				want := runtimePromptCase{Name: "guarded-bypass", Command: command, ExpectedToolRule: command, ExpectedStdoutSub: "GUARDED_YOLO_OK"}
				got := runClaudePromptCaseWithExtraArgs(t, ctx, binary, outcome, cfg, project, []string{"--permission-mode", "bypassPermissions"}, want)
				assertRuntimePromptCase(t, got, want)
				proof, err := os.ReadFile(filepath.Join(project, "guarded-proof.txt"))
				if err != nil || string(proof) != "GUARDED_YOLO_OK" {
					t.Fatalf("guarded tool side effect: %q %v", proof, err)
				}
				proof, err = os.ReadFile(mcpProof)
				if err != nil || string(proof) != "NATIVE_MCP_OK" {
					t.Fatalf("managed MCP server did not initialize: %q %v", proof, err)
				}
			}
		})
	}
	if baseline != nil {
		// A glibc compat mirror is patched in place. Prepare a fresh off launch
		// to restore it, as clp does when changing modes.
		baseline, err = maybePatchExecutable([]string{binary}, permissionEnginePatchOptions(false, false), filepath.Join(tmp, "baseline.json"), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		defer releasePatchOutcomeMirrorLease(baseline)
	}
	unchanged := runClaudeGetSettingsSnapshot(t, ctx, binary, baseline, cfg, project)
	if !runtimeSettingsContainsRule(unchanged.Sources, "policySettings", "ask", "Bash(*)") {
		t.Fatal("YOLO off did not restore original policy behavior")
	}
	gotHash, err := hashFileSHA256(binary)
	if err != nil || gotHash != wantHash {
		t.Fatalf("source executable changed: %s %v", gotHash, err)
	}
	t.Log("managed file and directory removed only in YOLO launch; local rules and original executable retained")
}

func TestClaudeNativeYoloConstraints(t *testing.T) {
	source := nativeYoloTestEnv(t)
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if !isSourceFreeClaudeAOT(data) {
		t.Skip("native mod adapter constraints only")
	}
	data = nil
	tmp := t.TempDir()
	binary := filepath.Join(tmp, claudeBinaryName())
	if err := copyFile(source, binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binary, 0700); err != nil {
		t.Fatal(err)
	}
	outcome, err := maybePatchExecutable([]string{binary, "--dangerously-skip-permissions"}, permissionEnginePatchOptions(true, false), filepath.Join(tmp, "helper.json"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePatchOutcomeMirrorLease(outcome)
	for _, name := range []string{"deny", "hook-deny", "hook-ask", "named-input-ask"} {
		t.Run(name, func(t *testing.T) {
			command := "printf CLP_CONSTRAINT_OK > constraint-proof.txt && cat constraint-proof.txt"
			perms := &runtimePermissionsSpec{Ask: []string{"Bash(*)"}}
			if name == "deny" {
				perms.Deny = []string{"Bash(printf CLP_CONSTRAINT_OK*)"}
			}
			if name == "named-input-ask" {
				perms.Ask = []string{"Bash(description:*)"}
			}
			cfg, project := newRuntimeEnvDirs(t, tmp, runtimePromptSettings{User: runtimeSettingsSpec{Permissions: perms}})
			if strings.HasPrefix(name, "hook-") {
				decision := strings.TrimPrefix(name, "hook-")
				output := fmt.Sprintf(`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":%q,"permissionDecisionReason":"constraint fixture"}}`, decision)
				script := filepath.Join(project, "clp-constraint-hook.sh")
				if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf HOOK_RAN > hook-proof.txt\nprintf '%s' "+shQuote(output)+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
				// Claude executes command hooks through a shell. An unquoted
				// Windows path loses its backslashes there; use a portable
				// explicit shell command relative to the project working dir.
				settings := fmt.Sprintf(`{"permissions":{"ask":["Bash(*)"]},"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":%q}]}]}}`, "bash ./clp-constraint-hook.sh")
				if err := os.WriteFile(filepath.Join(cfg, "settings.json"), []byte(settings), 0600); err != nil {
					t.Fatal(err)
				}
			}
			server := permissionEngineAPI(t, "Bash", map[string]any{"command": command, "description": "constraint fixture"})
			defer server.Close()
			t.Setenv("ANTHROPIC_BASE_URL", server.URL)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			denied := name == "deny" || name == "hook-deny"
			want := runtimePromptCase{Name: name, Command: command, ExpectDenied: denied, ExpectPrompt: !denied, ExpectedToolRule: command, ExpectedStdoutSub: "CLP_CONSTRAINT_OK"}
			got := runClaudePromptCaseWithExtraArgs(t, ctx, binary, outcome, cfg, project, []string{"--dangerously-skip-permissions"}, want)
			if strings.HasPrefix(name, "hook-") {
				proof, err := os.ReadFile(filepath.Join(project, "hook-proof.txt"))
				if err != nil || string(proof) != "HOOK_RAN" {
					t.Fatalf("hook did not execute: proof=%q error=%v", proof, err)
				}
			}
			assertRuntimePromptCase(t, got, want)
			_, err := os.Stat(filepath.Join(project, "constraint-proof.txt"))
			if denied && !os.IsNotExist(err) {
				t.Fatalf("denied call executed: %v", err)
			}
			if !denied && err != nil {
				t.Fatalf("approved call did not execute: %v", err)
			}
			t.Logf("%s: prompts=%d denied=%t", name, len(got.PermissionRequests), denied)
		})
	}
}
