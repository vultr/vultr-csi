package driver

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	mountutils "k8s.io/mount-utils"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/sirupsen/logrus"
	"github.com/vultr/vultr-csi/internal/vultrdevice"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	diskPath   = "/dev/disk/by-id"
	diskPrefix = "virtio-"

	mkDirMode      = 0750
	targetFileMode = 0660

	maxVolumesPerNode = 11

	volumeModeBlock      = "block"
	volumeModeFilesystem = "filesystem"
)

var _ csi.NodeServer = &VultrNodeServer{}

// VultrNodeServer type provides the VultrDriver
type VultrNodeServer struct {
	csi.UnimplementedNodeServer
	Driver *VultrDriver

	// OS seams, overridable in tests
	linkBySerial      func(serial string) error
	resolveDevicePath func(mountVolName string) (string, error)
	isBlockDevice     func(path string) (bool, error)
	getBlockSizeBytes func(path string) (int64, error)
}

// NewVultrNodeDriver provides a VultrNodeServer
func NewVultrNodeDriver(driver *VultrDriver) *VultrNodeServer {
	return &VultrNodeServer{
		Driver:            driver,
		linkBySerial:      vultrdevice.LinkBySerial,
		resolveDevicePath: defaultResolveDevicePath,
		isBlockDevice:     defaultIsBlockDevice,
		getBlockSizeBytes: defaultGetBlockSizeBytes,
	}
}

// defaultResolveDevicePath resolves the /dev/disk/by-id/virtio-<serial>
// symlink to the canonical kernel device path (e.g. /dev/vdb).
func defaultResolveDevicePath(mountVolName string) (string, error) {
	return resolveDevicePathIn(diskPath, mountVolName)
}

func resolveDevicePathIn(dir, mountVolName string) (string, error) {
	byIDPath := filepath.Join(dir, diskPrefix+mountVolName)
	resolved, err := filepath.EvalSymlinks(byIDPath)
	if err != nil {
		return "", fmt.Errorf("could not resolve device symlink %q: %w", byIDPath, err)
	}
	return resolved, nil
}

// defaultIsBlockDevice reports whether path (following symlinks) is a block
// device node. Errors from stat, including not-exist, are returned as-is.
func defaultIsBlockDevice(path string) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	mode := fi.Mode()
	return mode&os.ModeDevice != 0 && mode&os.ModeCharDevice == 0, nil
}

// defaultGetBlockSizeBytes returns the size in bytes of the file at path by
// seeking to its end. For a block device this is served by the kernel's
// blkdev_llseek, yielding the device capacity without ioctls or external
// binaries.
func defaultGetBlockSizeBytes(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	return f.Seek(0, io.SeekEnd)
}

// NodeStageVolume perpares the node for the new volume to be mounted. This is
// executed after the ControllerPublishVolume and before the NodePublishVolume.
func (n *VultrNodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: Volume ID must be provided")
	}

	if req.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: Staging Target Path must be provided")
	}

	if req.VolumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: Volume Capability must be provided")
	}

	log := n.Driver.log.WithFields(logrus.Fields{
		"volume":   req.VolumeId,
		"target":   req.StagingTargetPath,
		"capacity": req.VolumeCapability,
	})
	log.Info("NodeStageVolume: called")

	publishContext := req.GetPublishContext()
	mountVolName := publishContext["mount_vol_name"]
	storageType := storageTypeFromContext(publishContext)

	switch req.VolumeCapability.GetAccessType().(type) {
	case *csi.VolumeCapability_Block:
		if err := n.stageRawBlockVolume(log, storageType, mountVolName); err != nil {
			return nil, err
		}
	case *csi.VolumeCapability_Mount:
		if err := n.stageMountVolume(log, req, storageType, mountVolName); err != nil {
			return nil, err
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: unsupported volume capability access type")
	}

	log.Info("NodeStageVolume: volume staged")
	return &csi.NodeStageVolumeResponse{}, nil
}

// storageTypeFromContext returns the storage type from the publish context.
// A workaround default storage type of 'block' is used when it is missing.
// Attach only gets new publish context when the volume is not already
// attached to the node. That should only happen to existing block storage
// volumes.
func storageTypeFromContext(publishContext map[string]string) string {
	if storageType := publishContext["storage_type"]; storageType != "" {
		return storageType
	}
	return "block"
}

// stageRawBlockVolume ensures the raw block device for the volume is present
// on the node. The device is intentionally neither formatted nor mounted: a
// raw block consumer (e.g. Ceph BlueStore, LVM, LUKS) owns its contents, and
// NodePublishVolume bind-mounts the device node directly.
func (n *VultrNodeServer) stageRawBlockVolume(log *logrus.Entry, storageType, mountVolName string) error {
	if storageType != "block" {
		return status.Errorf(codes.InvalidArgument, "NodeStageVolume: raw block volume mode is not supported for storage type %q", storageType)
	}

	source, err := n.ensureBlockDevice("NodeStageVolume", mountVolName)
	if err != nil {
		return err
	}

	log.WithFields(logrus.Fields{
		"volume_mode": volumeModeBlock,
		"source":      source,
	}).Info("NodeStageVolume: raw block volume staged without formatting")
	return nil
}

// ensureBlockDevice links the device for mountVolName (on VKE), resolves its
// by-id symlink to the kernel device and verifies it is a block device.
func (n *VultrNodeServer) ensureBlockDevice(method, mountVolName string) (string, error) {
	if mountVolName == "" {
		return "", status.Errorf(codes.InvalidArgument, "%s: publish context mount_vol_name must be provided", method)
	}

	if err := n.linkBySerial(mountVolName); err != nil {
		return "", status.Errorf(codes.Internal, "%s: device is not accessible with serial %q: %v", method, mountVolName, err)
	}

	source, err := n.resolveDevicePath(mountVolName)
	if err != nil {
		return "", status.Errorf(codes.Internal, "%s: failed to resolve block device with serial %q: %v", method, mountVolName, err)
	}

	isBlock, err := n.isBlockDevice(source)
	if err != nil {
		return "", status.Errorf(codes.Internal, "%s: failed to inspect device %q: %v", method, source, err)
	}
	if !isBlock {
		return "", status.Errorf(codes.Internal, "%s: device %q is not a block device", method, source)
	}

	return source, nil
}

// stageMountVolume stages a filesystem volume by mounting it at the staging
// target path, formatting block storage first if needed.
func (n *VultrNodeServer) stageMountVolume(log *logrus.Entry, req *csi.NodeStageVolumeRequest, storageType, mountVolName string) error {
	target := req.StagingTargetPath

	log.Infof("NodeStageVolume: creating directory target %s", target)
	if err := os.MkdirAll(target, mkDirMode); err != nil {
		return status.Errorf(codes.Internal, "NodeStageVolume: cannot create directory target: %v", err.Error())
	}
	log.Infof("NodeStageVolume: directory created for target %s", target)

	switch storageType {
	case "block":
		return n.stageFilesystemBlockVolume(log, req, mountVolName)
	case "vfs":
		return n.stageVFSVolume(log, req.VolumeId, target, mountVolName)
	default:
		return status.Errorf(codes.InvalidArgument, "NodeStageVolume: invalid storage type context from controller: %v", storageType)
	}
}

func (n *VultrNodeServer) stageFilesystemBlockVolume(log *logrus.Entry, req *csi.NodeStageVolumeRequest, mountVolName string) error {
	target := req.StagingTargetPath

	// check and create link for block device if it does not exist
	if err := n.linkBySerial(mountVolName); err != nil {
		return status.Errorf(
			codes.Internal,
			"NodeStageVolume: device for block volume %q is not accesible with serial %q: %v",
			req.VolumeId,
			mountVolName,
			err,
		)
	}

	source := filepath.Join(diskPath, diskPrefix+mountVolName)

	// /proc/mounts reports the kernel device (e.g. /dev/vdb), not the by-id
	// symlink, so compare against both to recognize an existing staging mount.
	resolvedSource, err := n.resolveDevicePath(mountVolName)
	if err != nil {
		log.Warnf("NodeStageVolume: could not resolve block device symlink: %s", err.Error())
		resolvedSource = source
	}

	// if already staged, the plugin must reply ok
	if n.isMountedFrom(log, target, source, resolvedSource) {
		log.Info("NodeStageVolume: block device is already staged")
		return nil
	}

	log.Info("NodeStageVolume: attempting block format and mount")

	mountBlk := req.VolumeCapability.GetMount()
	fsType := mountBlk.GetFsType()
	if fsType == "" {
		fsType = "ext4"
	}

	if err := n.Driver.mounter.FormatAndMount(source, target, fsType, mountBlk.GetMountFlags()); err != nil {
		return status.Error(codes.Internal, err.Error())
	}

	return n.resizeIfNeeded(log, req.VolumeId, source, target)
}

// resizeIfNeeded grows the staged filesystem when the underlying device has
// been expanded while detached.
func (n *VultrNodeServer) resizeIfNeeded(log *logrus.Entry, volumeID, source, target string) error {
	if _, err := os.Stat(source); err != nil {
		// device symlink not accessible; nothing to resize
		return nil
	}

	needResize, err := n.Driver.resizer.NeedResize(source, target)
	if err != nil {
		return status.Errorf(codes.Internal, "NodeStageVolume: could not determine if block volume %q needs to be resized: %v", volumeID, err)
	}

	if needResize {
		log.Info("NodeStageVolume: resizing block volume")
		if _, err := n.Driver.resizer.Resize(source, target); err != nil {
			return status.Errorf(codes.Internal, "NodeStageVolume: could not resize block volume %q:  %v", volumeID, err)
		}
	}

	return nil
}

func (n *VultrNodeServer) stageVFSVolume(log *logrus.Entry, volumeID, target, mountVolName string) error {
	source := mountVolName

	log.Info("NodeStageVolume: attempting vfs mount")

	// if already staged, the plugin must reply ok
	if n.isMountedFrom(log, target, source) {
		log.Info("NodeStageVolume: vfs device is already staged")
		return nil
	}

	if err := n.Driver.mounter.Mount(source, target, "virtiofs", nil); err != nil {
		return status.Errorf(codes.Internal, "NodeStageVolume: could not mount vfs volume %q: %v", volumeID, err)
	}

	return nil
}

// isMountedFrom reports whether target is a mount point whose device matches
// one of sources. Lookup errors are logged and treated as not mounted.
func (n *VultrNodeServer) isMountedFrom(log *logrus.Entry, target string, sources ...string) bool {
	mounted, err := n.Driver.mounter.IsMountPoint(target)
	if err != nil {
		log.Warnf("NodeStageVolume: error checking staging target path: %s", err.Error())
	}
	if !mounted {
		return false
	}

	deviceName, deviceRef, err := mountutils.GetDeviceNameFromMount(n.Driver.mounter.Interface, target)
	if err != nil {
		log.Warnf("NodeStageVolume: error checking existing device mount: %s", err.Error())
	}

	log.WithFields(logrus.Fields{
		"device-name":       deviceName,
		"device-references": deviceRef,
	}).Info("NodeStageVolume: staging target path already exists and is mounted")

	for _, source := range sources {
		if deviceName == source {
			return true
		}
	}
	return false
}

// NodeUnstageVolume provides the node volume unstage functionality
func (n *VultrNodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "VolumeID must be provided")
	}

	if req.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Staging Target Path must be provided")
	}

	n.Driver.log.WithFields(logrus.Fields{
		"volume-id":           req.VolumeId,
		"staging-target-path": req.StagingTargetPath,
	}).Info("NodeUnstageVolume: called")

	if err := mountutils.CleanupMountPoint(req.StagingTargetPath, n.Driver.mounter, true); err != nil {
		return nil, status.Errorf(codes.Internal, "NodeUnstageVolume: failed to clean up staging target path %q: %v", req.StagingTargetPath, err)
	}

	n.Driver.log.Info("NodeUnstageVolume: volume unstaged")
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume allows the volume publish
func (n *VultrNodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) { //nolint:lll
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "VolumeID must be provided")
	}

	if req.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Staging Target Path must be provided")
	}

	if req.TargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Target Path must be provided")
	}

	if req.VolumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume Capability must be provided")
	}

	log := n.Driver.log.WithFields(logrus.Fields{
		"volume_id":           req.VolumeId,
		"staging_target_path": req.StagingTargetPath,
		"target_path":         req.TargetPath,
	})
	log.Info("NodePublishVolume: called")

	options := []string{"bind"}
	if req.Readonly {
		options = append(options, "ro")
	}

	switch req.VolumeCapability.GetAccessType().(type) {
	case *csi.VolumeCapability_Block:
		if err := n.publishRawBlockVolume(log, req, options); err != nil {
			return nil, err
		}
	case *csi.VolumeCapability_Mount:
		if err := n.publishFilesystemVolume(log, req, options); err != nil {
			return nil, err
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume: unsupported volume capability access type")
	}

	log.Info("NodePublishVolume: published")
	return &csi.NodePublishVolumeResponse{}, nil
}

// publishRawBlockVolume bind-mounts the block device node onto TargetPath.
// Kubelet requires TargetPath to be a file (it later bind-mounts it onto its
// own device map file), so it must never be created as a directory.
func (n *VultrNodeServer) publishRawBlockVolume(log *logrus.Entry, req *csi.NodePublishVolumeRequest, options []string) error {
	publishContext := req.GetPublishContext()
	if storageType := storageTypeFromContext(publishContext); storageType != "block" {
		return status.Errorf(codes.InvalidArgument, "NodePublishVolume: raw block volume mode is not supported for storage type %q", storageType)
	}

	source, err := n.ensureBlockDevice("NodePublishVolume", publishContext["mount_vol_name"])
	if err != nil {
		return err
	}

	target := req.TargetPath
	if err := os.MkdirAll(filepath.Dir(target), mkDirMode); err != nil {
		return status.Errorf(codes.Internal, "NodePublishVolume: failed to create parent directory for %q: %v", target, err)
	}

	mounted, err := n.isTargetMounted(target)
	if err != nil {
		return status.Errorf(codes.Internal, "NodePublishVolume: failed to check mount point %q: %v", target, err)
	}
	if mounted {
		log.WithField("volume_mode", volumeModeBlock).Info("NodePublishVolume: target path is already mounted")
		return nil
	}

	file, err := os.OpenFile(target, os.O_CREATE, targetFileMode)
	if err != nil {
		return status.Errorf(codes.Internal, "NodePublishVolume: failed to create target file %q: %v", target, err)
	}
	if err := file.Close(); err != nil {
		return status.Errorf(codes.Internal, "NodePublishVolume: failed to close target file %q: %v", target, err)
	}

	log.WithFields(logrus.Fields{
		"volume_mode":   volumeModeBlock,
		"source_path":   source,
		"mount_options": options,
	}).Info("NodePublishVolume: bind-mounting raw block device")

	if err := n.Driver.mounter.Mount(source, target, "", options); err != nil {
		if removeErr := os.Remove(target); removeErr != nil && !os.IsNotExist(removeErr) {
			log.Warnf("NodePublishVolume: failed to remove target file %q after mount error: %v", target, removeErr)
		}
		return status.Errorf(codes.Internal, "NodePublishVolume: failed to bind-mount block device %q to %q: %v", source, target, err)
	}

	return nil
}

// publishFilesystemVolume bind-mounts the staged filesystem onto TargetPath.
func (n *VultrNodeServer) publishFilesystemVolume(log *logrus.Entry, req *csi.NodePublishVolumeRequest, options []string) error {
	mnt := req.VolumeCapability.GetMount()
	options = append(options, mnt.GetMountFlags()...)

	fsType := mnt.GetFsType()
	if fsType == "" {
		fsType = "ext4"
	}

	if err := os.MkdirAll(req.TargetPath, mkDirMode); err != nil {
		return status.Error(codes.Internal, err.Error())
	}

	mounted, err := n.isTargetMounted(req.TargetPath)
	if err != nil {
		return status.Errorf(codes.Internal, "NodePublishVolume: failed to check mount point %q: %v", req.TargetPath, err)
	}
	if mounted {
		log.WithField("volume_mode", volumeModeFilesystem).Info("NodePublishVolume: target path is already mounted")
		return nil
	}

	if err := n.Driver.mounter.Mount(req.StagingTargetPath, req.TargetPath, fsType, options); err != nil {
		return status.Error(codes.Internal, err.Error())
	}

	return nil
}

// isTargetMounted reports whether target is a mount point. A missing target
// is reported as not mounted.
func (n *VultrNodeServer) isTargetMounted(target string) (bool, error) {
	mounted, err := n.Driver.mounter.IsMountPoint(target)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return mounted, nil
}

// NodeUnpublishVolume allows the volume to be unpublished
func (n *VultrNodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnpublishVolume: volume ID must be provided")
	}

	if req.TargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnpublishVolume: target path must be provided")
	}

	n.Driver.log.WithFields(logrus.Fields{
		"volume-id":   req.VolumeId,
		"target-path": req.TargetPath,
	}).Info("NodeUnpublishVolume: called")

	if err := mountutils.CleanupMountPoint(req.TargetPath, n.Driver.mounter, true); err != nil {
		return nil, status.Errorf(codes.Internal, "NodeUnpublishVolume: failed to clean up target path %q: %v", req.TargetPath, err)
	}

	n.Driver.log.Info("NodeUnpublishVolume: unpublished")
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// NodeGetVolumeStats provides the volume stats
func (n *VultrNodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) { //nolint:lll
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats: volume ID must be provided")
	}

	volumePath := req.VolumePath
	if volumePath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats: volume path must be provided")
	}

	log := n.Driver.log.WithFields(logrus.Fields{
		"volume_id":   req.VolumeId,
		"volume_path": req.VolumePath,
		"method":      "node_get_volume_stats",
	})
	log.Info("NodeGetVolumeStats: called")

	isBlock, err := n.isBlockDevice(volumePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, status.Errorf(codes.NotFound, "NodeGetVolumeStats: volume path %q does not exist", volumePath)
		}
		return nil, status.Errorf(codes.Internal, "NodeGetVolumeStats: failed to check volume path %q: %v", volumePath, err)
	}

	if isBlock {
		return n.blockVolumeStats(log, volumePath)
	}

	return filesystemVolumeStats(log, volumePath)
}

// blockVolumeStats reports the capacity of a raw block volume. Only the total
// is known: usage of a raw device is owned by its consumer.
func (n *VultrNodeServer) blockVolumeStats(log *logrus.Entry, volumePath string) (*csi.NodeGetVolumeStatsResponse, error) {
	totalBytes, err := n.getBlockSizeBytes(volumePath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "NodeGetVolumeStats: failed to determine block device size for %q: %v", volumePath, err)
	}

	log.WithFields(logrus.Fields{
		"volume_mode": volumeModeBlock,
		"bytes_total": totalBytes,
	}).Info("NodeGetVolumeStats: node capacity statistics retrieved")

	return &csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{
			{
				Total: totalBytes,
				Unit:  csi.VolumeUsage_BYTES,
			},
		},
	}, nil
}

func filesystemVolumeStats(log *logrus.Entry, volumePath string) (*csi.NodeGetVolumeStatsResponse, error) {
	statfs := &unix.Statfs_t{}
	if err := unix.Statfs(volumePath, statfs); err != nil {
		return nil, status.Errorf(codes.Internal, "NodeGetVolumeStats: failed to stat filesystem at %q: %v", volumePath, err)
	}

	availableBytes := int64(statfs.Bavail) * int64(statfs.Bsize)                    //nolint:unconvert,nolintlint // Required on 32-bit builds.
	usedBytes := (int64(statfs.Blocks) - int64(statfs.Bfree)) * int64(statfs.Bsize) //nolint:unconvert,nolintlint // Required on 32-bit builds.
	totalBytes := int64(statfs.Blocks) * int64(statfs.Bsize)                        //nolint:unconvert,nolintlint // Required on 32-bit builds.
	totalInodes := int64(statfs.Files)
	availableInodes := int64(statfs.Ffree)
	usedInodes := totalInodes - availableInodes

	log.WithFields(logrus.Fields{
		"volume_mode":      volumeModeFilesystem,
		"bytes_available":  availableBytes,
		"bytes_total":      totalBytes,
		"bytes_used":       usedBytes,
		"inodes_available": availableInodes,
		"inodes_total":     totalInodes,
		"inodes_used":      usedInodes,
	}).Info("NodeGetVolumeStats: node capacity statistics retrieved")

	return &csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{
			{
				Available: availableBytes,
				Total:     totalBytes,
				Used:      usedBytes,
				Unit:      csi.VolumeUsage_BYTES,
			},
			{
				Available: availableInodes,
				Total:     totalInodes,
				Used:      usedInodes,
				Unit:      csi.VolumeUsage_INODES,
			},
		},
	}, nil
}

// NodeExpandVolume provides the node volume expansion
func (n *VultrNodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeExpandVolume: volume ID must be provided")
	}

	if req.VolumePath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeExpandVolume: volume path must be provided")
	}

	requiredBytes := req.GetCapacityRange().GetRequiredBytes()
	log := n.Driver.log.WithFields(logrus.Fields{
		"volume_id":      req.VolumeId,
		"volume_path":    req.VolumePath,
		"required_bytes": requiredBytes,
	})
	log.Info("NodeExpandVolume: called")

	capacityBytes, isBlock, err := n.rawBlockExpandCapacity(req)
	if err != nil {
		return nil, err
	}
	if isBlock {
		log.WithFields(logrus.Fields{
			"volume_mode": volumeModeBlock,
			"bytes_total": capacityBytes,
		}).Info("NodeExpandVolume: skipping filesystem expansion for raw block volume")
		return &csi.NodeExpandVolumeResponse{CapacityBytes: capacityBytes}, nil
	}

	devicePath, _, err := mountutils.GetDeviceNameFromMount(n.Driver.mounter.Interface, req.VolumePath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "NodeExpandVolume: failed to determine mount path for %s: %v", req.VolumePath, err)
	}

	log.Infof("NodeExpandVolume: attempting to resize devicepath: %s", devicePath)

	if _, err := n.Driver.resizer.Resize(devicePath, req.VolumePath); err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("NodeExpandVolume: failed to resize volume: %s", err))
	}

	return &csi.NodeExpandVolumeResponse{
		CapacityBytes: requiredBytes,
	}, nil
}

// rawBlockExpandCapacity reports whether the volume being expanded is a raw
// block volume, and if so the capacity to report. Raw block volumes have no
// filesystem to grow. The capability is authoritative when provided;
// otherwise the volume path is inspected.
func (n *VultrNodeServer) rawBlockExpandCapacity(req *csi.NodeExpandVolumeRequest) (int64, bool, error) {
	if capability := req.GetVolumeCapability(); capability != nil {
		if capability.GetBlock() == nil {
			return 0, false, nil
		}
		return req.GetCapacityRange().GetRequiredBytes(), true, nil
	}

	isBlock, err := n.isBlockDevice(req.VolumePath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, status.Errorf(codes.NotFound, "NodeExpandVolume: volume path %q does not exist", req.VolumePath)
		}
		return 0, false, status.Errorf(codes.Internal, "NodeExpandVolume: failed to determine if %q is a block device: %v", req.VolumePath, err)
	}
	if !isBlock {
		return 0, false, nil
	}

	size, err := n.getBlockSizeBytes(req.VolumePath)
	if err != nil {
		return 0, false, status.Errorf(codes.Internal, "NodeExpandVolume: failed to get block size for %q: %v", req.VolumePath, err)
	}
	return size, true, nil
}

// NodeGetCapabilities provides the node capabilities
func (n *VultrNodeServer) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	nodeCapabilities := []*csi.NodeServiceCapability{
		{
			Type: &csi.NodeServiceCapability_Rpc{
				Rpc: &csi.NodeServiceCapability_RPC{
					Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
				},
			},
		},
		{
			Type: &csi.NodeServiceCapability_Rpc{
				Rpc: &csi.NodeServiceCapability_RPC{
					Type: csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
				},
			},
		},
		{
			Type: &csi.NodeServiceCapability_Rpc{
				Rpc: &csi.NodeServiceCapability_RPC{
					Type: csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
				},
			},
		},
	}

	n.Driver.log.WithFields(logrus.Fields{
		"capabilities": nodeCapabilities,
	}).Info("NodeGetCapabilities: called")

	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: nodeCapabilities,
	}, nil
}

// NodeGetInfo provides the node info
func (n *VultrNodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	n.Driver.log.WithFields(logrus.Fields{}).Info("NodeGetInfo: called")

	return &csi.NodeGetInfoResponse{
		NodeId:            n.Driver.nodeID,
		MaxVolumesPerNode: maxVolumesPerNode,
		AccessibleTopology: &csi.Topology{
			Segments: map[string]string{
				"region": n.Driver.region,
			},
		},
	}, nil
}
