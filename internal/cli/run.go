package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/baaaaaaaka/claude_code_helper/internal/config"
	"github.com/baaaaaaaka/claude_code_helper/internal/env"
	"github.com/baaaaaaaka/claude_code_helper/internal/ids"
	"github.com/baaaaaaaka/claude_code_helper/internal/manager"
	"github.com/baaaaaaaka/claude_code_helper/internal/proc"
	"github.com/baaaaaaaka/claude_code_helper/internal/stack"
)

var (
	stackStart               = stack.Start
	releasePatchPrepMemoryFn = releasePatchPrepMemory
)

func newRunCmd(root *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run [profile] -- [cmd args...]",
		Short: "Run a command using direct mode or an SSH-backed local proxy",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Keep `run` working, but also auto-init when no profiles exist.
			return runLike(cmd, root, true)
		},
	}
	cmd.Flags().Bool("yolo", false, "Run Claude in YOLO bypass permission mode")
	return cmd
}

func runLike(cmd *cobra.Command, root *rootOptions, autoInit bool) error {
	all := cmd.Flags().Args()
	dash := cmd.Flags().ArgsLenAtDash()

	before := all
	after := []string{}
	if dash >= 0 {
		before = all[:dash]
		after = all[dash:]
	}

	var profileRef string
	if len(before) > 0 {
		profileRef = before[0]
	}
	if len(before) > 1 {
		return fmt.Errorf("unexpected args before -- (only profile is allowed)")
	}
	if len(after) == 0 {
		after = []string{"claude"}
	}
	yoloEnabled, err := runYoloFlag(cmd)
	if err != nil {
		return err
	}
	store, err := config.NewStore(root.configPath)
	if err != nil {
		return err
	}
	possibleClaude := isClaudeBinaryArg(after[0]) || versionedClaudeName.MatchString(strings.ToLower(filepath.Base(after[0])))
	if !cmd.Flags().Changed("yolo") && possibleClaude && !isClaudeBackgroundControl(after[1:]) {
		cfg, err := store.Load()
		if err != nil {
			return err
		}
		yoloEnabled = resolveYoloEnabled(cfg)
	}
	if yoloEnabled {
		verifiedClaude := isClaudeYoloExecutable(after[0], after[0])
		if !verifiedClaude && cmd.Flags().Changed("yolo") {
			return fmt.Errorf("--yolo can only be used when running Claude")
		}
		yoloEnabled = verifiedClaude
	}
	if yoloEnabled {
		after, err = prepareRunYoloArgs(after, root.configPath)
		if err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	patchState, err := maybePatchExecutableCtxFn(ctx, after, root.exePatch, root.configPath, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	releasePatchPrepMemoryFn(after, root.exePatch, patchState)
	if root.exePatch.dryRun && root.exePatch.enabled() {
		return nil
	}

	// An explicit positional profile keeps the historical "force proxy" behavior.
	// Without a profile, `run` follows the saved direct/proxy preference just
	// like the TUI and history commands.
	runOpts := defaultRunTargetOptions()
	if yoloEnabled && hasYoloBypassPermissionsArg(after) {
		runOpts.YoloEnabled = true
		runOpts.OnYoloRetryPrepare = func(nextArgs []string) (*patchOutcome, error) {
			return maybePatchExecutableCtxFn(ctx, nextArgs, root.exePatch, root.configPath, cmd.ErrOrStderr())
		}
	}
	if profileRef != "" {
		profile, cfg, err := ensureProfile(ctx, store, profileRef, autoInit, cmd.OutOrStdout())
		if err != nil {
			return err
		}
		return runWithProfileOptions(ctx, store, profile, cfg.Instances, after, patchState, runOpts)
	}

	pref, err := ensureProxyPreference(ctx, store, "", cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	useProxy, cfg := pref.Enabled, pref.Cfg

	if useProxy {
		profile, cfgWithProfile, err := ensureProfile(ctx, store, "", autoInit, cmd.OutOrStdout())
		if err != nil {
			return err
		}
		cfg = cfgWithProfile
		if pref.NeedsPersist {
			if err := persistProxyPreference(store, true); err != nil {
				return err
			}
		}
		return runWithProfileOptions(ctx, store, profile, cfg.Instances, after, patchState, runOpts)
	}

	if pref.NeedsPersist {
		if err := persistProxyPreference(store, false); err != nil {
			return err
		}
	}

	runOpts.UseProxy = false
	return runTargetWithFallbackWithOptionsFn(ctx, after, "", nil, patchState, nil, runOpts)
}

func runYoloFlag(cmd *cobra.Command) (bool, error) {
	if cmd == nil || cmd.Flags().Lookup("yolo") == nil {
		return false, nil
	}
	return cmd.Flags().GetBool("yolo")
}

func prepareRunYoloArgs(cmdArgs []string, configPath string) ([]string, error) {
	// A background management command uses the existing worker's settings.
	if isClaudeBackgroundControl(cmdArgs[1:]) {
		return cmdArgs, nil
	}
	args := make([]string, 0, len(cmdArgs))
	args = append(args, cmdArgs[0])
	var yoloArgs []string
	for i := 1; i < len(cmdArgs); i++ {
		arg := cmdArgs[i]
		if arg == "--" {
			args = append(args, cmdArgs[i:]...)
			break
		}
		switch {
		case arg == "--permission-mode":
			if i+1 < len(cmdArgs) && !strings.HasPrefix(cmdArgs[i+1], "-") {
				i++
				if cmdArgs[i] == "bypassPermissions" {
					yoloArgs = []string{"--permission-mode", "bypassPermissions"}
				}
			}
		case strings.HasPrefix(arg, "--permission-mode="):
			if arg == "--permission-mode=bypassPermissions" {
				yoloArgs = []string{arg}
			}
		default:
			args = append(args, arg)
		}
	}
	if hasYoloBypassPermissionsArg(args) {
		return args, nil
	}
	if len(yoloArgs) == 0 {
		yoloArgs = resolveYoloBypassArgs(cmdArgs[0], configPath)
	}
	if len(yoloArgs) == 0 {
		return nil, fmt.Errorf("yolo: this Claude build does not expose bypass flags")
	}
	out := make([]string, 0, len(args)+len(yoloArgs))
	out = append(out, args[0])
	out = append(out, yoloArgs...)
	out = append(out, args[1:]...)
	return out, nil
}

func isClaudeBackgroundControl(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "attach", "respawn", "logs", "stop", "kill", "rm", "agents":
		return true
	}
	return false
}

func releasePatchPrepMemory(cmdArgs []string, opts exePatchOptions, outcome *patchOutcome) {
	if runtimeGOOS == "windows" || !opts.enabled() {
		return
	}

	targetPath := ""
	if outcome != nil {
		targetPath = firstNonEmpty(outcome.SourcePath, outcome.TargetPath)
	}
	if targetPath == "" && len(cmdArgs) > 0 {
		exePath, err := execLookPathFn(cmdArgs[0])
		if err != nil {
			return
		}
		resolvedPath, err := resolveExecutablePathFn(exePath)
		if err != nil {
			return
		}
		targetPath = resolvedPath
	}
	if targetPath == "" {
		return
	}

	info, err := os.Stat(targetPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 64<<20 {
		return
	}

	runtime.GC()
	debug.FreeOSMemory()
}

func selectProfile(cfg config.Config, ref string) (config.Profile, error) {
	if ref != "" {
		if p, ok := cfg.FindProfile(ref); ok {
			return p, nil
		}
		return config.Profile{}, fmt.Errorf("profile %q not found", ref)
	}
	if len(cfg.Profiles) == 0 {
		return config.Profile{}, fmt.Errorf("no profiles found; run `claude-proxy init` (or run `claude-proxy` to create one)")
	}
	if len(cfg.Profiles) == 1 {
		return cfg.Profiles[0], nil
	}
	return config.Profile{}, fmt.Errorf("multiple profiles exist; specify one: `claude-proxy <profile>` or `claude-proxy run <profile> -- ...`")
}

func runWithExistingInstance(ctx context.Context, hc manager.HealthClient, inst config.Instance, cmdArgs []string, patchOutcome *patchOutcome) error {
	return runWithExistingInstanceOptions(ctx, hc, inst, cmdArgs, patchOutcome, defaultRunTargetOptions())
}

func runWithExistingInstanceOptions(
	ctx context.Context,
	hc manager.HealthClient,
	inst config.Instance,
	cmdArgs []string,
	patchOutcome *patchOutcome,
	opts runTargetOptions,
) error {
	if err := hc.WaitReady(ctx, inst.HTTPPort, inst.ID); err != nil {
		return err
	}
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", inst.HTTPPort)
	return runTargetSupervisedWithOptions(ctx, cmdArgs, proxyURL, func() error {
		return hc.CheckHTTPProxyContext(ctx, inst.HTTPPort, inst.ID)
	}, patchOutcome, nil, opts)
}

func runWithNewStack(ctx context.Context, store *config.Store, profile config.Profile, cmdArgs []string, patchOutcome *patchOutcome) error {
	return runWithNewStackOptions(ctx, store, profile, cmdArgs, patchOutcome, defaultRunTargetOptions())
}

func runWithNewStackOptions(
	ctx context.Context,
	store *config.Store,
	profile config.Profile,
	cmdArgs []string,
	patchOutcome *patchOutcome,
	opts runTargetOptions,
) error {
	instanceID, err := ids.New()
	if err != nil {
		return err
	}

	st, err := stackStart(profile, instanceID, stack.Options{})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close(context.Background()) }()

	proxyURL := st.HTTPProxyURL()

	if len(cmdArgs) == 0 {
		return fmt.Errorf("missing command")
	}

	hc := manager.NewHealthClient(1 * time.Second)
	defer hc.Close()
	return runTargetSupervisedWithOptions(ctx, cmdArgs, proxyURL, func() error {
		return hc.CheckHTTPProxyContext(ctx, st.HTTPPort, instanceID)
	}, patchOutcome, st.Fatal(), opts)
}

func runWithProfile(
	ctx context.Context,
	store *config.Store,
	profile config.Profile,
	instances []config.Instance,
	cmdArgs []string,
	patchOutcome *patchOutcome,
) error {
	return runWithProfileOptions(ctx, store, profile, instances, cmdArgs, patchOutcome, defaultRunTargetOptions())
}

func runWithProfileOptions(
	ctx context.Context,
	store *config.Store,
	profile config.Profile,
	instances []config.Instance,
	cmdArgs []string,
	patchOutcome *patchOutcome,
	opts runTargetOptions,
) error {
	hc := manager.NewHealthClient(1 * time.Second)
	defer hc.Close()
	if inst := manager.FindReusableInstance(instances, profile.ID, hc); inst != nil {
		return runWithExistingInstanceOptions(ctx, hc, *inst, cmdArgs, patchOutcome, opts)
	}
	return runWithNewStackOptions(ctx, store, profile, cmdArgs, patchOutcome, opts)
}

type runTargetOptions struct {
	Cwd      string
	ExtraEnv []string
	UseProxy bool
	// PreserveTTY keeps stdout/stderr attached to the terminal for interactive CLIs.
	PreserveTTY        bool
	CaptureTTYOutput   bool
	PrepareIO          func() (*runTargetIO, error)
	StatusWriter       io.Writer
	YoloEnabled        bool
	RequireClaudePatch bool
	OnYoloRetryPrepare func([]string) (*patchOutcome, error)
	OnPatchFallback    func() error
}

type runTargetIO struct {
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	Closers []io.Closer
}

func (files *runTargetIO) Close() error {
	if files == nil {
		return nil
	}
	var firstErr error
	for _, closer := range files.Closers {
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func defaultRunTargetOptions() runTargetOptions {
	return runTargetOptions{UseProxy: true}
}

func (opts runTargetOptions) statusWriter() io.Writer {
	if opts.StatusWriter != nil {
		return opts.StatusWriter
	}
	return os.Stderr
}

func appendEnvOverrides(envVars []string, overrides []string) []string {
	out := append([]string{}, envVars...)
	for _, kv := range overrides {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		replaced := false
		for i, existing := range out {
			existingKey, _, existingOK := strings.Cut(existing, "=")
			if existingOK && sameRuntimeEnvKey(existingKey, key) {
				out[i] = kv
				replaced = true
			}
		}
		if !replaced {
			out = append(out, kv)
		}
	}
	return out
}

func sameRuntimeEnvKey(a string, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func runTargetSupervised(
	ctx context.Context,
	cmdArgs []string,
	proxyURL string,
	healthCheck func() error,
	patchOutcome *patchOutcome,
	fatalCh <-chan error,
) error {
	return runTargetSupervisedWithOptions(ctx, cmdArgs, proxyURL, healthCheck, patchOutcome, fatalCh, defaultRunTargetOptions())
}

func runTargetSupervisedWithOptions(
	ctx context.Context,
	cmdArgs []string,
	proxyURL string,
	healthCheck func() error,
	patchOutcome *patchOutcome,
	fatalCh <-chan error,
	opts runTargetOptions,
) error {
	if len(cmdArgs) == 0 {
		return fmt.Errorf("missing command")
	}
	return runTargetWithFallbackWithOptions(ctx, cmdArgs, proxyURL, healthCheck, patchOutcome, fatalCh, opts)
}

func terminateProcess(p *os.Process, grace time.Duration) error {
	if p == nil {
		return nil
	}

	_ = p.Signal(os.Interrupt)

	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !proc.IsAlive(p.Pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	return p.Kill()
}

const maxOutputCaptureBytes = 64 * 1024

type limitedBuffer struct {
	buf []byte
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 || len(p) == 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if len(b.buf)+len(p) > b.max {
		overflow := len(b.buf) + len(p) - b.max
		b.buf = append(b.buf[overflow:], p...)
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return string(b.buf)
}

type synchronizedLimitedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *synchronizedLimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 || len(p) == 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if len(b.buf)+len(p) > b.max {
		overflow := len(b.buf) + len(p) - b.max
		b.buf = append(b.buf[overflow:], p...)
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *synchronizedLimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func runTargetWithFallback(
	ctx context.Context,
	cmdArgs []string,
	proxyURL string,
	healthCheck func() error,
	patchOutcome *patchOutcome,
	fatalCh <-chan error,
) error {
	return runTargetWithFallbackWithOptions(ctx, cmdArgs, proxyURL, healthCheck, patchOutcome, fatalCh, defaultRunTargetOptions())
}

func runTargetWithFallbackWithOptions(
	ctx context.Context,
	cmdArgs []string,
	proxyURL string,
	healthCheck func() error,
	patchState *patchOutcome,
	fatalCh <-chan error,
	opts runTargetOptions,
) error {
	if err := waitPatchedExecutableReadyFn(ctx, patchState); err != nil {
		return err
	}
	leasedOutcomes := []*patchOutcome{patchState}
	defer func() {
		for _, outcome := range leasedOutcomes {
			releasePatchOutcomeMirrorLease(outcome)
		}
	}()
	attempt := 0
	yoloRetried := false
	patchChecked := false
	statusWriter := opts.statusWriter()
	for {
		attempt++
		stdoutBuf := &synchronizedLimitedBuffer{max: maxOutputCaptureBytes}
		stderrBuf := &synchronizedLimitedBuffer{max: maxOutputCaptureBytes}
		launchArgs := commandArgsForOutcome(patchState, cmdArgs)
		attemptOpts := opts
		if patchState != nil && len(patchState.LaunchEnv) > 0 {
			attemptOpts.ExtraEnv = append(append([]string{}, attemptOpts.ExtraEnv...), patchState.LaunchEnv...)
		}
		if attemptOpts.PreserveTTY && (attemptOpts.YoloEnabled || (patchState != nil && patchState.RollbackOnStartupFailure)) {
			attemptOpts.CaptureTTYOutput = true
		}
		err := runTargetOnceWithOptions(ctx, launchArgs, proxyURL, healthCheck, fatalCh, stdoutBuf, stderrBuf, attemptOpts)
		if err == nil {
			return nil
		}
		out := stdoutBuf.String() + stderrBuf.String()
		if opts.YoloEnabled && !yoloRetried && isYoloFailure(err, out) {
			yoloRetried = true
			nextArgs := prepareYoloRetryArgs(cmdArgs, out, isYoloRuntimeFailure(err) || looksLikeYoloRuntimeFailure(out))
			if opts.OnYoloRetryPrepare != nil {
				patchState, err = opts.OnYoloRetryPrepare(nextArgs)
				if err != nil {
					return err
				}
				leasedOutcomes = append(leasedOutcomes, patchState)
				if err := waitPatchedExecutableReadyFn(ctx, patchState); err != nil {
					return err
				}
				patchChecked = false
			}
			cmdArgs = nextArgs
			continue
		}
		if patchState != nil && patchState.RollbackOnStartupFailure && !patchChecked {
			patchChecked = true
			if isPatchedBinaryStartupFailure(err, out) {
				_, _ = fmt.Fprintln(statusWriter, "exe-patch: detected startup failure; restoring backup")
				releasePatchOutcomeMirrorLease(patchState)
				if restoreErr := restoreExecutableFromBackup(patchState); restoreErr != nil {
					return fmt.Errorf("restore patched executable: %w", restoreErr)
				}
				if historyErr := cleanupPatchHistory(patchState); historyErr != nil {
					return fmt.Errorf("cleanup patch history: %w", historyErr)
				}
				if recordErr := recordPatchFailure(patchState.ConfigPath, patchState, formatFailureReason(err, out)); recordErr != nil {
					_, _ = fmt.Fprintf(statusWriter, "exe-patch: failed to record patch failure: %v\n", recordErr)
				}
				if opts.YoloEnabled || opts.RequireClaudePatch {
					return err
				}
				if opts.OnPatchFallback != nil {
					_ = opts.OnPatchFallback()
				}
				patchState = nil
				continue
			}
		}
		return err
	}
}

func runTargetOnce(
	ctx context.Context,
	cmdArgs []string,
	proxyURL string,
	healthCheck func() error,
	fatalCh <-chan error,
	stdoutBuf io.Writer,
	stderrBuf io.Writer,
) error {
	return runTargetOnceWithOptions(ctx, cmdArgs, proxyURL, healthCheck, fatalCh, stdoutBuf, stderrBuf, defaultRunTargetOptions())
}

// recoveryBudget preserves the existing failure policy while allowing a bounded SSH recovery.
type recoveryBudget struct{ since time.Time }

func (b *recoveryBudget) Allow(err error, now time.Time) bool {
	if !errors.Is(err, manager.ErrRecovering) {
		return false
	}
	if b.since.IsZero() {
		b.since = now
	}
	return now.Sub(b.since) < 90*time.Second
}

func runTargetOnceWithOptions(
	ctx context.Context,
	cmdArgs []string,
	proxyURL string,
	healthCheck func() error,
	fatalCh <-chan error,
	stdoutBuf io.Writer,
	stderrBuf io.Writer,
	opts runTargetOptions,
) error {
	envVars := os.Environ()
	if opts.UseProxy {
		envVars = env.WithProxy(envVars, proxyURL)
	}
	if len(opts.ExtraEnv) > 0 {
		envVars = appendEnvOverrides(envVars, opts.ExtraEnv)
	}

	hasCustomIO := opts.PrepareIO != nil
	if opts.PreserveTTY && !hasCustomIO && opts.CaptureTTYOutput {
		err := runTargetOnceWithCapturedTTYOutput(ctx, cmdArgs, envVars, healthCheck, fatalCh, stdoutBuf, stderrBuf, opts)
		if err == nil || !errors.Is(err, errTTYCaptureUnavailable) {
			return err
		}
	}

	var ioFiles *runTargetIO
	if opts.PrepareIO != nil {
		var err error
		ioFiles, err = opts.PrepareIO()
		if err != nil {
			return err
		}
		defer func() { _ = ioFiles.Close() }()
	}

	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	cmd.Env = envVars
	stdin := io.Reader(os.Stdin)
	if ioFiles != nil && ioFiles.Stdin != nil {
		stdin = ioFiles.Stdin
	}
	cmd.Stdin = stdin
	if opts.PreserveTTY && !hasCustomIO {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	} else {
		stdoutTarget := io.Writer(os.Stdout)
		if ioFiles != nil && ioFiles.Stdout != nil {
			stdoutTarget = ioFiles.Stdout
		}
		if stdoutBuf != nil {
			cmd.Stdout = io.MultiWriter(stdoutTarget, stdoutBuf)
		} else {
			cmd.Stdout = stdoutTarget
		}
		stderrTarget := io.Writer(os.Stderr)
		if ioFiles != nil && ioFiles.Stderr != nil {
			stderrTarget = ioFiles.Stderr
		}
		if stderrBuf != nil {
			cmd.Stderr = io.MultiWriter(stderrTarget, stderrBuf)
		} else {
			cmd.Stderr = stderrTarget
		}
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var runtimeTicker *time.Ticker
	if hasCustomIO && opts.YoloEnabled && (stdoutBuf != nil || stderrBuf != nil) {
		runtimeTicker = time.NewTicker(100 * time.Millisecond)
		defer runtimeTicker.Stop()
	}

	failures := 0
	var recovery recoveryBudget
	for {
		select {
		case err := <-done:
			return err
		case err := <-fatalCh:
			_ = terminateProcess(cmd.Process, 2*time.Second)
			<-done
			return fmt.Errorf("proxy stack failed; terminated target: %w", err)
		case <-ctx.Done():
			_ = terminateProcess(cmd.Process, 2*time.Second)
			<-done
			return ctx.Err()
		case <-ticker.C:
			if healthCheck == nil {
				continue
			}
			if err := healthCheck(); err != nil {
				if recovery.Allow(err, time.Now()) {
					continue
				}
				failures++
				if failures >= 3 {
					_ = terminateProcess(cmd.Process, 2*time.Second)
					<-done
					return fmt.Errorf("proxy unhealthy; terminated target: %w", err)
				}
				continue
			}
			failures = 0
			recovery = recoveryBudget{}
		case <-tickerChan(runtimeTicker):
			if !looksLikeYoloRuntimeFailure(capturedTTYOutput(stdoutBuf, stderrBuf)) {
				continue
			}
			_ = terminateProcess(cmd.Process, 2*time.Second)
			waitForTTYSessionExit(done)
			return errYoloRuntimeFailure
		}
	}
}

func tickerChan(t *time.Ticker) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}

func prepareYoloRetryArgs(cmdArgs []string, output string, runtimeFailure bool) []string {
	nextArgs := stripYoloArgs(cmdArgs)
	if runtimeFailure {
		if len(nextArgs) == 1 && isClaudeYoloExecutable(nextArgs[0], nextArgs[0]) {
			return append(append([]string(nil), cmdArgs...), "--continue")
		}
		return cmdArgs
	}
	modeArgs := []string{"--permission-mode", "bypassPermissions"}
	if strings.Contains(strings.ToLower(output), "permission-mode") {
		modeArgs = []string{"--dangerously-skip-permissions"}
	}
	args := append([]string{nextArgs[0]}, modeArgs...)
	return append(args, nextArgs[1:]...)
}

func isPatchedBinaryFailure(err error, output string) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(output)
	if strings.Contains(lower, "@bun @bytecode") || strings.Contains(lower, "@bun/@bytecode") {
		return true
	}
	if strings.Contains(lower, "module not found") && strings.Contains(lower, "bun") {
		return true
	}
	return false
}
