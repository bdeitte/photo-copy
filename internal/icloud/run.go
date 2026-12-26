package icloud

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// ansiRe matches terminal color codes.
var ansiRe = regexp.MustCompile("\x1b\\[[0-9;]*m")

// runTool runs a command and passes each line it prints to handle. Stdout and
// stderr share one pipe, so lines arrive in the order they were written. If the
// command fails, the error includes the last line it printed.
func runTool(ctx context.Context, path string, args []string, handle func(line string)) error {
	cmd := exec.CommandContext(ctx, path, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("creating output pipe: %w", err)
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting: %w", err)
	}

	lastLine := ""
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, bufio.MaxScanTokenSize), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(ansiRe.ReplaceAllString(scanner.Text(), ""))
		if line == "" {
			continue
		}
		lastLine = line
		handle(line)
	}

	if err := scanner.Err(); err != nil {
		_ = cmd.Wait() // the read error is the one to report
		return fmt.Errorf("reading output: %w", err)
	}

	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if lastLine != "" {
			return fmt.Errorf("%w: %s", err, lastLine)
		}
		return err
	}
	return nil
}
