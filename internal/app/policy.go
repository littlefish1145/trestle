package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"trestle/internal/config"
	"trestle/internal/policy"
	"trestle/internal/processx"
)

// AssessTargets resolves the project against the toolchain and returns each
// target's policy status.
func AssessTargets(ctx context.Context, path string) (config.Config, map[string]policy.Status, error) {
	cfg, statuses, _, err := AssessTargetsWithReport(ctx, path)
	return cfg, statuses, err
}

// AssessTargetsWithReport is AssessTargets returning the diagnostic report that
// explains the statuses and any toolchain selection error.
func AssessTargetsWithReport(ctx context.Context, path string) (config.Config, map[string]policy.Status, policy.Report, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return cfg, nil, policy.Report{}, err
	}
	root, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return cfg, nil, policy.Report{}, err
	}
	cfg, report, err := policy.ApplyWithReportAt(ctx, cfg, root)
	if err != nil {
		return cfg, nil, report, err
	}
	statuses, selected, selectionErr, _ := policy.AssessWithToolchainAt(ctx, cfg, root)
	report.Toolchain = selected
	if selectionErr != nil {
		report.ToolchainError = selectionErr.Error()
	}
	return cfg, statuses, report, nil
}

// ExecuteTask runs a named argv task. The TUI uses PreviewTask and
// ExecuteTaskPreview so the confirmed command and settings are pinned.
func ExecuteTask(ctx context.Context, path, name string, progress func(string)) error {
	preview, err := PreviewTask(path, name)
	if err != nil {
		return err
	}
	return ExecuteTaskPreview(ctx, path, name, preview, progress)
}

// ExecuteTaskExpected runs a task only when its current definition still matches
// expected, guarding against a stale preview.
func ExecuteTaskExpected(ctx context.Context, path, name string, expected config.Task, progress func(string)) error {
	preview, err := PreviewTask(path, name)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(preview.Task, expected) {
		return fmt.Errorf("task %q changed after preview; refresh and review it again", name)
	}
	return ExecuteTaskPreview(ctx, path, name, preview, progress)
}

// PreviewTask resolves a named task against the current project, returning the
// command, working directory, settings changes, and a fingerprint of the
// configuration it was previewed against.
func PreviewTask(path, name string) (config.TaskPreview, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config.TaskPreview{}, err
	}
	cfg, err := config.Decode(path, data)
	if err != nil {
		return config.TaskPreview{}, err
	}
	task, ok := cfg.Tasks[name]
	if !ok {
		return config.TaskPreview{}, fmt.Errorf("unknown task %q", name)
	}
	directory, err := taskDirectory(path, task.WorkingDir)
	if err != nil {
		return config.TaskPreview{}, err
	}
	keys := make([]string, 0, len(task.Set))
	for key := range task.Set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	changes := make([]config.TaskSettingChange, 0, len(keys))
	for _, key := range keys {
		value := task.Set[key]
		before := taskSettingValue(cfg, key)
		if err := applyTaskSettingAt(&cfg, path, key, value); err != nil {
			return config.TaskPreview{}, err
		}
		after := taskSettingValue(cfg, key)
		if before != after {
			changes = append(changes, config.TaskSettingChange{Field: key, Before: before, After: after})
		}
	}
	if err := validateTaskResult(cfg); err != nil {
		return config.TaskPreview{}, err
	}
	return config.TaskPreview{Task: task, WorkingDir: directory, Timeout: task.Timeout, Changes: changes, Fingerprint: fmt.Sprintf("%x", sha256.Sum256(data))}, nil
}

func taskDirectory(configPath, workingDir string) (string, error) {
	root, err := filepath.Abs(filepath.Dir(configPath))
	if err != nil {
		return "", err
	}
	directory := root
	if workingDir != "" {
		if filepath.IsAbs(workingDir) {
			directory = filepath.Clean(workingDir)
		} else {
			directory = filepath.Join(root, workingDir)
		}
	}
	info, err := os.Stat(directory)
	if err != nil {
		return "", fmt.Errorf("task working directory %q: %w", directory, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("task working directory %q is not a directory", directory)
	}
	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return "", fmt.Errorf("task working directory %q: %w", directory, err)
	}
	return filepath.Clean(resolved), nil
}

func taskSettingValue(cfg config.Config, key string) string {
	switch key {
	case "build.profile":
		return cfg.Build.Profile
	case "toolchain.c":
		return cfg.Toolchain.C
	case "toolchain.cxx":
		return cfg.Toolchain.CXX
	case "toolchain.mode":
		return cfg.Toolchain.Mode
	case "toolchain.wsl_distribution":
		return cfg.Toolchain.WSLDistribution
	case "vcpkg.root":
		return cfg.Vcpkg.Root
	case "vcpkg.triplet":
		return cfg.Vcpkg.Triplet
	case "conan.root":
		return cfg.Conan.Root
	case "conan.profile":
		return cfg.Conan.Profile
	}
	return ""
}

func executeTaskPreview(ctx context.Context, path, name string, preview config.TaskPreview, progress func(string)) error {
	before, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(before)) != preview.Fingerprint {
		return fmt.Errorf("task %q or project settings changed after preview; refresh and review it again", name)
	}
	cfg, err := config.Decode(path, before)
	if err != nil {
		return err
	}
	task, ok := cfg.Tasks[name]
	if !ok || !reflect.DeepEqual(task, preview.Task) {
		return fmt.Errorf("task %q changed after preview; refresh and review it again", name)
	}
	directory, err := taskDirectory(path, task.WorkingDir)
	if err != nil {
		return err
	}
	if directory != preview.WorkingDir {
		return fmt.Errorf("task %q working directory changed after preview", name)
	}
	if err := applyTaskSettings(&cfg, path, task.Set); err != nil {
		return err
	}
	if err := validateTaskResult(cfg); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("task %q cancelled before execution: %w", name, err)
	}
	if err := runTaskCommand(ctx, name, task, directory, progress); err != nil {
		return err
	}
	return saveTaskSettings(ctx, path, name, before, cfg, task, preview, progress)
}

// applyTaskSettings applies every setting a task pins, resolving relative roots
// against the project before validation.
func applyTaskSettings(cfg *config.Config, path string, settings map[string]string) error {
	for key, value := range settings {
		if err := applyTaskSettingAt(cfg, path, key, value); err != nil {
			return err
		}
	}
	return nil
}

// runTaskCommand runs a task's command in its working directory, honouring the
// task timeout and context cancellation. Tasks without a command are a no-op.
func runTaskCommand(ctx context.Context, name string, task config.Task, directory string, progress func(string)) error {
	if len(task.Command) == 0 {
		return nil
	}
	commandCtx := ctx
	if task.Timeout != "" {
		duration, parseErr := time.ParseDuration(task.Timeout)
		if parseErr != nil {
			return parseErr
		}
		var cancel context.CancelFunc
		commandCtx, cancel = context.WithTimeout(ctx, duration)
		defer cancel()
	}
	command := exec.Command(task.Command[0], task.Command[1:]...)
	command.Dir = directory
	command.WaitDelay = 2 * time.Second
	prepareTaskProcess(command)
	writer := &taskWriter{progress: processx.Notify(ctx, progress)}
	var output io.Writer = writer
	if raw := processx.Output(ctx); raw != nil {
		output = io.MultiWriter(raw, writer)
	}
	command.Stdout, command.Stderr = output, output
	if progress != nil {
		progress("Running in " + directory + ": " + fmt.Sprintf("%q", task.Command))
	}
	if err := commandCtx.Err(); err != nil {
		if err == context.DeadlineExceeded {
			return fmt.Errorf("task %q timed out before execution: %w", name, err)
		}
		return fmt.Errorf("task %q cancelled before execution: %w", name, err)
	}
	var stoppedByContext error
	var runErr error
	if runErr = command.Start(); runErr == nil {
		done := make(chan error, 1)
		go func() { done <- command.Wait() }()
		select {
		case runErr = <-done:
		case <-commandCtx.Done():
			terminateTaskProcess(command)
			<-done
			stoppedByContext = commandCtx.Err()
		}
	}
	writer.Flush()
	if stoppedByContext == context.DeadlineExceeded {
		return fmt.Errorf("task %q timed out after %s: %w", name, task.Timeout, context.DeadlineExceeded)
	}
	if stoppedByContext == context.Canceled {
		return fmt.Errorf("task %q cancelled: %w", name, context.Canceled)
	}
	if runErr != nil {
		return fmt.Errorf("task %q command failed: %w", name, runErr)
	}
	return nil
}

// saveTaskSettings persists the settings a task applied, first checking that the
// configuration still matches the previewed snapshot.
func saveTaskSettings(ctx context.Context, path, name string, before []byte, cfg config.Config, task config.Task, preview config.TaskPreview, progress func(string)) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("task %q cancelled before saving settings: %w", name, err)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(before, current) {
		return fmt.Errorf("E_CONFIG_CONFLICT: task %q did not save settings: trestle.toml changed while the command ran; refresh and preview the task again", name)
	}
	if len(task.Set) > 0 {
		if err := config.Save(path, cfg); err != nil {
			return err
		}
		if progress != nil {
			for _, change := range preview.Changes {
				progress("Applied " + change.Field + ": " + change.Before + " → " + change.After)
			}
		}
	}
	return nil
}

func applyTaskSetting(cfg *config.Config, key, value string) error {
	switch key {
	case "build.profile":
		return applyTaskBuildProfile(cfg, value)
	case "toolchain.c", "toolchain.cxx", "toolchain.mode", "toolchain.wsl_distribution":
		return applyTaskToolchainSetting(cfg, key, value)
	case "vcpkg.root", "vcpkg.triplet":
		return applyTaskVcpkgSetting(cfg, key, value)
	case "conan.root", "conan.profile":
		return applyTaskConanSetting(cfg, key, value)
	default:
		return fmt.Errorf("task cannot set %q", key)
	}
}

// applyTaskBuildProfile validates and stores a task's build profile.
func applyTaskBuildProfile(cfg *config.Config, value string) error {
	if value != "debug" && value != "release" {
		return fmt.Errorf("task build.profile must be debug or release")
	}
	cfg.Build.Profile = value
	return nil
}

// applyTaskToolchainSetting stores a task's toolchain setting, validating the
// compiler mode.
func applyTaskToolchainSetting(cfg *config.Config, key, value string) error {
	switch key {
	case "toolchain.c":
		cfg.Toolchain.C = value
	case "toolchain.cxx":
		cfg.Toolchain.CXX = value
	case "toolchain.mode":
		if value != "native" && value != "wsl" {
			return fmt.Errorf("task toolchain.mode must be native or wsl")
		}
		cfg.Toolchain.Mode = value
	case "toolchain.wsl_distribution":
		cfg.Toolchain.WSLDistribution = value
	}
	return nil
}

// applyTaskVcpkgSetting stores a task's vcpkg setting.
func applyTaskVcpkgSetting(cfg *config.Config, key, value string) error {
	switch key {
	case "vcpkg.root":
		cfg.Vcpkg.Root = value
	case "vcpkg.triplet":
		cfg.Vcpkg.Triplet = value
	}
	return nil
}

// applyTaskConanSetting stores a task's conan setting.
func applyTaskConanSetting(cfg *config.Config, key, value string) error {
	switch key {
	case "conan.root":
		cfg.Conan.Root = value
	case "conan.profile":
		cfg.Conan.Profile = value
	}
	return nil
}

func applyTaskSettingAt(cfg *config.Config, path, key, value string) error {
	if (key == "vcpkg.root" || key == "conan.root") && value != "" && !filepath.IsAbs(value) {
		root, err := filepath.Abs(filepath.Dir(path))
		if err != nil {
			return err
		}
		value = filepath.Join(root, value)
	}
	return applyTaskSetting(cfg, key, value)
}

func validateTaskResult(cfg config.Config) error {
	if cfg.Toolchain.Mode == "wsl" && (filepath.VolumeName(cfg.Toolchain.CXX) != "" || strings.Contains(cfg.Toolchain.CXX, `\`)) {
		return fmt.Errorf("task cannot select WSL mode with Windows C++ compiler %q", cfg.Toolchain.CXX)
	}
	return config.Validate(cfg)
}

type taskWriter struct {
	mu       sync.Mutex
	pending  bytes.Buffer
	progress func(string)
}

// Write buffers task output and forwards each complete line to the progress
// callback.
func (w *taskWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, part := range data {
		if part == '\n' {
			if w.progress != nil {
				w.progress(w.pending.String())
			}
			w.pending.Reset()
		} else {
			w.pending.WriteByte(part)
		}
	}
	return len(data), nil
}

// Flush forwards any buffered task output that was not terminated by a newline.
func (w *taskWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending.Len() > 0 && w.progress != nil {
		w.progress(w.pending.String())
	}
	w.pending.Reset()
}
