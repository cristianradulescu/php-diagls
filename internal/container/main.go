// Package container runs the PHP tools: in a Docker container via `docker
// exec`, or directly on the host for providers without a container.
package container

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"math"
	"os/exec"
	"strings"
	"time"

	"github.com/cristianradulescu/php-diagls/internal/utils"
)

type CommandResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	Err      error
}

// RunCommandInContainer runs containerCmd through `sh -c` inside containerName
// via docker exec. When ctx carries a deadline, the command is also wrapped in
// the container's own `timeout` (when available) so that the process inside
// the container stops too: killing the docker CLI client on the host does not
// terminate the exec'd process, it only detaches from it.
func RunCommandInContainer(ctx context.Context, containerName string, containerCmd string, stdin ...string) *CommandResult {
	log.Printf("Running cmd: %s", containerCmd)

	args := []string{"exec"}
	if hasStdin(stdin) {
		args = append(args, "-i")
	}
	args = append(args, containerName, "sh", "-c", boundedShellCommand(ctx, containerCmd))

	return run(ctx, exec.CommandContext(ctx, "docker", args...), containerCmd, stdin)
}

// RunCommandLocally runs localCmd through `sh -c` on the host, with dir as its
// working directory. When ctx ends, everything the command started is killed,
// not only the shell. The `timeout` wrapper is used here too: it is what still
// stops the command if the server itself exits while it runs.
func RunCommandLocally(ctx context.Context, dir string, localCmd string, stdin ...string) *CommandResult {
	log.Printf("Running local cmd in %s: %s", dir, localCmd)

	cmd := exec.CommandContext(ctx, "sh", "-c", boundedShellCommand(ctx, localCmd))
	cmd.Dir = dir
	killProcessGroupOnCancel(cmd)

	return run(ctx, cmd, localCmd, stdin)
}

func hasStdin(stdin []string) bool {
	return len(stdin) > 0 && stdin[0] != ""
}

// run executes cmd, feeding it stdin if there is any, and collects its result.
// displayCmd is the tool command cmd wraps, for the log.
func run(ctx context.Context, cmd *exec.Cmd, displayCmd string, stdin []string) *CommandResult {
	if hasStdin(stdin) {
		log.Printf("Using stdin input")
		cmd.Stdin = strings.NewReader(stdin[0])
	}
	// If the killed process's pipes stay open (e.g. a grandchild still holds
	// stdout), don't block Wait forever.
	cmd.WaitDelay = 2 * time.Second

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err == nil {
		return &CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: 0}
	}

	if ctx.Err() != nil {
		log.Printf("Command cancelled: %s", displayCmd)
		return &CommandResult{
			Stdout:   stdout.Bytes(),
			Stderr:   stderr.Bytes(),
			ExitCode: -1,
			Err:      fmt.Errorf("command cancelled: %w", ctx.Err()),
		}
	}

	if exitErr, ok := err.(*exec.ExitError); ok {
		return &CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: exitErr.ExitCode()}
	}

	return &CommandResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		ExitCode: -1,
		Err:      fmt.Errorf("failed to start command: %w", err),
	}
}

// boundedShellCommand wraps shellCmd so it is killed where it runs (in the
// container or on the host) once ctx's deadline passes. Where there is no
// `timeout` binary the command runs unwrapped.
func boundedShellCommand(ctx context.Context, shellCmd string) string {
	deadline, ok := ctx.Deadline()
	if !ok {
		return shellCmd
	}

	seconds := int(math.Ceil(time.Until(deadline).Seconds()))
	if seconds < 1 {
		seconds = 1
	}

	quoted := utils.ShellQuote(shellCmd)
	return fmt.Sprintf(
		"if command -v timeout >/dev/null 2>&1; then exec timeout %d sh -c %s; else exec sh -c %s; fi",
		seconds, quoted, quoted,
	)
}

func ValidateContainer(containerName string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "docker", "ps", "--filter", fmt.Sprintf("name=^%s$", containerName), "--format", "{{.Names}}")
	cmdOutput, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("container validation timed out for %s", containerName)
		}
		return err
	}

	if strings.TrimSpace(string(cmdOutput)) != containerName {
		return fmt.Errorf("container %s is not running; docker output: %s", containerName, cmdOutput)
	}

	return nil
}

// ValidateBinaryInContainer checks that binaryPath is an executable file in
// containerName. It uses `test -x` rather than `which`, which is not shipped
// by every base image.
func ValidateBinaryInContainer(containerName string, binaryPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	result := RunCommandInContainer(ctx, containerName, isExecutableCommand(binaryPath))

	if result.Err != nil {
		return fmt.Errorf("could not check binary %s in container %s: %w", binaryPath, containerName, result.Err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("binary %s not found or not executable in container %s (exit %d): %s", binaryPath, containerName, result.ExitCode, utils.SummarizeOutput(result.Stderr, result.Stdout))
	}

	return nil
}

// ValidateLocalBinary checks that binaryPath, absolute or relative to
// projectRoot, is an executable file on the host.
func ValidateLocalBinary(projectRoot string, binaryPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	result := RunCommandLocally(ctx, projectRoot, isExecutableCommand(binaryPath))

	if result.Err != nil {
		return fmt.Errorf("could not check local binary %q in %s: %w", binaryPath, projectRoot, result.Err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("local binary %q not found or not executable (project root: %s)", binaryPath, projectRoot)
	}

	return nil
}

func isExecutableCommand(binaryPath string) string {
	return "test -x " + utils.ShellQuote(binaryPath)
}
