package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/core"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"
	"github.com/oracle/oci-go-sdk/v65/objectstorage/transfer"
)

type ociClients struct {
	compute core.ComputeClient
	vcn     core.VirtualNetworkClient
	os      objectstorage.ObjectStorageClient
	upload  *transfer.UploadManager
	cfg     *Config
}

func newOCIClients(cfg *Config) (*ociClients, error) {
	var provider common.ConfigurationProvider
	if cfg.OCIConfigPath != "" {
		provider = common.CustomProfileConfigProvider(cfg.OCIConfigPath, cfg.OCIProfile)
	} else {
		provider = common.DefaultConfigProvider()
	}
	compute, err := core.NewComputeClientWithConfigurationProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("compute client: %w", err)
	}
	vcn, err := core.NewVirtualNetworkClientWithConfigurationProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("vcn client: %w", err)
	}
	osClient, err := objectstorage.NewObjectStorageClientWithConfigurationProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("objectstorage client: %w", err)
	}
	if cfg.Region != "" {
		compute.SetRegion(cfg.Region)
		vcn.SetRegion(cfg.Region)
		osClient.SetRegion(cfg.Region)
	}
	return &ociClients{
		compute: compute,
		vcn:     vcn,
		os:      osClient,
		upload:  transfer.NewUploadManager(),
		cfg:     cfg,
	}, nil
}

// checkOCI performs read-only verification of credentials and referenced resources.
func (c *ociClients) checkOCI(ctx context.Context) error {
	if _, err := c.os.HeadBucket(ctx, objectstorage.HeadBucketRequest{
		NamespaceName: common.String(c.cfg.Namespace),
		BucketName:    common.String(c.cfg.Bucket),
	}); err != nil {
		return fmt.Errorf("head bucket: %w", err)
	}
	if _, err := c.compute.GetImage(ctx, core.GetImageRequest{
		ImageId: common.String(c.cfg.ImageID),
	}); err != nil {
		return fmt.Errorf("get image: %w", err)
	}
	if _, err := c.vcn.GetSubnet(ctx, core.GetSubnetRequest{
		SubnetId: common.String(c.cfg.SubnetID),
	}); err != nil {
		return fmt.Errorf("get subnet: %w", err)
	}
	return nil
}

func (c *ociClients) uploadFile(ctx context.Context, localPath, objectName string) error {
	_, err := c.upload.UploadFile(ctx, transfer.UploadFileRequest{
		UploadRequest: transfer.UploadRequest{
			NamespaceName:         common.String(c.cfg.Namespace),
			BucketName:            common.String(c.cfg.Bucket),
			ObjectName:            common.String(objectName),
			PartSize:              common.Int64(32 * 1024 * 1024),
			AllowMultipartUploads: common.Bool(true),
			AllowParrallelUploads: common.Bool(true),
			ObjectStorageClient:   &c.os,
		},
		FilePath: localPath,
	})
	if err != nil {
		return fmt.Errorf("upload %s: %w", objectName, err)
	}
	return nil
}

const (
	downloadChunkSize = 50 * 1024 * 1024
	downloadAttempts  = 5
)

// offsetWriter writes at a fixed file offset, advancing as bytes land.
type offsetWriter struct {
	f   *os.File
	off int64
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}

// downloadFile fetches the object in Range chunks (50MiB), retrying each
// chunk with backoff. A dropped connection therefore only costs the current
// chunk, not the whole transfer: encoded outputs can be several GB, and a
// single-stream copy that dies near the end wastes the entire remote encode.
func (c *ociClients) downloadFile(ctx context.Context, objectName, localPath string) error {
	head, err := c.os.HeadObject(ctx, objectstorage.HeadObjectRequest{
		NamespaceName: common.String(c.cfg.Namespace),
		BucketName:    common.String(c.cfg.Bucket),
		ObjectName:    common.String(objectName),
	})
	if err != nil {
		return fmt.Errorf("download %s: head: %w", objectName, err)
	}
	if head.ContentLength == nil {
		return fmt.Errorf("download %s: head: no content length", objectName)
	}
	total := *head.ContentLength

	f, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("create %s: %w", localPath, err)
	}
	defer f.Close()
	if err := f.Truncate(total); err != nil {
		return fmt.Errorf("create %s: %w", localPath, err)
	}

	started := time.Now()
	var done int64
	for offset := int64(0); offset < total; offset += downloadChunkSize {
		end := offset + downloadChunkSize - 1
		if end >= total {
			end = total - 1
		}
		want := end - offset + 1
		var lastErr error
		for attempt := 1; attempt <= downloadAttempts; attempt++ {
			if attempt > 1 {
				backoff := time.Duration(1<<(attempt-2)) * time.Second
				logf("download %s: chunk at %d attempt %d/%d after %v (last error: %v)",
					objectName, offset, attempt, downloadAttempts, backoff, lastErr)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(backoff):
				}
			}
			lastErr = c.downloadChunk(ctx, objectName, f, offset, end, want)
			if lastErr == nil {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		if lastErr != nil {
			return fmt.Errorf("download %s: failed at %d/%d bytes: %w", objectName, done, total, lastErr)
		}
		done += want
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", localPath, err)
	}
	st, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("download %s: stat: %w", objectName, err)
	}
	if st.Size() != total {
		return fmt.Errorf("download %s: size mismatch (got %d, want %d)", objectName, st.Size(), total)
	}
	logf("download %s: %d bytes in %s", objectName, total, time.Since(started).Round(time.Millisecond))
	return nil
}

func (c *ociClients) downloadChunk(ctx context.Context, objectName string, f *os.File, offset, end, want int64) error {
	resp, err := c.os.GetObject(ctx, objectstorage.GetObjectRequest{
		NamespaceName: common.String(c.cfg.Namespace),
		BucketName:    common.String(c.cfg.Bucket),
		ObjectName:    common.String(objectName),
		Range:         common.String(fmt.Sprintf("bytes=%d-%d", offset, end)),
	})
	if err != nil {
		return fmt.Errorf("get range %d-%d: %w", offset, end, err)
	}
	defer resp.Content.Close()
	w := &offsetWriter{f: f, off: offset}
	written, err := io.Copy(w, resp.Content)
	if err != nil {
		return fmt.Errorf("write range %d-%d after %d bytes: %w", offset, end, written, err)
	}
	if written != want {
		return fmt.Errorf("range %d-%d: short read (got %d, want %d)", offset, end, written, want)
	}
	return nil
}

func (c *ociClients) deleteObject(ctx context.Context, objectName string) {
	_, err := c.os.DeleteObject(ctx, objectstorage.DeleteObjectRequest{
		NamespaceName: common.String(c.cfg.Namespace),
		BucketName:    common.String(c.cfg.Bucket),
		ObjectName:    common.String(objectName),
	})
	if err != nil {
		logf("delete object %s: %v (ignored)", objectName, err)
	}
}

// launchInstance creates the preemptible worker instance and waits for RUNNING.
// Returns instance OCID and private IP.
func (c *ociClients) launchInstance(ctx context.Context, jobID string, metadata map[string]string, bootGB int64) (string, string, error) {
	pubKey, err := os.ReadFile(c.cfg.SSHPublicKeyPath)
	if err != nil {
		return "", "", fmt.Errorf("read ssh public key: %w", err)
	}
	metadata["ssh_authorized_keys"] = strings.TrimSpace(string(pubKey))

	resp, err := c.compute.LaunchInstance(ctx, core.LaunchInstanceRequest{
		LaunchInstanceDetails: core.LaunchInstanceDetails{
			AvailabilityDomain: common.String(c.cfg.AvailabilityDomain),
			CompartmentId:      common.String(c.cfg.CompartmentID),
			DisplayName:        common.String("ffmpeg-" + shortID(jobID)),
			Shape:              common.String(c.cfg.Shape),
			ShapeConfig: &core.LaunchInstanceShapeConfigDetails{
				Ocpus:       common.Float32(c.cfg.Ocpus),
				MemoryInGBs: common.Float32(c.cfg.MemoryGB),
			},
			SourceDetails: core.InstanceSourceViaImageDetails{
				ImageId:             common.String(c.cfg.ImageID),
				BootVolumeSizeInGBs: common.Int64(bootGB),
			},
			CreateVnicDetails: &core.CreateVnicDetails{
				SubnetId:       common.String(c.cfg.SubnetID),
				AssignPublicIp: common.Bool(false),
			},
			Metadata: metadata,
			FreeformTags: map[string]string{
				"ffmpeg-job": jobID,
				"managed-by": "remote-enc",
			},
			PreemptibleInstanceConfig: preemptibleConfig(c.cfg),
		},
	})
	if err != nil {
		return "", "", fmt.Errorf("launch instance: %w", err)
	}
	instanceID := *resp.Id
	logf("instance launched: %s", instanceID)

	deadline := time.Now().Add(time.Duration(c.cfg.LaunchTimeoutSec) * time.Second)
	for {
		state, err := c.instanceState(ctx, instanceID)
		if err != nil {
			return instanceID, "", err
		}
		switch state {
		case core.InstanceLifecycleStateRunning:
			ip, err := c.privateIP(ctx, instanceID)
			if err != nil {
				return instanceID, "", err
			}
			return instanceID, ip, nil
		case core.InstanceLifecycleStateTerminated, core.InstanceLifecycleStateTerminating:
			return instanceID, "", fmt.Errorf("instance terminated during launch (capacity?)")
		}
		if time.Now().After(deadline) {
			return instanceID, "", fmt.Errorf("instance not RUNNING within %ds (state=%s)", c.cfg.LaunchTimeoutSec, state)
		}
		select {
		case <-ctx.Done():
			return instanceID, "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func (c *ociClients) instanceState(ctx context.Context, instanceID string) (core.InstanceLifecycleStateEnum, error) {
	resp, err := c.compute.GetInstance(ctx, core.GetInstanceRequest{
		InstanceId: common.String(instanceID),
	})
	if err != nil {
		return "", fmt.Errorf("get instance: %w", err)
	}
	return resp.LifecycleState, nil
}

func (c *ociClients) privateIP(ctx context.Context, instanceID string) (string, error) {
	resp, err := c.compute.ListVnicAttachments(ctx, core.ListVnicAttachmentsRequest{
		CompartmentId: common.String(c.cfg.CompartmentID),
		InstanceId:    common.String(instanceID),
	})
	if err != nil {
		return "", fmt.Errorf("list vnic attachments: %w", err)
	}
	if len(resp.Items) == 0 || resp.Items[0].VnicId == nil {
		return "", fmt.Errorf("no VNIC attachment found")
	}
	vnic, err := c.vcn.GetVnic(ctx, core.GetVnicRequest{
		VnicId: resp.Items[0].VnicId,
	})
	if err != nil {
		return "", fmt.Errorf("get vnic: %w", err)
	}
	if vnic.PrivateIp == nil {
		return "", fmt.Errorf("VNIC has no private IP")
	}
	return *vnic.PrivateIp, nil
}

func (c *ociClients) terminateInstance(ctx context.Context, instanceID string) {
	if instanceID == "" {
		return
	}
	_, err := c.compute.TerminateInstance(ctx, core.TerminateInstanceRequest{
		InstanceId:         common.String(instanceID),
		PreserveBootVolume: common.Bool(false),
	})
	if err != nil {
		logf("terminate instance %s: %v", instanceID, err)
		return
	}
	logf("instance termination requested: %s", instanceID)
}

func shortID(jobID string) string {
	if len(jobID) > 12 {
		return jobID[:12]
	}
	return jobID
}

func preemptibleConfig(cfg *Config) *core.PreemptibleInstanceConfigDetails {
	if !cfg.preemptible() {
		return nil
	}
	return &core.PreemptibleInstanceConfigDetails{
		PreemptionAction: core.TerminatePreemptionAction{
			PreserveBootVolume: common.Bool(false),
		},
	}
}
