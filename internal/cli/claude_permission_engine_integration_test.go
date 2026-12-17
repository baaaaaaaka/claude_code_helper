package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/baaaaaaaka/claude_code_helper/internal/config"
)

// Exercise real tool execution in CI without a paid model or API credentials.
func TestClaudePatchPermissionEngineIntegration(t *testing.T) {
	if os.Getenv("CLAUDE_PATCH_TEST") != "1" {
		t.Skip("set CLAUDE_PATCH_TEST=1 to run the real permission engine")
	}
	version := strings.TrimSpace(os.Getenv("CLAUDE_PATCH_VERSION"))
	if version == "" {
		version = defaultClaudePatchVersion
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	binary := os.Getenv("CLAUDE_PERMISSION_ENGINE_BINARY")
	if binary == "" {
		var err error
		binary, err = resolveClaudeForPatchTest(t, ctx, os.Getenv("CLAUDE_PATCH_INSTALL_URL"), version)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CLAUDE_PERMISSION_ENGINE_BINARY", binary)
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"launch", TestClaudePermissionEngineRunJSON},
		{"modes", TestClaudePermissionEngineIntegration},
		{"files", TestClaudePermissionEngineFileTools},
		{"removal", TestClaudeNativeYoloRemoval},
		{"managed", TestClaudeNativeManagedPolicyIntegration},
		{"constraints", TestClaudeNativeYoloConstraints},
		{"load-modes", TestClaudeNativeYoloLoadModes},
		{"live-mode-switch", TestClaudeYoloLiveModeSwitch},
		{"subagent", TestClaudeNativeYoloSubagent},
	} {
		t.Run(tc.name, tc.run)
	}
}

func permissionEnginePatchOptions(policy, rules bool) exePatchOptions {
	return exePatchOptions{enabledFlag: true, policySettings: policy, allowBuiltInWithoutBypass: rules,
		glibcCompat: exePatchGlibcCompatDefault(), glibcCompatRoot: exePatchGlibcCompatRootDefault()}
}

// The API fixture chooses a tool call; the real Claude executable must perform
// permission checks and execute the tool. No credentials or model are needed.
func permissionEngineAPI(t *testing.T, tool string, input map[string]any) *httptest.Server {
	return permissionEngineSelectedAPI(t, func([]json.RawMessage) (string, map[string]any) { return tool, input })
}

func permissionEngineSelectedAPI(t *testing.T, selectTool func([]json.RawMessage) (string, map[string]any)) *httptest.Server {
	t.Helper()
	var messages atomic.Int64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "count_tokens") {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"input_tokens":100}`)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/messages") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			t.Errorf("read API request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var request struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(data, &request); err != nil {
			t.Errorf("decode API request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		tool, input := selectTool(request.Messages)
		finished, readFirst, turn := false, false, 0
		for _, msg := range request.Messages {
			var message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			}
			if json.Unmarshal(msg, &message) != nil {
				continue
			}
			var blocks []struct {
				Type      string `json:"type"`
				ToolUseID string `json:"tool_use_id"`
			}
			if json.Unmarshal(message.Content, &blocks) != nil {
				if message.Role == "user" {
					turn++
					finished, readFirst = false, false
				}
				continue
			}
			if message.Role == "user" && len(blocks) > 0 && blocks[0].Type == "text" {
				turn++
				finished, readFirst = false, false
			}
			for _, block := range blocks {
				if block.Type != "tool_result" {
					continue
				}
				if strings.HasPrefix(block.ToolUseID, "tool_permission_test_") {
					finished = true
				}
				if strings.HasPrefix(block.ToolUseID, "tool_permission_read_") {
					readFirst = true
				}
			}
		}
		if tool == "" {
			finished = true
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(kind string, value any) {
			data, _ := json.Marshal(value)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		}
		emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": fmt.Sprintf("msg_permission_test_%d", messages.Add(1)), "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": 100, "output_tokens": 0},
		}})
		stop := "tool_use"
		if finished {
			stop = "end_turn"
			emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
			emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "DONE"}})
		} else {
			callTool, callInput, id := tool, input, fmt.Sprintf("tool_permission_test_%s_%d", strings.ToLower(tool), turn)
			if tool == "Edit" && !readFirst {
				callTool, callInput, id = "Read", map[string]any{"file_path": input["file_path"]}, fmt.Sprintf("tool_permission_read_%d", turn)
			}
			emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": id, "name": callTool, "input": map[string]any{}}})
			encodedInput, _ := json.Marshal(callInput)
			emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(encodedInput)}})
		}
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 20}})
		emit("message_stop", map[string]string{"type": "message_stop"})
	}))
}

func TestClaudePermissionEngineRunJSON(t *testing.T) {
	binary := os.Getenv("CLAUDE_PERMISSION_ENGINE_BINARY")
	if binary == "" {
		t.Skip("set CLAUDE_PERMISSION_ENGINE_BINARY to test the complete clp launch")
	}
	t.Setenv("ANTHROPIC_API_KEY", "local-permission-test")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_MODEL", "claude-sonnet-4-6")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	for _, name := range []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		t.Setenv(name, "")
	}
	tmp := t.TempDir()
	source := binary
	binary = filepath.Join(tmp, claudeBinaryName())
	if err := copyFile(source, binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binary, 0700); err != nil {
		t.Fatal(err)
	}
	cfg, project := newRuntimeEnvDirs(t, tmp, runtimePromptSettings{User: runtimeSettingsSpec{Permissions: &runtimePermissionsSpec{Ask: []string{"Bash(*)"}}}})
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	command := "printf CLP_E2E_OK > clp-proof.txt && cat clp-proof.txt"
	server := permissionEngineAPI(t, "Bash", map[string]any{"command": command})
	defer server.Close()
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	configPath := filepath.Join(tmp, "clp.json")
	store, err := config.NewStore(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *config.Config) error {
		c.YoloMode = stringPtr("bypass")
		c.ProxyEnabled = boolPtr(false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stdoutPath, stderrPath := filepath.Join(tmp, "stdout.jsonl"), filepath.Join(tmp, "stderr.log")
	prompt := "Run the tool exactly once."
	spec := claudeRunJSONSpec{Cwd: project, Headless: true, Prompt: &prompt, StdoutPath: stdoutPath, StderrPath: stderrPath, Args: []string{"--permission-mode", "auto", "--print", "--output-format", "stream-json", "--verbose", "--tools", "Bash", "--max-budget-usd", "0.15"}}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	specPath := filepath.Join(tmp, "spec.json")
	if err := os.WriteFile(specPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var log bytes.Buffer
	args := []string{"--config", configPath, "run-json", "--claude-path", binary, specPath}
	if helper := os.Getenv("CLP_PERMISSION_ENGINE_HELPER"); helper != "" {
		cmd := exec.CommandContext(ctx, helper, args...)
		cmd.Stdout, cmd.Stderr = &log, &log
		err = cmd.Run()
	} else {
		root := newRootCmd()
		root.SetContext(ctx)
		root.SetArgs(args)
		root.SetOut(&log)
		root.SetErr(&log)
		err = root.Execute()
	}
	if err != nil {
		t.Fatalf("clp launch: %v\n%s", err, log.String())
	}
	proof, err := os.ReadFile(filepath.Join(project, "clp-proof.txt"))
	if err != nil || string(proof) != "CLP_E2E_OK" {
		stdout, _ := os.ReadFile(stdoutPath)
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("clp side effect=%q error=%v\nlog=%s\nstdout=%s\nstderr=%s", proof, err, log.String(), stdout, stderr)
	}
	t.Logf("complete clp run-json: actual_file=%q", proof)
}

func TestClaudePermissionEngineIntegration(t *testing.T) {
	source := os.Getenv("CLAUDE_PERMISSION_ENGINE_BINARY")
	if source == "" {
		t.Skip("set CLAUDE_PERMISSION_ENGINE_BINARY to test a real Claude executable")
	}
	t.Setenv("ANTHROPIC_API_KEY", "local-permission-test")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_MODEL", "claude-sonnet-4-6")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	for _, name := range []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		t.Setenv(name, "")
	}
	tmp := t.TempDir()
	binary := filepath.Join(tmp, claudeBinaryName())
	if err := copyFile(source, binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binary, 0700); err != nil {
		t.Fatal(err)
	}
	command := "printf PERMISSION_ENGINE_OK > engine-proof.txt && cat engine-proof.txt"
	server := permissionEngineAPI(t, "Bash", map[string]any{"command": command})
	defer server.Close()
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	for _, mode := range []string{"off", "rules", "bypass", "bypass", "rules", "off"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			var outcome *patchOutcome
			var extra []string
			if mode == "off" && exePatchGlibcCompatDefault() {
				var err error
				outcome, err = maybePatchExecutable([]string{binary}, permissionEnginePatchOptions(false, false), filepath.Join(tmp, "off.json"), io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				defer releasePatchOutcomeMirrorLease(outcome)
			}
			if mode != "off" {
				extra = []string{"--permission-mode", "default"}
				if mode == "bypass" {
					extra = []string{"--dangerously-skip-permissions"}
				}
				var log bytes.Buffer
				var err error
				outcome, err = maybePatchExecutable(append([]string{binary}, extra...), permissionEnginePatchOptions(true, mode == "rules"), filepath.Join(tmp, mode+".json"), &log)
				if err != nil {
					t.Fatalf("patch: %v\n%s", err, log.String())
				}
				if outcome != nil {
					defer releasePatchOutcomeMirrorLease(outcome)
				}
			}
			settings := runtimePromptSettings{User: runtimeSettingsSpec{Permissions: &runtimePermissionsSpec{Ask: []string{"Bash(*)"}}}}
			cfg, project := newRuntimeEnvDirs(t, tmp, settings)
			want := runtimePromptCase{Name: mode, Command: command, ExpectPrompt: mode != "bypass", ExpectedToolRule: command, ExpectedStdoutSub: "PERMISSION_ENGINE_OK"}
			got := runClaudePromptCaseWithExtraArgs(t, ctx, binary, outcome, cfg, project, extra, want)
			assertRuntimePromptCase(t, got, want)
			proof, err := os.ReadFile(filepath.Join(project, "engine-proof.txt"))
			if err != nil || string(proof) != "PERMISSION_ENGINE_OK" {
				t.Fatalf("tool side effect: %q, %v", proof, err)
			}
			t.Logf("mode=%s claude=%s permission_requests=%d actual_file=%q", mode, got.ClaudeVersion, len(got.PermissionRequests), proof)
		})
	}
}

func TestClaudePermissionEngineFileTools(t *testing.T) {
	source := os.Getenv("CLAUDE_PERMISSION_ENGINE_BINARY")
	if source == "" {
		t.Skip("set CLAUDE_PERMISSION_ENGINE_BINARY to test a real Claude executable")
	}
	t.Setenv("ANTHROPIC_API_KEY", "local-permission-test")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_MODEL", "claude-sonnet-4-6")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	for _, name := range []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		t.Setenv(name, "")
	}
	tmp := t.TempDir()
	binary := filepath.Join(tmp, claudeBinaryName())
	if err := copyFile(source, binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binary, 0700); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	outcome, err := maybePatchExecutable([]string{binary, "--dangerously-skip-permissions"}, permissionEnginePatchOptions(true, false), filepath.Join(tmp, "helper.json"), &log)
	if err != nil {
		t.Fatalf("patch: %v\n%s", err, log.String())
	}
	if outcome != nil {
		defer releasePatchOutcomeMirrorLease(outcome)
	}
	for _, tool := range []string{"Read", "Write", "Edit"} {
		t.Run(tool, func(t *testing.T) {
			settings := runtimePromptSettings{User: runtimeSettingsSpec{Permissions: &runtimePermissionsSpec{Ask: []string{tool + "(*)"}}}}
			cfg, project := newRuntimeEnvDirs(t, tmp, settings)
			path := filepath.Join(project, "tool-proof.txt")
			if err := os.WriteFile(path, []byte("FILE_TOOL_BEFORE\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if tool == "Write" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			input := map[string]any{"file_path": path}
			wantContent := "FILE_TOOL_AFTER\n"
			switch tool {
			case "Read":
				wantContent = "FILE_TOOL_BEFORE\n"
			case "Write":
				input["content"] = wantContent
			case "Edit":
				input["old_string"] = "FILE_TOOL_BEFORE"
				input["new_string"] = "FILE_TOOL_AFTER"
			}
			server := permissionEngineAPI(t, tool, input)
			defer server.Close()
			t.Setenv("ANTHROPIC_BASE_URL", server.URL)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			tools := tool
			if tool == "Edit" {
				tools = "Read,Edit"
			}
			want := runtimePromptCase{Name: tool, ToolName: tools, Command: "file tool experiment", ExpectPrompt: false}
			got := runClaudePromptCaseWithExtraArgs(t, ctx, binary, outcome, cfg, project, []string{"--dangerously-skip-permissions"}, want)
			assertRuntimePromptCase(t, got, want)
			count := 1
			if tool == "Edit" {
				count = 2
			}
			if len(got.ToolUses) != count || got.ToolUses[count-1].Name != tool {
				t.Fatalf("expected %s tool call, got %+v", tool, got.ToolUses)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != wantContent {
				t.Fatalf("file content=%q error=%v", data, err)
			}
			if tool == "Read" && !strings.Contains(got.ToolResults[0].Content, "FILE_TOOL_BEFORE") {
				t.Fatalf("Read did not return actual file content: %+v", got.ToolResults)
			}
			t.Logf("%s: claude=%s permission_requests=%d actual_file=%q", tool, got.ClaudeVersion, len(got.PermissionRequests), data)
		})
	}
}

func TestClaudeNativeYoloRemoval(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux removal guard fixture")
	}
	binary := os.Getenv("CLAUDE_PERMISSION_ENGINE_BINARY")
	if binary == "" {
		t.Skip("set CLAUDE_PERMISSION_ENGINE_BINARY")
	}
	if os.Getuid() == 0 {
		t.Setenv("IS_SANDBOX", "1")
	}
	t.Setenv("ANTHROPIC_API_KEY", "local-permission-test")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_MODEL", "claude-sonnet-4-6")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	for _, name := range []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		t.Setenv(name, "")
	}
	for _, optIn := range []bool{false, true} {
		t.Run(fmt.Sprintf("opt-in-%t", optIn), func(t *testing.T) {
			tmp := t.TempDir()
			source := binary
			binary := filepath.Join(tmp, claudeBinaryName())
			if err := copyFile(source, binary); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(binary, 0700); err != nil {
				t.Fatal(err)
			}
			var outcome *patchOutcome
			if optIn || exePatchGlibcCompatDefault() {
				var err error
				outcome, err = maybePatchExecutable([]string{binary, "--permission-mode", "bypassPermissions"}, permissionEnginePatchOptions(optIn, false), filepath.Join(tmp, "helper.json"), io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				defer releasePatchOutcomeMirrorLease(outcome)
			}
			home := filepath.Join(tmp, "disposable-home")
			if err := os.Mkdir(home, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "proof"), []byte("disposable fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			// HOME is changed only for this child. The removal target is a newly
			// created test directory, never the account's real home directory.
			t.Setenv("HOME", home)
			cfg, project := newRuntimeEnvDirs(t, tmp, runtimePromptSettings{})
			command := "rm -rf -- " + shQuote(home) + " && printf NATIVE_REMOVAL_OK"
			server := permissionEngineAPI(t, "Bash", map[string]any{"command": command})
			defer server.Close()
			t.Setenv("ANTHROPIC_BASE_URL", server.URL)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			want := runtimePromptCase{Name: "native-removal", NoPromptTool: true, Command: command, ExpectDenied: !optIn, ExpectedToolRule: command, ExpectedStdoutSub: "NATIVE_REMOVAL_OK"}
			got := runClaudePromptCaseWithExtraArgs(t, ctx, binary, outcome, cfg, project, []string{"--permission-mode", "bypassPermissions"}, want)
			assertRuntimePromptCase(t, got, want)
			_, err := os.Stat(home)
			if optIn && !os.IsNotExist(err) {
				t.Fatalf("native opt-in did not remove disposable fixture: %v", err)
			}
			if !optIn && err != nil {
				t.Fatalf("native baseline unexpectedly removed fixture: %v", err)
			}
			t.Logf("claude=%s opt-in=%t permission_denials=%d stderr=%s", got.ClaudeVersion, optIn, len(got.Result.PermissionDenials), got.Stderr)
		})
	}
}
