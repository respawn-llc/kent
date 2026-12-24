package commandenv

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultCaptureTimeout is the shared service login-shell environment capture budget.
	DefaultCaptureTimeout = 5 * time.Second
	maxCaptureBytes       = 4 << 20
	bootstrapSearchPath   = "/usr/bin:/bin:/usr/sbin:/sbin"
)

type Resolver struct {
	seed Environment
}

type account struct {
	uid      int
	username string
	home     string
	shell    string
}

func NewResolver(launchEnvironment []string) (*Resolver, error) {
	seed, err := parseEnvironmentEntries(launchEnvironment)
	if err != nil {
		return nil, err
	}
	return &Resolver{seed: seed}, nil
}

func (r *Resolver) Capture(ctx context.Context) (Environment, error) {
	if ctx == nil {
		return Environment{}, errors.New("environment capture context is required")
	}
	if r == nil {
		return Environment{}, errors.New("environment resolver is required")
	}
	captureCtx, cancel := context.WithTimeout(ctx, DefaultCaptureTimeout)
	defer cancel()

	current, err := currentAccount(captureCtx)
	if err != nil {
		return Environment{}, err
	}
	if err := validateAccount(current); err != nil {
		return Environment{}, err
	}
	markers, err := captureMarkers()
	if err != nil {
		return Environment{}, fmt.Errorf("prepare login-shell environment capture: %w", err)
	}

	seed := r.seed.
		With("HOME", current.home).
		With("USER", current.username).
		With("LOGNAME", current.username).
		With("SHELL", current.shell).
		With("PWD", current.home).
		With("PATH", bootstrapSearchPath)
	invocation := BuildShellInvocation(
		current.shell,
		captureScript(ConfiguredShellFamily(current.shell), markers.start, markers.end),
		true,
		false,
	)
	command := exec.CommandContext(captureCtx, current.shell, invocation.Arguments...)
	command.Args[0] = invocation.Argv0
	command.Dir = current.home
	command.Env = seed.Entries()
	command.Stdin = bytes.NewReader(nil)
	// Leave stderr nil so os/exec discards it without a copy pipe that a
	// startup child could keep open after the login shell exits.
	configureCaptureProcess(command)

	output, err := runCaptureCommand(captureCtx, command, markers.end)
	if err != nil {
		return Environment{}, err
	}
	captured, err := parseCapturedEnvironment(output, markers.start, markers.end)
	if err != nil {
		return Environment{}, err
	}
	return environmentForAccount(captured, current), nil
}

func (r *Resolver) LaunchEnvironment() Environment {
	if r == nil {
		return Environment{}
	}
	return r.seed
}

func environmentForAccount(captured Environment, current account) Environment {
	return captured.
		With("HOME", current.home).
		With("USER", current.username).
		With("LOGNAME", current.username).
		With("SHELL", current.shell)
}

func validateAccount(current account) error {
	if current.uid == 0 || current.uid != os.Getuid() || current.uid != os.Geteuid() {
		return errors.New("the service account identity does not match the running process")
	}
	if strings.TrimSpace(current.username) == "" {
		return errors.New("the current service account has no username")
	}
	if !filepath.IsAbs(current.home) {
		return errors.New("the current service account has no absolute home directory")
	}
	homeInfo, err := os.Stat(current.home)
	if err != nil {
		return fmt.Errorf("inspect the current service account home directory: %w", err)
	}
	if !homeInfo.IsDir() {
		return errors.New("the current service account home path is not a directory")
	}
	if !filepath.IsAbs(current.shell) {
		return errors.New("the current service account has no absolute login shell")
	}
	shellInfo, err := os.Stat(current.shell)
	if err != nil {
		return fmt.Errorf("inspect the configured account login shell: %w", err)
	}
	if !shellInfo.Mode().IsRegular() || shellInfo.Mode().Perm()&0o111 == 0 {
		return errors.New("the configured account login shell is not an executable file")
	}
	return nil
}

type captureFrame struct {
	start []byte
	end   []byte
}

func captureMarkers() (captureFrame, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return captureFrame{}, err
	}
	value := hex.EncodeToString(nonce[:])
	return captureFrame{
		start: []byte("KENT_ENV_CAPTURE_START_" + value),
		end:   []byte("KENT_ENV_CAPTURE_END_" + value),
	}, nil
}

func captureScript(shellFamily ShellFamily, start, end []byte) string {
	startMarker := string(start)
	endMarker := string(end)
	var script strings.Builder
	switch shellFamily {
	case ShellFamilyBash:
		script.WriteString(`if [ -z "${BASH_ENV-}" ] && [ -n "${HOME-}" ] && [ -r "$HOME/.bashrc" ]; then . "$HOME/.bashrc"; fi`)
	case ShellFamilyZsh:
		script.WriteString(`if [[ -n "${ZDOTDIR-}" ]]; then [[ -r "$ZDOTDIR/.zshrc" ]] && . "$ZDOTDIR/.zshrc"; elif [[ -n "${HOME-}" ]]; then [[ -r "$HOME/.zshrc" ]] && . "$HOME/.zshrc"; fi`)
	}
	if script.Len() > 0 {
		script.WriteByte('\n')
	}
	script.WriteString("/usr/bin/printf '%s' '")
	script.WriteString(startMarker)
	script.WriteString("'; /usr/bin/env -0; /usr/bin/printf '%s' '")
	script.WriteString(endMarker)
	script.WriteByte('\'')
	return script.String()
}

func runCaptureCommand(ctx context.Context, command *exec.Cmd, endMarker []byte) ([]byte, error) {
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open login-shell capture output: %w", err)
	}
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start the configured account login shell: %w", err)
	}

	readDone := make(chan struct{})
	defer close(readDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = stdout.Close()
		case <-readDone:
		}
	}()
	output, tooLarge, readErr := readCaptureOutput(stdout, endMarker)
	if tooLarge {
		cancelErr := command.Cancel()
		waitErr := command.Wait()
		return nil, errors.Join(
			errors.New("login-shell environment capture exceeded its output limit"),
			captureProcessError(cancelErr),
			captureProcessError(waitErr),
		)
	}
	if readErr != nil {
		cancelErr := command.Cancel()
		waitErr := command.Wait()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("login-shell environment capture timed out or was canceled: %w", errors.Join(ctx.Err(), captureProcessError(cancelErr), captureProcessError(waitErr)))
		}
		return nil, errors.Join(
			errors.New("read login-shell environment capture"),
			captureProcessError(readErr),
			captureProcessError(cancelErr),
			captureProcessError(waitErr),
		)
	}
	if err := command.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("login-shell environment capture timed out or was canceled: %w", ctx.Err())
		}
		if command.ProcessState != nil && command.ProcessState.ExitCode() >= 0 {
			return nil, fmt.Errorf("configured account login shell exited with status %d", command.ProcessState.ExitCode())
		}
		return nil, errors.New("configured account login shell did not complete environment capture")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("login-shell environment capture timed out or was canceled: %w", err)
	}
	return output, nil
}

func readCaptureOutput(reader io.Reader, endMarker []byte) ([]byte, bool, error) {
	var output bytes.Buffer
	chunk := make([]byte, 32*1024)
	for {
		size, err := reader.Read(chunk)
		if size > 0 {
			if output.Len()+size > maxCaptureBytes {
				return nil, true, nil
			}
			_, _ = output.Write(chunk[:size])
			if bytes.Contains(output.Bytes(), endMarker) {
				return output.Bytes(), false, nil
			}
		}
		if err != nil {
			return nil, false, err
		}
	}
}

func captureProcessError(err error) error {
	if err == nil || errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func bootstrapEnvironmentLookup(path string) (string, error) {
	for _, directory := range filepath.SplitList(bootstrapSearchPath) {
		candidate := filepath.Join(directory, path)
		info, err := os.Stat(candidate)
		if err != nil || !info.Mode().IsRegular() || !canExecute(candidate) {
			continue
		}
		return candidate, nil
	}
	return "", fmt.Errorf("cannot find %s in the operating-system bootstrap path", strconv.Quote(path))
}
