package main

import (
	"context"
	"core/server/commandenv"
	"core/shared/config"
	"core/shared/protocol"
	"core/shared/serverapi"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	serviceDisplayName                  = config.ServiceDisplayName
	serviceLaunchdLabel                 = config.ServiceLaunchdLabel
	serviceSystemdUnitName              = config.ServiceSystemdUnitName
	serviceWindowsServiceName           = config.ServiceWindowsServiceName
	serviceLogDirName                   = "logs"
	serviceStdoutLogName                = "server.log"
	serviceStderrLogName                = "server.err.log"
	serviceCoreReadinessAllowance       = 5 * time.Second
	serviceStartupReadinessTimeout      = commandenv.DefaultCaptureTimeout + serviceCoreReadinessAllowance
	serviceStartupReadinessPollInterval = 100 * time.Millisecond
)
const serviceNoRestartExitStatus uint32 = 2

type serviceTerminationObservation struct {
	TerminationConfirmed bool
	ExitStatus           *uint32
}
type managedChildSettlementTarget struct {
	terminate       func() serviceTerminationObservation
	release, retain func()
}
type managedChildSettlementDecision struct{ Replace, Complete bool }

func serviceTerminationConfirmed(o serviceTerminationObservation) bool { return o.TerminationConfirmed }
func serviceRestartDecision(s *uint32) bool                            { return s != nil && *s != serviceNoRestartExitStatus }
func settleManagedChild(target managedChildSettlementTarget, observation serviceTerminationObservation) managedChildSettlementDecision {
	if !serviceTerminationConfirmed(observation) {
		target.retain()
		return managedChildSettlementDecision{}
	}
	target.release()
	replace := serviceRestartDecision(observation.ExitStatus)
	return managedChildSettlementDecision{Replace: replace, Complete: !replace}
}
func routeManagedChildWake(currentSession, wantedSession uint32, settle func() managedChildSettlementDecision) managedChildSettlementDecision {
	if currentSession == wantedSession {
		return managedChildSettlementDecision{}
	}
	return settle()
}
func settleStaleLaunchedCandidate(target managedChildSettlementTarget) managedChildSettlementDecision {
	return settleManagedChild(target, target.terminate())
}
func serviceCompletionStatus() (bool, uint32) { return false, 0 }
func renderSystemdUnitText(description, execStart, stdoutLogPath, stderrLogPath string) string {
	lines := []string{
		"[Unit]",
		"Description=" + description,
		"After=network-online.target",
		"",
		"[Service]",
		"Type=simple",
		"ExecStart=" + execStart,
		"Restart=always",
		fmt.Sprintf("RestartPreventExitStatus=%d", serviceNoRestartExitStatus),
		"RestartSec=2",
		"StandardOutput=append:" + stdoutLogPath,
		"StandardError=append:" + stderrLogPath,
		"",
		"[Install]",
		"WantedBy=default.target",
		"",
	}
	return strings.Join(lines, "\n")
}

type serviceSpec struct {
	Config        config.App
	Executable    string
	Arguments     []string
	LogDir        string
	StdoutLogPath string
	StderrLogPath string
	Endpoint      string
}

type serviceStatus struct {
	Backend      string   `json:"backend"`
	Installed    bool     `json:"installed"`
	Loaded       bool     `json:"loaded"`
	Running      bool     `json:"running"`
	PID          int      `json:"pid,omitempty"`
	Command      []string `json:"command,omitempty"`
	Endpoint     string   `json:"endpoint"`
	Logs         []string `json:"logs"`
	InstallPath  string   `json:"install_path,omitempty"`
	Detail       string   `json:"detail,omitempty"`
	Hints        []string `json:"hints,omitempty"`
	HealthStatus string   `json:"health_status,omitempty"`
	HealthPID    int      `json:"health_pid,omitempty"`
}

type serviceReadinessObservation struct {
	ready  bool
	detail string
	cause  error
}

func waitForServiceStartupReadiness(
	ctx context.Context,
	observe func(context.Context) serviceReadinessObservation,
) (serviceReadinessObservation, error) {
	if ctx == nil {
		return serviceReadinessObservation{}, errors.New("service startup context is required")
	}
	readinessCtx, cancel := context.WithTimeout(ctx, serviceStartupReadinessTimeout)
	defer cancel()
	var last serviceReadinessObservation
	for {
		if err := readinessCtx.Err(); err != nil {
			return last, err
		}
		observation := observe(readinessCtx)
		if observation.ready {
			return observation, nil
		}
		if err := readinessCtx.Err(); err != nil {
			// Keep the previous completed probe if cancellation interrupted this one.
			return last, err
		}
		last = observation
		timer := time.NewTimer(serviceStartupReadinessPollInterval)
		select {
		case <-readinessCtx.Done():
			timer.Stop()
			return last, readinessCtx.Err()
		case <-timer.C:
		}
	}
}

type systemdRuntimeState struct {
	LoadState   string
	ActiveState string
	MainPID     int
}

func parseSystemdServiceRuntime(output string) (systemdRuntimeState, error) {
	var (
		state      systemdRuntimeState
		loadSet    bool
		activeSet  bool
		mainPIDSet bool
	)
	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			return systemdRuntimeState{}, errors.New("systemd returned an invalid service property")
		}
		switch key {
		case "LoadState":
			if loadSet || value == "" {
				return systemdRuntimeState{}, errors.New("systemd returned an invalid LoadState")
			}
			state.LoadState = value
			loadSet = true
		case "ActiveState":
			if activeSet || value == "" {
				return systemdRuntimeState{}, errors.New("systemd returned an invalid ActiveState")
			}
			state.ActiveState = value
			activeSet = true
		case "MainPID":
			if mainPIDSet {
				return systemdRuntimeState{}, errors.New("systemd returned duplicate MainPID properties")
			}
			pid, err := strconv.Atoi(value)
			if err != nil || pid < 0 {
				return systemdRuntimeState{}, errors.New("systemd returned an invalid MainPID")
			}
			state.MainPID = pid
			mainPIDSet = true
		}
	}
	if !loadSet || !activeSet || !mainPIDSet {
		return systemdRuntimeState{}, errors.New("systemd returned incomplete service properties")
	}
	return state, nil
}

type serviceBackend interface {
	Name() string
	Install(ctx context.Context, spec serviceSpec, force bool, start bool) error
	Uninstall(ctx context.Context, spec serviceSpec, stop bool) error
	Start(ctx context.Context, spec serviceSpec) error
	Stop(ctx context.Context, spec serviceSpec) error
	Restart(ctx context.Context, spec serviceSpec) error
	Status(ctx context.Context, spec serviceSpec) (serviceStatus, error)
}

type serviceCommandResult struct {
	Stdout string
	Stderr string
	Code   int
}

type serviceCommandError struct {
	Name   string
	Args   []string
	Result serviceCommandResult
}

func (e serviceCommandError) Error() string {
	detail := strings.TrimSpace(strings.Join([]string{e.Result.Stdout, e.Result.Stderr}, "\n"))
	if detail == "" {
		detail = fmt.Sprintf("exit code %d", e.Result.Code)
	}
	return fmt.Sprintf("%s %s failed: %s", e.Name, strings.Join(e.Args, " "), detail)
}

func runServiceCommand(ctx context.Context, name string, args ...string) (serviceCommandResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	configureNoWindow(cmd)
	stdout, err := cmd.Output()
	result := serviceCommandResult{Stdout: string(stdout)}
	if err == nil {
		return result, nil
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		result.Stderr = string(exitErr.Stderr)
		result.Code = exitErr.ExitCode()
		return result, serviceCommandError{Name: name, Args: args, Result: result}
	}
	result.Stderr = err.Error()
	result.Code = 1
	return result, serviceCommandError{Name: name, Args: args, Result: result}
}

var serviceHTTPClient = &http.Client{Timeout: 500 * time.Millisecond}

func defaultLoadServiceSpec() (serviceSpec, error) {
	cfg, err := config.LoadGlobal(config.LoadOptions{})
	if err != nil {
		return serviceSpec{}, err
	}
	executable, err := defaultServiceExecutablePath()
	if err != nil {
		return serviceSpec{}, err
	}
	logDir := filepath.Join(cfg.PersistenceRoot, serviceLogDirName)
	return serviceSpec{
		Config:        cfg,
		Executable:    executable,
		Arguments:     serviceHostArguments(cfg.PersistenceRoot),
		LogDir:        logDir,
		StdoutLogPath: filepath.Join(logDir, serviceStdoutLogName),
		StderrLogPath: filepath.Join(logDir, serviceStderrLogName),
		Endpoint:      config.ServerHTTPBaseURL(cfg),
	}, nil
}

func serviceServeArguments(persistenceRoot string) []string {
	args := []string{"serve"}
	if trimmed := strings.TrimSpace(persistenceRoot); trimmed != "" {
		args = append(args, "--persistence-root", trimmed)
	}
	return args
}

func defaultServiceExecutablePath() (string, error) {
	raw := strings.TrimSpace(os.Args[0])
	if raw == "" {
		return "", errors.New("resolve executable path: argv[0] is empty")
	}
	if strings.ContainsAny(raw, `/\`) {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return "", fmt.Errorf("resolve executable path: %w", err)
		}
		return abs, nil
	}
	path, err := exec.LookPath(raw)
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	return path, nil
}

func ensureServiceLogDir(spec serviceSpec) error {
	if err := os.MkdirAll(spec.LogDir, 0o755); err != nil {
		return fmt.Errorf("create service log dir: %w", err)
	}
	return nil
}

func serviceStartupFailure(spec serviceSpec, cause error) error {
	return fmt.Errorf("%w; check the service stderr log at %s for the startup cause", cause, spec.StderrLogPath)
}

func serviceCommand(spec serviceSpec) []string {
	cmd := make([]string, 0, 1+len(spec.Arguments))
	cmd = append(cmd, spec.Executable)
	cmd = append(cmd, spec.Arguments...)
	return cmd
}

func commandString(args []string) string {
	return serverapi.ShellCommand(args...)
}

func commandArgsEqual(left []string, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func shellCommand(tokens ...string) string {
	return commandString(tokens)
}

func applyHealthProbe(ctx context.Context, status serviceStatus, spec serviceSpec) serviceStatus {
	healthStatus, pid := probeServiceHealth(ctx, spec)
	if strings.TrimSpace(healthStatus) == "" {
		return status
	}
	status.HealthStatus = healthStatus
	if pid > 0 {
		status.HealthPID = pid
	}
	return status
}

func probeServiceHealth(ctx context.Context, spec serviceSpec) (string, int) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.Endpoint+protocol.HealthPath, nil)
	if err != nil {
		return "", 0
	}
	resp, err := serviceHTTPClient.Do(req)
	if err != nil {
		return "", 0
	}
	defer func() { _ = resp.Body.Close() }()
	type healthResponse struct {
		Status string `json:"status"`
		PID    int    `json:"pid"`
	}
	var health healthResponse
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		return "", 0
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0
	}
	return strings.TrimSpace(health.Status), health.PID
}

func parsePositiveInt(value string) int {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed <= 0 {
		return 0
	}
	return parsed
}
