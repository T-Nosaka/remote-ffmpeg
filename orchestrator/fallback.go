package main

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// substituteArgs replaces {INPUT}/{OUTPUT} placeholders in the job's ffmpeg argv.
func substituteArgs(job *Job, input, output string) []string {
	args := make([]string, len(job.FFmpegArgs))
	for i, a := range job.FFmpegArgs {
		a = strings.ReplaceAll(a, "{INPUT}", input)
		a = strings.ReplaceAll(a, "{OUTPUT}", output)
		args[i] = a
	}
	return args
}

// runLocal encodes with the local ffmpeg binary, streaming progress exactly
// like the remote path. Returns the ffmpeg exit code (0 on success).
func runLocal(ctx context.Context, cfg *Config, job *Job, input, output string, em *progressEmitter) (int, error) {
	args := substituteArgs(job, input, output)
	cmd := exec.CommandContext(ctx, cfg.LocalFFmpeg, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return 0, fmt.Errorf("local ffmpeg pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start local ffmpeg: %w", err)
	}
	tail := scanProgressTail(stderr, em, 20)
	err = cmd.Wait()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			for _, line := range tail {
				logf("local ffmpeg: %s", line)
			}
			return exitErr.ExitCode(), nil
		}
		return 0, fmt.Errorf("local ffmpeg: %w", err)
	}
	return 0, nil
}
