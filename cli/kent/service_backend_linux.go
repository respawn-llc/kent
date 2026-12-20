//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	brand "core/shared/config"
	"core/shared/protocol"
)

type systemdServiceBackend struct{}

const serviceRollbackTimeout = 5 * time.Second
const systemdManagerQueryTimeout = 2 * time.Second
const systemdManagerExecutable = "/usr/bin/systemctl"

func currentServiceBackend() serviceBackend {
	return systemdServiceBackend{}
}

func (systemdServiceBackend) Name() string {
	return "systemd"
}

func (systemdServiceBackend) Install(ctx context.Context, spec serviceSpec, force bool, start bool) (resultErr error) {
	if start {
		defer func() {
			if resultErr != nil {
				resultErr = serviceStartupFailure(spec, resultErr)
			}
		}()
	}
	if err := ensureServiceLogDir(spec); err != nil {
		return err
	}
	path, err := systemdUnitPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create systemd user dir: %w", err)
	}
	if !force {
		if existing, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(existing)) != strings.TrimSpace(renderSystemdUnit(spec)) {
			return fmt.Errorf(brand.ServiceDisplayName+" is already installed at %s; use --force to rewrite it", path)
		}
	}
	previousUnit, previousErr := os.ReadFile(path)
	previousExists := previousErr == nil
	if err := os.WriteFile(path, []byte(renderSystemdUnit(spec)), 0o644); err != nil {
		return fmt.Errorf("write systemd unit: %w", err)
	}
	installed := false
	defer func() {
		if installed {
			return
		}
		var rollbackErr error
		if previousExists {
			if err := os.WriteFile(path, previousUnit, 0o644); err != nil {
				rollbackErr = errors.Join(rollbackErr, fmt.Errorf("restore previous systemd unit: %w", err))
			}
		} else {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				rollbackErr = errors.Join(rollbackErr, fmt.Errorf("remove rejected systemd unit: %w", err))
			}
		}
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serviceRollbackTimeout)
		defer cancel()
		if _, err := runServiceCommand(rollbackCtx, "systemctl", "--user", "daemon-reload"); err != nil {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("reload systemd after restoring the unit: %w", err))
		}
		resultErr = errors.Join(resultErr, rollbackErr)
	}()
	if _, err := runServiceCommand(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if _, err := runServiceCommand(ctx, "systemctl", "--user", "enable", serviceSystemdUnitName); err != nil {
		return err
	}
	if start {
		if _, err := runServiceCommand(ctx, "systemctl", "--user", "restart", serviceSystemdUnitName); err != nil {
			return err
		}
		if err := waitForSystemdServiceStartup(ctx, spec); err != nil {
			return err
		}
	}
	installed = true
	return nil
}

func waitForSystemdServiceStartup(ctx context.Context, spec serviceSpec) error {
	if ctx == nil {
		return errors.New("service startup context is required")
	}
	var lastErr error
	for {
		runtime, runtimeErr := loadSystemdRuntime(ctx)
		if runtimeErr == nil {
			healthStatus, healthPID := probeServiceHealth(ctx, spec)
			if runtime.LoadState == "loaded" && runtime.ActiveState == "active" && runtime.MainPID > 0 &&
				healthStatus == protocol.HealthStatusOK && healthPID == runtime.MainPID {
				return nil
			}
			lastErr = fmt.Errorf(
				"systemd loaded=%t running=%t main_pid=%d health=%s health_pid=%d",
				runtime.LoadState == "loaded",
				runtime.ActiveState == "active",
				runtime.MainPID,
				healthStatus,
				healthPID,
			)
		} else {
			lastErr = runtimeErr
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("systemd service did not become healthy before the service action deadline: %w", errors.Join(err, lastErr))
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (systemdServiceBackend) Uninstall(ctx context.Context, spec serviceSpec, stop bool) error {
	if stop {
		_ = systemdServiceBackend{}.Stop(ctx, spec)
	}
	_, _ = runServiceCommand(ctx, "systemctl", "--user", "disable", serviceSystemdUnitName)
	path, err := systemdUnitPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove systemd unit: %w", err)
	}
	_, _ = runServiceCommand(ctx, "systemctl", "--user", "daemon-reload")
	return nil
}

func (systemdServiceBackend) Start(ctx context.Context, spec serviceSpec) error {
	if err := requireSystemdUnitInstalled(); err != nil {
		return err
	}
	_, err := runServiceCommand(ctx, "systemctl", "--user", "start", serviceSystemdUnitName)
	return err
}

func (systemdServiceBackend) Stop(ctx context.Context, spec serviceSpec) error {
	loadState, err := systemdLoadState(ctx)
	if err != nil || loadState != "loaded" {
		return nil
	}
	_, err = runServiceCommand(ctx, "systemctl", "--user", "stop", serviceSystemdUnitName)
	return err
}

func (systemdServiceBackend) Restart(ctx context.Context, spec serviceSpec) error {
	if err := requireSystemdUnitInstalled(); err != nil {
		return err
	}
	_, err := runServiceCommand(ctx, "systemctl", "--user", "restart", serviceSystemdUnitName)
	return err
}

func (systemdServiceBackend) Status(ctx context.Context, spec serviceSpec) (serviceStatus, error) {
	path, err := systemdUnitPath()
	if err != nil {
		return serviceStatus{}, err
	}
	installed := false
	if _, err := os.Stat(path); err == nil {
		installed = true
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return serviceStatus{}, fmt.Errorf("stat systemd unit: %w", err)
	}
	runtime, _ := loadSystemdRuntime(ctx)
	return serviceStatus{
		Backend:     "systemd",
		Installed:   installed,
		Loaded:      runtime.LoadState == "loaded",
		Running:     runtime.ActiveState == "active",
		PID:         runtime.MainPID,
		Command:     readSystemdRegisteredCommand(path),
		Endpoint:    spec.Endpoint,
		Logs:        []string{spec.StdoutLogPath, spec.StderrLogPath},
		InstallPath: path,
		Hints: []string{
			"On headless Linux, run `loginctl enable-linger $USER` if the service should survive logout.",
		},
	}, nil
}

func requireSystemdUnitInstalled() error {
	path, err := systemdUnitPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New(brand.ServiceDisplayName + " is not installed; run `" + brand.Command + " service install`")
		}
		return fmt.Errorf("stat systemd unit: %w", err)
	}
	return nil
}

func systemdLoadState(ctx context.Context) (string, error) {
	runtime, err := loadSystemdRuntime(ctx)
	if err != nil {
		return "", err
	}
	return runtime.LoadState, nil
}

func loadSystemdRuntime(ctx context.Context) (systemdRuntimeState, error) {
	if ctx == nil {
		return systemdRuntimeState{}, errors.New("systemd query context is required")
	}
	queryCtx, cancel := context.WithTimeout(ctx, systemdManagerQueryTimeout)
	defer cancel()
	result, err := runServiceCommand(
		queryCtx,
		systemdManagerExecutable,
		"--user",
		"show",
		serviceSystemdUnitName,
		"--property=LoadState",
		"--property=ActiveState",
		"--property=MainPID",
	)
	if err != nil {
		return systemdRuntimeState{}, err
	}
	return parseSystemdServiceRuntime(result.Stdout)
}

func readSystemdRegisteredCommand(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if value, ok := strings.CutPrefix(line, "ExecStart="); ok {
			return parseSystemdCommand(value)
		}
	}
	return nil
}

func parseSystemdCommand(value string) []string {
	args := []string{}
	var builder strings.Builder
	inQuote := false
	escaped := false
	percentPending := false
	flush := func() {
		if builder.Len() == 0 {
			return
		}
		args = append(args, builder.String())
		builder.Reset()
	}
	for _, r := range value {
		if escaped {
			switch r {
			case 'n':
				builder.WriteByte('\n')
			default:
				builder.WriteRune(r)
			}
			escaped = false
			continue
		}
		if percentPending {
			// systemd writes a literal percent as `%%`; collapse the pair. A lone
			// `%` (a specifier in units we did not author) is preserved verbatim.
			percentPending = false
			if r == '%' {
				builder.WriteByte('%')
				continue
			}
			builder.WriteByte('%')
		}
		switch r {
		case '%':
			percentPending = true
		case '\\':
			escaped = true
		case '"':
			inQuote = !inQuote
		case ' ', '\t':
			if inQuote {
				builder.WriteRune(r)
			} else {
				flush()
			}
		default:
			builder.WriteRune(r)
		}
	}
	if escaped {
		builder.WriteByte('\\')
	}
	if percentPending {
		builder.WriteByte('%')
	}
	flush()
	return args
}

func systemdUnitPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, ".config", "systemd", "user", serviceSystemdUnitName), nil
}

func renderSystemdUnit(spec serviceSpec) string {
	return renderSystemdUnitText(
		brand.Product+" server background service",
		systemdCommand(serviceCommand(spec)),
		systemdEscapeSpecifiers(spec.StdoutLogPath),
		systemdEscapeSpecifiers(spec.StderrLogPath),
	)
}

func systemdCommand(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, systemdQuote(arg))
	}
	return strings.Join(quoted, " ")
}

// systemdEscapeSpecifiers doubles `%` so systemd writes it as a literal rather
// than expanding it as a unit specifier (systemd.unit(5)/systemd.service(5)).
// This applies to every operator-controlled value rendered into a setting that
// systemd specifier-expands (ExecStart arguments and the StandardOutput/Error
// paths), independent of shell-style quoting.
func systemdEscapeSpecifiers(value string) string {
	return strings.ReplaceAll(value, "%", "%%")
}

func systemdQuote(value string) string {
	if value == "" {
		return `""`
	}
	value = systemdEscapeSpecifiers(value)
	if !strings.ContainsAny(value, " \t\n\"\\$`") {
		return value
	}
	var builder strings.Builder
	builder.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"', '\\', '$', '`':
			builder.WriteByte('\\')
			builder.WriteRune(r)
		case '\n':
			builder.WriteString(`\n`)
		default:
			builder.WriteRune(r)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}
