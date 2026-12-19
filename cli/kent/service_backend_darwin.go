//go:build darwin

package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	brand "core/shared/config"
	"howett.net/plist"
)

const (
	launchctlExecutable     = "/bin/launchctl"
	loginShellBootstrapPath = "/usr/bin:/bin:/usr/sbin:/sbin"
	loginShellPathFileEnv   = "KENT_SERVICE_PATH_CAPTURE_FILE"
	loginShellPathCommand   = `/usr/bin/printenv PATH > "$KENT_SERVICE_PATH_CAPTURE_FILE"`
)

// Sentinel launchd reload/restart errors. Dynamic diagnostic detail (pids,
// endpoints, launchd state) is attached via %w so callers can match the
// failure mode with errors.Is without comparing rendered message text.
var (
	errLaunchdServerNotHealthy       = errors.New("restarted launchd job, but " + brand.Product + " server did not become healthy before timeout")
	errLaunchdServerProcessNotExited = errors.New("running " + brand.Product + " server process did not exit before service restart")
	errLaunchdOldServerNotExited     = errors.New("stopped launchd job, but the old " + brand.Product + " server did not exit before restart")
)

type launchdServiceBackend struct{}

type launchdRegistration map[string]any

var launchdServiceShutdownTimeout = 5 * time.Second
var launchdServiceShutdownPollInterval = 100 * time.Millisecond
var signalLaunchdServiceProcess = func(pid int) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find running "+brand.Product+" server process %d: %w", pid, err)
	}
	if err := process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("stop running "+brand.Product+" server process %d before service restart: %w", pid, err)
	}
	return nil
}
var killLaunchdServiceProcess = func(pid int) error {
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return fmt.Errorf("force stop running "+brand.Product+" server process %d before service restart: %w", pid, err)
	}
	return nil
}
var launchdServiceProcessAlive = func(pid int) (bool, error) {
	if err := syscall.Kill(pid, 0); err != nil {
		if err == syscall.ESRCH {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func currentServiceBackend() serviceBackend {
	return launchdServiceBackend{}
}

func (launchdServiceBackend) Name() string {
	return "launchd"
}

func (launchdServiceBackend) Install(ctx context.Context, spec serviceSpec, force bool, start bool) error {
	registration, err := prepareLaunchdRegistration(ctx, spec)
	if err != nil {
		return err
	}
	path, err := writeLaunchdServicePlist(spec, registration, force)
	if err != nil {
		return err
	}
	if start {
		if err := reloadLaunchdService(ctx, spec, path); err != nil {
			return err
		}
	}
	return nil
}

func prepareLaunchdRegistration(ctx context.Context, spec serviceSpec) (*launchdRegistration, error) {
	rawPath, captureErr := captureLoginShellPath(ctx)
	return launchdRegistrationFromCapturedPATH(spec, rawPath, captureErr)
}

func launchdRegistrationFromCapturedPATH(
	spec serviceSpec,
	rawPath string,
	captureErr error,
) (*launchdRegistration, error) {
	if captureErr != nil {
		return nil, fmt.Errorf("capture PATH from the macOS account's login shell; correct the login-shell configuration and retry: %w", captureErr)
	}
	path, err := absoluteLoginShellPath(rawPath)
	if err != nil {
		return nil, fmt.Errorf("capture PATH from the macOS account's login shell; correct the login-shell configuration and retry: %w", err)
	}
	arguments := serviceCommand(spec)
	programArguments := make([]any, len(arguments))
	for index, argument := range arguments {
		programArguments[index] = argument
	}
	return &launchdRegistration{
		"Label":             serviceLaunchdLabel,
		"ProgramArguments":  programArguments,
		"RunAtLoad":         true,
		"KeepAlive":         true,
		"StandardOutPath":   spec.StdoutLogPath,
		"StandardErrorPath": spec.StderrLogPath,
		"EnvironmentVariables": map[string]any{
			"PATH": path,
		},
	}, nil
}

func absoluteLoginShellPath(rawPath string) (string, error) {
	entries := strings.Split(rawPath, string(os.PathListSeparator))
	absolute := make([]string, 0, len(entries))
	for _, entry := range entries {
		if filepath.IsAbs(entry) {
			absolute = append(absolute, entry)
		}
	}
	if len(absolute) == 0 {
		return "", errors.New("login shell PATH contains no absolute directories")
	}
	return strings.Join(absolute, string(os.PathListSeparator)), nil
}

func captureLoginShellPath(ctx context.Context) (string, error) {
	account, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("look up current macOS account: %w", err)
	}
	shell, err := accountLoginShell(ctx, account.Username)
	if err != nil {
		return "", err
	}
	return runLoginShellForPath(ctx, account, shell)
}

func accountLoginShell(ctx context.Context, username string) (string, error) {
	command := exec.CommandContext(ctx, "/usr/bin/dscl", "-plist", "/Search", "-read", "/Users/"+username, "UserShell")
	command.Env = []string{"PATH=" + loginShellBootstrapPath}
	command.Stderr = io.Discard
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("read the configured account login shell from Directory Services: %w", err)
	}
	var result struct {
		Shell []string `plist:"dsAttrTypeStandard:UserShell"`
	}
	if _, err := plist.Unmarshal(output, &result); err != nil {
		return "", fmt.Errorf("decode the configured account login shell: %w", err)
	}
	if len(result.Shell) != 1 || !filepath.IsAbs(result.Shell[0]) {
		return "", errors.New("Directory Services did not return one absolute account login shell")
	}
	return result.Shell[0], nil
}

func runLoginShellForPath(ctx context.Context, account *user.User, shell string) (path string, resultErr error) {
	captureDir, err := os.MkdirTemp("", "kent-service-path-*")
	if err != nil {
		return "", fmt.Errorf("create login-shell PATH capture directory: %w", err)
	}
	capturePath := filepath.Join(captureDir, "path")
	defer func() {
		if err := os.RemoveAll(captureDir); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("remove login-shell PATH capture directory: %w", err))
			path = ""
		}
	}()

	shellName := filepath.Base(shell)
	commandArguments := []string{"-l", "-c", loginShellPathCommand}
	commandName := "-" + shellName
	switch shellName {
	case "csh", "tcsh":
		commandArguments = []string{"-c", loginShellPathCommand}
	case "fish":
		commandArguments = []string{"--login", "-c", loginShellPathCommand}
		commandName = shellName
	}
	command := exec.CommandContext(ctx, shell, commandArguments...)
	command.Args[0] = commandName
	command.Env = []string{
		"HOME=" + account.HomeDir,
		"USER=" + account.Username,
		"LOGNAME=" + account.Username,
		"SHELL=" + shell,
		"PATH=" + loginShellBootstrapPath,
		loginShellPathFileEnv + "=" + capturePath,
	}
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("capture login-shell PATH before the command deadline: %w", ctx.Err())
		}
		return "", fmt.Errorf("run the configured account login shell: %w", err)
	}
	pathContents, err := os.ReadFile(capturePath)
	if err != nil {
		return "", fmt.Errorf("read login-shell PATH capture file: %w", err)
	}
	return strings.TrimSuffix(string(pathContents), "\n"), nil
}

func writeLaunchdServicePlist(spec serviceSpec, registration *launchdRegistration, force bool) (string, error) {
	rendered, err := renderLaunchdPlist(*registration)
	if err != nil {
		return "", fmt.Errorf("encode launchd plist: %w", err)
	}
	if err := ensureServiceLogDir(spec); err != nil {
		return "", err
	}
	path, err := launchdPlistPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create LaunchAgents dir: %w", err)
	}
	if !force {
		existing, err := readLaunchdRegistrationDocument(path)
		switch {
		case err == nil:
			if !sameLaunchdRegistrationExceptPATH(existing, *registration) {
				return "", fmt.Errorf(brand.ServiceDisplayName+" is already installed at %s; use --force to rewrite it", path)
			}
		case errors.Is(err, os.ErrNotExist):
		default:
			return "", fmt.Errorf("read launchd plist: %w", err)
		}
	}
	if err := os.WriteFile(path, rendered, 0o644); err != nil {
		return "", fmt.Errorf("write launchd plist: %w", err)
	}
	return path, nil
}

func (launchdServiceBackend) Uninstall(ctx context.Context, spec serviceSpec, stop bool) error {
	if stop {
		_ = launchdServiceBackend{}.Stop(ctx, spec)
	}
	path, err := launchdPlistPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove launchd plist: %w", err)
	}
	return nil
}

func (launchdServiceBackend) Start(ctx context.Context, spec serviceSpec) error {
	path, err := launchdPlistPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New(brand.ServiceDisplayName + " is not installed; run `" + brand.Command + " service install`")
		}
		return fmt.Errorf("stat launchd plist: %w", err)
	}
	if loaded, _ := launchdLoaded(ctx); !loaded {
		return bootstrapLaunchdService(ctx, spec, path)
	}
	_, err = runServiceCommand(ctx, launchctlExecutable, "kickstart", "-k", fmt.Sprintf("gui/%d", os.Getuid())+"/"+serviceLaunchdLabel)
	return err
}

func (launchdServiceBackend) Stop(ctx context.Context, spec serviceSpec) error {
	if loaded, _ := launchdLoaded(ctx); !loaded {
		return nil
	}
	_, err := runServiceCommand(ctx, launchctlExecutable, "bootout", fmt.Sprintf("gui/%d", os.Getuid())+"/"+serviceLaunchdLabel)
	return err
}

func (launchdServiceBackend) Restart(ctx context.Context, spec serviceSpec) error {
	path, err := launchdPlistPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New(brand.ServiceDisplayName + " is not installed; run `" + brand.Command + " service install`")
		}
		return fmt.Errorf("stat launchd plist: %w", err)
	}
	return launchdServiceBackend{}.Install(ctx, spec, true, true)
}

func (launchdServiceBackend) Status(ctx context.Context, spec serviceSpec) (serviceStatus, error) {
	path, err := launchdPlistPath()
	if err != nil {
		return serviceStatus{}, err
	}
	installed := false
	if _, err := os.Stat(path); err == nil {
		installed = true
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return serviceStatus{}, fmt.Errorf("stat launchd plist: %w", err)
	}
	loaded, output := launchdLoaded(ctx)
	pid := launchdPID(output)
	command := readLaunchdRegisteredCommand(path)
	if loadedCommand := parseLaunchdPrintProgramArguments(output); len(loadedCommand) > 0 {
		command = loadedCommand
	}
	return serviceStatus{
		Backend:     "launchd",
		Installed:   installed,
		Loaded:      loaded,
		Running:     pid > 0 || launchdState(output) == "running",
		PID:         pid,
		Command:     command,
		Endpoint:    spec.Endpoint,
		Logs:        []string{spec.StdoutLogPath, spec.StderrLogPath},
		InstallPath: path,
	}, nil
}

func reloadLaunchdService(ctx context.Context, spec serviceSpec, path string) error {
	if loaded, _ := launchdLoaded(ctx); loaded {
		if _, err := runServiceCommand(ctx, launchctlExecutable, "bootout", fmt.Sprintf("gui/%d", os.Getuid())+"/"+serviceLaunchdLabel); err != nil {
			return err
		}
		if err := waitForLaunchdServiceShutdown(ctx, spec); err != nil {
			stopped, stopErr := stopHealthyServerBeforeLaunchdBootstrap(ctx, spec)
			if stopErr != nil {
				return errors.Join(err, stopErr)
			}
			if !stopped {
				return err
			}
		}
	} else {
		if _, err := stopHealthyServerBeforeLaunchdBootstrap(ctx, spec); err != nil {
			return err
		}
	}
	if err := bootstrapLaunchdService(ctx, spec, path); err != nil {
		return err
	}
	return waitForLaunchdServiceStartup(ctx, spec)
}

func stopHealthyServerBeforeLaunchdBootstrap(ctx context.Context, spec serviceSpec) (bool, error) {
	healthStatus, healthPID := probeServiceHealth(ctx, spec)
	if healthStatus != "ok" {
		return false, nil
	}
	if healthPID <= 0 {
		return false, fmt.Errorf(brand.Product+" server is already running on %s, but its process id is unknown. Stop it before restarting the service", spec.Endpoint)
	}
	if err := signalLaunchdServiceProcess(healthPID); err != nil {
		return false, err
	}
	if err := waitForLaunchdServiceProcessExit(ctx, healthPID); err != nil {
		if err := killLaunchdServiceProcess(healthPID); err != nil {
			return false, err
		}
		if err := waitForLaunchdServiceProcessExit(ctx, healthPID); err != nil {
			return false, err
		}
	}
	return true, waitForLaunchdServiceShutdown(ctx, spec)
}

func waitForLaunchdServiceProcessExit(ctx context.Context, pid int) error {
	timeout := launchdServiceShutdownTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	interval := launchdServiceShutdownPollInterval
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		alive, err := launchdServiceProcessAlive(pid)
		if err != nil {
			return fmt.Errorf("check running "+brand.Product+" server process %d before service restart: %w", pid, err)
		}
		if !alive {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w (pid %d)", errLaunchdServerProcessNotExited, pid)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func waitForLaunchdServiceStartup(ctx context.Context, spec serviceSpec) error {
	timeout := launchdServiceShutdownTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	interval := launchdServiceShutdownPollInterval
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	lastDetail := ""
	for {
		loaded, output := launchdLoaded(ctx)
		launchdPID := launchdPID(output)
		loadedCommand := parseLaunchdPrintProgramArguments(output)
		healthStatus, healthPID := probeServiceHealth(ctx, spec)
		healthOwnedByLaunchd := healthStatus == "ok" && launchdPID > 0 && healthPID == launchdPID
		commandVerified := commandArgsEqual(loadedCommand, serviceCommand(spec))
		if loaded && launchdPID > 0 && healthOwnedByLaunchd && commandVerified {
			return nil
		}
		commandDetail := commandString(loadedCommand)
		if len(loadedCommand) == 0 {
			commandDetail = "<missing>"
		}
		lastDetail = fmt.Sprintf(
			"launchd loaded=%t pid=%d state=%s command=%s expected_command=%s health=%s health_pid=%d",
			loaded,
			launchdPID,
			launchdState(output),
			commandDetail,
			commandString(serviceCommand(spec)),
			healthStatus,
			healthPID,
		)
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %s", errLaunchdServerNotHealthy, lastDetail)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func waitForLaunchdServiceShutdown(ctx context.Context, spec serviceSpec) error {
	timeout := launchdServiceShutdownTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	interval := launchdServiceShutdownPollInterval
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		healthStatus, healthPID := probeServiceHealth(ctx, spec)
		loaded, _ := launchdLoaded(ctx)
		// launchctl bootout is asynchronous: the HTTP listener closes (health
		// goes down) milliseconds before launchd finishes evicting the job from
		// the domain. Bootstrapping inside that window fails with the generic
		// launchctl "Bootstrap error 5: Input/output error". Treat shutdown as
		// complete only once both the server has stopped responding AND launchd
		// no longer reports the label loaded, so the follow-up bootstrap can
		// never race the teardown.
		if healthStatus != "ok" && !loaded {
			return nil
		}
		if time.Now().After(deadline) {
			detail := launchdShutdownBlockDetail(spec, healthStatus, healthPID, loaded)
			return fmt.Errorf("%w: %s. Not bootstrapping a second server because it would fail with launchctl Bootstrap error 5. Re-running with sudo will not fix this; stop the stale "+brand.Command+" process or wait for it to exit, then run `"+brand.Command+" service restart` again", errLaunchdOldServerNotExited, detail)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func launchdShutdownBlockDetail(spec serviceSpec, healthStatus string, healthPID int, loaded bool) string {
	parts := []string{}
	if healthStatus == "ok" {
		detail := brand.Product + " server still responds on " + spec.Endpoint
		if healthPID > 0 {
			detail = fmt.Sprintf("%s (pid %d)", detail, healthPID)
		}
		parts = append(parts, detail)
	}
	if loaded {
		parts = append(parts, "launchd still reports the service as loaded")
	}
	return strings.Join(parts, "; ")
}

func bootstrapLaunchdService(ctx context.Context, spec serviceSpec, path string) error {
	if _, err := runServiceCommand(ctx, launchctlExecutable, "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), path); err != nil {
		if !isTransientLaunchdBootstrapError(err) {
			return err
		}
		return replaceStaleLaunchdService(ctx, spec, path, err)
	}
	return nil
}

func isTransientLaunchdBootstrapError(err error) bool {
	var commandErr serviceCommandError
	if !errors.As(err, &commandErr) {
		return false
	}
	return commandErr.Name == launchctlExecutable && commandErr.Result.Code == 5
}

// isLaunchdServiceAbsentError reports whether a launchctl command failed because
// the service is already gone from the domain ("Boot-out failed: 3: No such
// process"). When the teardown wait already evicted the label, a recovery
// bootout legitimately returns this and must not abort the bootstrap retry.
func isLaunchdServiceAbsentError(err error) bool {
	var commandErr serviceCommandError
	if !errors.As(err, &commandErr) {
		return false
	}
	return commandErr.Name == launchctlExecutable && commandErr.Result.Code == 3
}

func replaceStaleLaunchdService(ctx context.Context, spec serviceSpec, path string, cause error) error {
	target := fmt.Sprintf("gui/%d", os.Getuid()) + "/" + serviceLaunchdLabel
	if _, err := runServiceCommand(ctx, launchctlExecutable, "bootout", target); err != nil && !isLaunchdServiceAbsentError(err) {
		return errors.Join(cause, err)
	}
	if err := waitForLaunchdServiceShutdown(ctx, spec); err != nil {
		return errors.Join(cause, err)
	}
	if _, err := runServiceCommand(ctx, launchctlExecutable, "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), path); err != nil {
		return errors.Join(cause, err)
	}
	return nil
}

func readLaunchdRegisteredCommand(path string) []string {
	registration, err := readLaunchdRegistrationDocument(path)
	if err != nil {
		return nil
	}
	return launchdCommandArguments(registration)
}

func launchdCommandArguments(registration launchdRegistration) []string {
	rawArguments, ok := registration["ProgramArguments"].([]any)
	if !ok {
		return nil
	}
	arguments := make([]string, 0, len(rawArguments))
	for _, rawArgument := range rawArguments {
		argument, ok := rawArgument.(string)
		if !ok {
			return nil
		}
		arguments = append(arguments, argument)
	}
	return arguments
}

func readLaunchdRegistrationDocument(path string) (launchdRegistration, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return decodeLaunchdRegistrationDocument(data)
}

func decodeLaunchdRegistrationDocument(data []byte) (launchdRegistration, error) {
	var registration launchdRegistration
	format, err := plist.Unmarshal(data, &registration)
	if err != nil {
		return nil, fmt.Errorf("decode launchd plist: %w", err)
	}
	if format == plist.XMLFormat {
		if err := validateLaunchdXMLDocument(data); err != nil {
			return nil, fmt.Errorf("validate launchd plist: %w", err)
		}
	}
	return registration, nil
}

// The plist codec returns after its first value, so validate the XML envelope
// contains exactly one complete value before comparing the registration.
func validateLaunchdXMLDocument(data []byte) error {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = true
	type element struct {
		name                    string
		awaitingDictionaryValue bool
	}
	stack := make([]element, 0)
	rootSeen := false
	rootClosed := false
	valueSeen := false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch typed := token.(type) {
		case xml.StartElement:
			depth := len(stack)
			switch depth {
			case 0:
				if rootSeen || rootClosed || typed.Name.Local != "plist" {
					return errors.New("property-list XML must have one plist root")
				}
				rootSeen = true
			case 1:
				if valueSeen || stack[0].name != "plist" {
					return errors.New("property-list XML must contain one value")
				}
				valueSeen = true
			}
			if depth > 0 {
				parent := &stack[depth-1]
				switch parent.name {
				case "dict":
					if parent.awaitingDictionaryValue {
						if typed.Name.Local == "key" {
							return errors.New("property-list dictionary key is missing its value")
						}
						parent.awaitingDictionaryValue = false
					} else {
						if typed.Name.Local != "key" {
							return errors.New("property-list dictionary value is missing its key")
						}
						parent.awaitingDictionaryValue = true
					}
				case "array":
					if typed.Name.Local == "key" {
						return errors.New("property-list array cannot contain a dictionary key")
					}
				}
			}
			stack = append(stack, element{name: typed.Name.Local})
		case xml.EndElement:
			if len(stack) == 0 || stack[len(stack)-1].name != typed.Name.Local {
				return errors.New("property-list XML has mismatched elements")
			}
			closed := stack[len(stack)-1]
			if closed.name == "dict" && closed.awaitingDictionaryValue {
				return errors.New("property-list dictionary key is missing its value")
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				rootClosed = true
			}
		case xml.CharData:
			if (len(stack) == 0 || len(stack) == 1) && strings.TrimSpace(string(typed)) != "" {
				return errors.New("property-list XML has content outside its value")
			}
		}
	}
	if !rootSeen || !rootClosed || len(stack) != 0 || !valueSeen {
		return errors.New("property-list XML is incomplete")
	}
	return nil
}

func sameLaunchdRegistrationExceptPATH(existing, desired launchdRegistration) bool {
	existingWithoutPATH, existingOK := launchdRegistrationWithoutPATH(existing)
	desiredWithoutPATH, desiredOK := launchdRegistrationWithoutPATH(desired)
	return existingOK && desiredOK && reflect.DeepEqual(existingWithoutPATH, desiredWithoutPATH)
}

func launchdRegistrationWithoutPATH(registration launchdRegistration) (launchdRegistration, bool) {
	normalized := make(launchdRegistration, len(registration))
	for key, value := range registration {
		normalized[key] = value
	}

	environment, exists := normalized["EnvironmentVariables"]
	if !exists {
		return normalized, true
	}
	environmentVariables, ok := environment.(map[string]any)
	if !ok {
		return nil, false
	}
	remainingEnvironment := make(map[string]any, len(environmentVariables))
	for key, value := range environmentVariables {
		if key != "PATH" {
			remainingEnvironment[key] = value
		}
	}
	if len(remainingEnvironment) == 0 {
		delete(normalized, "EnvironmentVariables")
	} else {
		normalized["EnvironmentVariables"] = remainingEnvironment
	}
	return normalized, true
}

func launchdPlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, "Library", "LaunchAgents", serviceLaunchdLabel+".plist"), nil
}

func launchdLoaded(ctx context.Context) (bool, string) {
	result, err := runServiceCommand(ctx, launchctlExecutable, "print", fmt.Sprintf("gui/%d", os.Getuid())+"/"+serviceLaunchdLabel)
	if err != nil {
		return false, strings.TrimSpace(strings.Join([]string{result.Stdout, result.Stderr}, "\n"))
	}
	return true, strings.TrimSpace(strings.Join([]string{result.Stdout, result.Stderr}, "\n"))
}

func launchdPID(output string) int {
	for _, line := range strings.Split(output, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "=", 2)
		if len(parts) != 2 {
			continue
		}
		if strings.TrimSpace(parts[0]) == "pid" {
			return parsePositiveInt(parts[1])
		}
	}
	return 0
}

func launchdState(output string) string {
	for _, line := range strings.Split(output, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "=", 2)
		if len(parts) != 2 {
			continue
		}
		if strings.TrimSpace(parts[0]) == "state" {
			return strings.TrimSpace(parts[1])
		}
	}
	return ""
}

func parseLaunchdPrintProgramArguments(output string) []string {
	args := []string{}
	inArguments := false
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		switch {
		case line == "arguments = {":
			inArguments = true
		case inArguments && line == "}":
			return args
		case inArguments && line != "":
			args = append(args, line)
		}
	}
	return nil
}

func renderLaunchdPlist(registration launchdRegistration) ([]byte, error) {
	return plist.Marshal(registration, plist.XMLFormat)
}
