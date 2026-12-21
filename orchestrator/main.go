// remote-enc: one-shot remote HEVC encode orchestrator for EPGStation.
//
// Flow: upload TS + job.json to Object Storage -> launch preemptible instance
// from the golden image -> SSH tail of ffmpeg progress -> download output ->
// terminate instance and delete objects. Any infrastructure failure falls
// back to a local ffmpeg encode with the same arguments.
//
// stdout carries EPGStation progress JSON lines only; logs go to stderr.
// Exit code: 0 on success, the ffmpeg exit code on encode failure,
// 130 on cancellation, 2 on usage/config errors.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/oracle/oci-go-sdk/v65/core"
)

// logf writes to stderr and, once initLogFile has run, also appends to the
// log file. EPGStation does not retain the encode child's stderr, so the
// file is the only evidence left when a remote job fails.
var (
	logMu   sync.Mutex
	logFile io.Writer
)

func initLogFile(path string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[remote-enc] log file %s: %v (stderr only)\n", path, err)
		return
	}
	logMu.Lock()
	logFile = f
	logMu.Unlock()
}

func logf(format string, args ...any) {
	line := fmt.Sprintf("[remote-enc %s] %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
	logMu.Lock()
	defer logMu.Unlock()
	fmt.Fprint(os.Stderr, line)
	if logFile != nil {
		fmt.Fprint(logFile, line)
	}
}

// infraError marks failures where a local fallback makes sense
// (capacity, preemption, network, OCI API), as opposed to encode errors.
type infraError struct{ err error }

func (e *infraError) Error() string { return e.err.Error() }
func (e *infraError) Unwrap() error { return e.err }

func infra(err error) error {
	if err == nil {
		return nil
	}
	return &infraError{err: err}
}

func main() {
	os.Exit(run())
}

func run() int {
	var (
		configPath  = flag.String("config", envOr("REMOTE_ENC_CONFIG", ""), "path to config JSON")
		input       = flag.String("input", os.Getenv("INPUT"), "input TS path (default: $INPUT)")
		output      = flag.String("output", os.Getenv("OUTPUT"), "output path (default: $OUTPUT)")
		jobPath     = flag.String("job", "", "path to job.json ({duration_sec, ffmpeg_args})")
		localOnly   = flag.Bool("local-only", false, "skip OCI and encode locally")
		dryRun      = flag.Bool("dry-run", false, "validate config/job and print the plan, then exit")
		checkOCI    = flag.Bool("check-oci", false, "verify OCI credentials and referenced resources (read-only), then exit")
		downloadObj = flag.String("download-object", "", "diagnostic: download this bucket object to -output and exit")
	)
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		logf("%v", err)
		return 2
	}
	initLogFile(cfg.LogFile)

	if *downloadObj != "" {
		if *output == "" || cfg.Bucket == "" || cfg.Namespace == "" {
			logf("usage: remote-enc -config cfg.json -download-object <object> -output <path>")
			return 2
		}
		clients, err := newOCIClients(cfg)
		if err != nil {
			logf("%v", err)
			return 2
		}
		if err := clients.downloadFile(context.Background(), *downloadObj, *output); err != nil {
			logf("%v", err)
			return 1
		}
		return 0
	}

	if *checkOCI {
		if err := cfg.validateRemote(); err != nil {
			logf("%v", err)
			return 2
		}
		clients, err := newOCIClients(cfg)
		if err != nil {
			logf("%v", err)
			return 2
		}
		if err := clients.checkOCI(context.Background()); err != nil {
			logf("oci check failed: %v", err)
			return 1
		}
		logf("oci check ok: bucket, image and subnet are reachable")
		return 0
	}

	if *jobPath == "" || *input == "" || *output == "" {
		logf("usage: remote-enc -job job.json -input in.ts -output out.mp4 [-config cfg.json]")
		return 2
	}
	job, err := loadJob(*jobPath)
	if err != nil {
		logf("%v", err)
		return 2
	}
	if _, err := os.Stat(*input); err != nil {
		logf("input: %v", err)
		return 2
	}

	if *dryRun {
		st, _ := os.Stat(*input)
		bootGB, berr := bootVolumeGB(st.Size(), cfg.BootVolumeGB, cfg.BootVolumeMaxGB)
		logf("plan: shape=%s ocpus=%v mem=%vGB boot=%dGB (input %d bytes, err=%v) bucket=%s worker=%s fallback=%v localOnly=%v",
			cfg.Shape, cfg.Ocpus, cfg.MemoryGB, bootGB, st.Size(), berr, cfg.Bucket, cfg.WorkerImage, cfg.fallback(), *localOnly)
		logf("args: %v", substituteArgs(job, *input, *output))
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	em := newProgressEmitter(job.DurationSec)

	if *localOnly {
		code, err := runLocal(ctx, cfg, job, *input, *output, em)
		if err != nil {
			logf("%v", err)
			return 1
		}
		return code
	}

	if err := cfg.validateRemote(); err != nil {
		logf("%v", err)
		return 2
	}

	code, err := runRemote(ctx, cfg, job, *jobPath, *input, *output, em)
	if err == nil {
		return code
	}
	if errors.Is(err, context.Canceled) {
		logf("cancelled")
		return 130
	}
	var ie *infraError
	if errors.As(err, &ie) && cfg.fallback() {
		logf("remote failed (%v); falling back to local ffmpeg", err)
		code, lerr := runLocal(ctx, cfg, job, *input, *output, em)
		if lerr != nil {
			logf("local fallback: %v", lerr)
			return 1
		}
		return code
	}
	logf("remote encode failed: %v", err)
	if code != 0 {
		return code
	}
	return 1
}

// runRemote executes the full OCI flow. A non-nil error with code 0 means an
// infrastructure failure; a non-zero code with nil error means ffmpeg itself
// failed remotely (the caller may still fall back).
func runRemote(ctx context.Context, cfg *Config, job *Job, jobPath, input, output string, em *progressEmitter) (int, error) {
	clients, err := newOCIClients(cfg)
	if err != nil {
		return 0, infra(err)
	}

	st, err := os.Stat(input)
	if err != nil {
		return 0, infra(fmt.Errorf("input: %w", err))
	}
	bootGB, err := bootVolumeGB(st.Size(), cfg.BootVolumeGB, cfg.BootVolumeMaxGB)
	if err != nil {
		return 0, infra(err)
	}
	logf("input %d bytes: boot volume %dGB (floor %dGB, cap %dGB)", st.Size(), bootGB, cfg.BootVolumeGB, cfg.BootVolumeMaxGB)

	jobID := newJobID()
	prefix := "jobs/" + jobID
	inputObj := prefix + "/input.ts"
	jobObj := prefix + "/job.json"
	outputObj := prefix + "/output.mp4"
	logf("job %s: uploading input", jobID)

	cleanupCtx := context.Background()
	var instanceID string
	keepOutput := false
	defer func() {
		if instanceID != "" && !cfg.KeepInstanceOnError {
			clients.terminateInstance(cleanupCtx, instanceID)
		}
		clients.deleteObject(cleanupCtx, inputObj)
		clients.deleteObject(cleanupCtx, jobObj)
		if keepOutput {
			// Download failed: leave the finished output in the bucket
			// (lifecycle rule deletes it in a few days) so it can be
			// fetched by hand instead of re-encoding locally.
			logf("keeping output object %s for manual recovery", outputObj)
		} else {
			clients.deleteObject(cleanupCtx, outputObj)
		}
	}()

	if err := clients.uploadFile(ctx, jobPath, jobObj); err != nil {
		return 0, infra(err)
	}
	if err := clients.uploadFile(ctx, input, inputObj); err != nil {
		return 0, infra(err)
	}

	metadata := map[string]string{
		"job_id":         jobID,
		"os_bucket":      cfg.Bucket,
		"input_object":   inputObj,
		"output_object":  outputObj,
		"job_object":     jobObj,
		"os_namespace":   cfg.Namespace,
		"os_compartment": cfg.CompartmentID,
		"os_region":      cfg.Region,
		"worker_image":   cfg.WorkerImage,
	}
	instanceID, ip, err := clients.launchInstance(ctx, jobID, metadata, bootGB)
	if err != nil {
		return 0, infra(err)
	}
	logf("instance %s at %s; waiting for ssh", instanceID, ip)

	runner, err := newSSHRunner(cfg, ip)
	if err != nil {
		return 0, infra(err)
	}
	if err := runner.waitReady(ctx); err != nil {
		return 0, infra(err)
	}
	logf("ssh ready; encoding")

	stateCheck := func() bool {
		state, err := clients.instanceState(context.Background(), instanceID)
		if err != nil {
			return false
		}
		return state == core.InstanceLifecycleStateTerminated ||
			state == core.InstanceLifecycleStateTerminating
	}
	code, err := runner.watchJob(ctx, em, stateCheck, job.DurationSec)
	if err != nil {
		return 0, infra(err)
	}
	if code != 0 {
		logf("remote ffmpeg exited with code %d", code)
		// Best effort: fetch the worker's ffmpeg log for diagnosis.
		logObj := fmt.Sprintf("jobs/%s/ffmpeg.log", jobID)
		tmpLog := filepath.Join(os.TempDir(), "remote-enc-"+jobID+".log")
		if err := clients.downloadFile(ctx, logObj, tmpLog); err == nil {
			if data, err := os.ReadFile(tmpLog); err == nil {
				lines := strings.Split(strings.TrimSpace(string(data)), "\n")
				if len(lines) > 30 {
					lines = lines[len(lines)-30:]
				}
				for _, l := range lines {
					logf("ffmpeg: %s", l)
				}
			}
			os.Remove(tmpLog)
		}
		// Treat as infrastructure-class failure so the caller falls back:
		// a different ffmpeg build locally may succeed, and the local run
		// reproduces the error if the input itself is bad.
		return code, infra(fmt.Errorf("remote ffmpeg exit code %d", code))
	}

	tmpOut := output + ".remote-enc.tmp"
	if err := clients.downloadFile(ctx, outputObj, tmpOut); err != nil {
		keepOutput = true
		return 0, infra(err)
	}
	if err := os.Rename(tmpOut, output); err != nil {
		return 0, infra(fmt.Errorf("move output into place: %w", err))
	}
	logf("done: %s", filepath.Base(output))
	return 0, nil
}

func newJobID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
