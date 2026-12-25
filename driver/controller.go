/*
Copyright 2020 Vultr Authors.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/sirupsen/logrus"
	"github.com/vultr/govultr/v3"
	"github.com/vultr/vultr-csi/internal/vultrstorage"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	gibiByte                  int64 = 1073741824
	volumeStatusCheckRetries  int   = 15
	volumeStatusCheckInterval int   = 1
)

var _ csi.ControllerServer = &VultrControllerServer{}

// VultrControllerServer is the struct type for the VultrDriver
type VultrControllerServer struct {
	csi.UnimplementedControllerServer
	Driver           *VultrDriver
	storageIndexMu   sync.RWMutex
	storageTypesByID map[string]string
	volumeIDsByName  map[string]string
}

// NewVultrControllerServer returns a VultrControllerServer
func NewVultrControllerServer(driver *VultrDriver) *VultrControllerServer {
	return &VultrControllerServer{
		Driver:           driver,
		storageTypesByID: make(map[string]string),
		volumeIDsByName:  make(map[string]string),
	}
}

// CreateVolume provisions a new volume on behalf of the user
func (c *VultrControllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) { //nolint:gocyclo,lll,funlen
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume: name is missing")
	}

	if len(req.VolumeCapabilities) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume: capabilities is missing")
	}

	diskType := strings.ToLower(req.Parameters["disk_type"])
	storageType := strings.ToLower(req.Parameters["storage_type"])
	blockType := strings.ToLower(req.Parameters["block_type"])

	// handle legacy param
	if blockType != "" {
		storageType = "block"
		switch blockType {
		case "high_perf":
			diskType = "nvme"
		case "storage_opt":
			diskType = "hdd"
		}
	}

	if diskType == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume: parameter `disk_type` is missing")
	}

	if storageType == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume: parameter `storage_type` is missing")
	}

	sh, err := vultrstorage.NewVultrStorageHandler(c.Driver.client, storageType, diskType, false)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "CreateVolume: cannot initialize vultr storage handler: %v", err.Error())
	}

	if err := validateCapabilities(req.VolumeCapabilities, sh.Capabilities, sh.StorageType); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "CreateVolume: requested capability is not compatible: %v", err)
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volume-name":  req.Name,
		"capabilities": req.VolumeCapabilities,
	}).Info("CreateVolume: called")

	size, err := getStorageBytes(req.CapacityRange, sh)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "CreateVolume: could not request new volume: %v", err.Error())
	}

	var contentSource *csi.VolumeContentSource
	var sourceSnapshotID string
	if source := req.GetVolumeContentSource(); source != nil {
		if sh.StorageType != "block" {
			return nil, status.Error(codes.InvalidArgument, "CreateVolume: snapshot volume content sources are only supported for block storage")
		}

		snapshotSource := source.GetSnapshot()
		if snapshotSource == nil || snapshotSource.GetSnapshotId() == "" {
			return nil, status.Error(codes.InvalidArgument, "CreateVolume: only snapshot volume content sources are supported")
		}

		contentSource = source
		sourceSnapshotID = snapshotSource.GetSnapshotId()
	}

	curVolume, err := c.getVolumeByName(ctx, req.Name)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "CreateVolume: could not retrieve existing storage. %v", err.Error())
	}
	if curVolume == nil {
		storages, listErr := vultrstorage.FindStoragesByName(ctx, c.Driver.client, req.Name)
		if listErr != nil {
			return nil, status.Errorf(codes.Internal, "CreateVolume: could not retrieve list of storages. %v", listErr.Error())
		}

		// A name is all CSI provides on the first request, so retain the ID for retries.
		for i := range storages {
			c.indexStorage(&storages[i])
			if curVolume == nil && storages[i].Label == req.Name {
				curVolume = &storages[i]
			}
		}
	}

	if curVolume != nil {
		capacityBytes := int64(curVolume.SizeGB) * gibiByte
		if curVolume.StorageType != storageType || curVolume.DiskType != diskType ||
			curVolume.SnapshotID != sourceSnapshotID || capacityBytes < size ||
			(req.CapacityRange.GetLimitBytes() > 0 && capacityBytes > req.CapacityRange.GetLimitBytes()) {
			return nil, status.Error(codes.AlreadyExists, "CreateVolume: volume name already exists with incompatible parameters")
		}

		return &csi.CreateVolumeResponse{
			Volume: &csi.Volume{
				VolumeId:      curVolume.ID,
				CapacityBytes: capacityBytes,
				ContentSource: contentSource,
				AccessibleTopology: []*csi.Topology{{
					Segments: map[string]string{"region": curVolume.Region},
				}},
			},
		}, nil
	}

	// volume doesn't exist, create
	storageReq := &vultrstorage.VultrStorageReq{
		Region:   c.Driver.region,
		SizeGB:   int(size / gibiByte),
		Label:    req.Name,
		DiskType: diskType,
	}

	if sourceSnapshotID != "" {
		snapshot, _, err := c.Driver.client.BlockStorage.GetSnapshot(ctx, sourceSnapshotID)
		if err != nil {
			return nil, status.Errorf(codes.NotFound, "CreateVolume: could not retrieve source snapshot: %v", err.Error())
		}

		if snapshot.BlockID == "" {
			return nil, status.Error(codes.InvalidArgument, "CreateVolume: source snapshot is missing a source volume")
		}

		if snapshot.Size > 0 && int64(snapshot.Size) > size {
			return nil, status.Error(codes.OutOfRange, "CreateVolume: requested volume capacity is smaller than the source snapshot")
		}

		storageReq.SnapshotID = snapshot.ID
	}

	volume, err := sh.Operations.Create(ctx, *storageReq)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "CreateVolume: could not create a new volume: %v", err.Error())
	}
	c.indexStorage(volume)

	// Check to see if volume is in active state
	volReady := false

	for i := 0; i < volumeStatusCheckRetries; i++ {
		time.Sleep(time.Duration(volumeStatusCheckInterval) * time.Second)

		storage, err := sh.Operations.Get(ctx, volume.ID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "CreateVolume: could not retrieve the new volume: %v", err.Error())
		}

		if storage.Status == "active" {
			volReady = true
			break
		}
	}

	if !volReady {
		return nil, status.Errorf(codes.Internal, "CreateVolume: volume is not active after %v seconds", volumeStatusCheckRetries)
	}

	res := &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      volume.ID,
			CapacityBytes: size,
			ContentSource: contentSource,
			AccessibleTopology: []*csi.Topology{
				{
					Segments: map[string]string{
						"region": c.Driver.region,
					},
				},
			},
		},
	}

	c.Driver.log.WithFields(logrus.Fields{
		"size":        size,
		"volume-id":   volume.ID,
		"volume-name": volume.Label,
		"volume-size": volume.SizeGB,
	}).Info("CreateVolume: created volume")

	return res, nil
}

// DeleteVolume performs the volume deletion
func (c *VultrControllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "DeleteVolume: volume ID is missing")
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volume-id": req.VolumeId,
	}).Info("DeleteVolume: called")

	sh, deleteStorage, err := c.getStorageByID(ctx, req.VolumeId)
	if err != nil {
		if isNotFoundError(err) || strings.Contains(err.Error(), "storage not found") {
			return &csi.DeleteVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "DeleteVolume: could not retrieve storage. %v", err.Error())
	}

	// detach all instances
	for i := range deleteStorage.AttachedInstances {
		if err := sh.Operations.Detach(ctx, deleteStorage.ID, deleteStorage.AttachedInstances[i].NodeID); err != nil {
			if !strings.Contains(err.Error(), "volume is not currently attached") ||
				!strings.Contains(err.Error(), "Attachment Not Found") {
				return nil, status.Errorf(codes.Internal, "DeleteVolume: cannot detach volume in delete, %v", err.Error())
			}
		}
	}

	// otherwise, internal brokenness
	if err := sh.Operations.Delete(ctx, deleteStorage.ID); err != nil {
		return nil, status.Errorf(codes.Internal, "DeleteVolume: cannot delete volume, %v", err.Error())
	}
	c.removeStorageFromIndex(deleteStorage)

	c.Driver.log.WithFields(logrus.Fields{
		"volume-id": req.VolumeId,
	}).Info("DeleteVolume: deleted")

	return &csi.DeleteVolumeResponse{}, nil
}

// ControllerPublishVolume performs the volume publish for the controller
func (c *VultrControllerServer) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) { //nolint:lll,gocyclo
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume: volume ID is missing")
	}

	if req.NodeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume: node ID is missing")
	}

	if req.VolumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume: volume capability is missing")
	}

	if req.Readonly {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume: read only is not currently supported")
	}

	sh, storageExisting, err := c.getStorageByID(ctx, req.VolumeId)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ControllerPublishVolume: could not find storage handler for storage. %v", err.Error())
	}

	if err := validateCapabilities([]*csi.VolumeCapability{req.VolumeCapability}, sh.Capabilities, sh.StorageType); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "ControllerPublishVolume: requested capability is not compatible: %v", err)
	}

	if _, _, bmErr := c.Driver.client.BareMetalServer.Get(ctx, req.NodeId); bmErr == nil && storageExisting.StorageType == "block" {
		return nil, status.Errorf(codes.InvalidArgument, "ControllerPublishVolume: node ID %s block storage is not supported on bm servers.", req.NodeId)
	}

	if _, _, err = c.Driver.client.Instance.Get(ctx, req.NodeId); err != nil { //nolint:bodyclose
		return nil, status.Errorf(codes.NotFound, "ControllerPublishVolume: could not retrieve node: %v", err.Error())
	}

	for i := range storageExisting.AttachedInstances {
		if storageExisting.AttachedInstances[i].NodeID == req.NodeId {
			return &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{
					"mount_vol_name": storageExisting.AttachedInstances[i].MountName,
					"storage_type":   storageExisting.StorageType,
				},
			}, nil
		}
	}

	// block storage cannot be mounted to more than one instance
	if storageExisting.StorageType == "block" && len(storageExisting.AttachedInstances) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition,
			"ControllerPublishVolume: cannot attach volume to node because it is already attached to a different node ID: %v",
			storageExisting.AttachedInstances[0].NodeID)
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volume-id": req.VolumeId,
		"node-id":   req.NodeId,
	}).Info("ControllerPublishVolume: called")

	err = sh.Operations.Attach(ctx, req.VolumeId, req.NodeId)
	if err != nil {
		if strings.Contains(err.Error(), "Server is currently locked") {
			return nil, status.Errorf(codes.Aborted, "cannot attach volume to node: %v", err.Error())
		}

		return nil, status.Errorf(codes.Internal, "ControllerPublishVolume: cannot attach volume to node: %v", err.Error())
	}

	attachReady := false
	var storageAttached *vultrstorage.VultrStorage
	publishedVolName := ""

retries:
	for i := 0; i < volumeStatusCheckRetries; i++ {
		time.Sleep(time.Duration(volumeStatusCheckInterval) * time.Second)
		storageAttached, err = sh.Operations.Get(ctx, storageExisting.ID)
		if err != nil {
			return nil, status.Errorf(
				codes.Internal,
				"ControllerPublishVolume: unable to retrieve storage for retry check: %v",
				err.Error(),
			)
		}

		for i := range storageAttached.AttachedInstances {
			if storageAttached.AttachedInstances[i].NodeID == req.NodeId {
				attachReady = true
				publishedVolName = storageAttached.AttachedInstances[i].MountName
				break retries
			}
		}
	}

	if !attachReady {
		return nil, status.Errorf(
			codes.Internal,
			"ControllerPublishVolume: volume is not attached to node after %v seconds",
			volumeStatusCheckRetries,
		)
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volume-id": req.VolumeId,
		"node-id":   req.NodeId,
	}).Info("ControllerPublishVolume: published")

	return &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{
			"mount_vol_name": publishedVolName,
			"storage_type":   storageAttached.StorageType,
		},
	}, nil
}

// ControllerUnpublishVolume performs the volume un-publish
func (c *VultrControllerServer) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) { //nolint:lll
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerUnpublishVolume: volume ID is missing")
	}

	if req.NodeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerUnpublishVolume: node ID is missing")
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volume-id": req.VolumeId,
		"node-id":   req.NodeId,
	}).Info("ControllerPublishUnpublish: called")

	sh, storage, err := c.getStorageByID(ctx, req.VolumeId)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ControllerUnpublishVolume: could not find storage handler for storage. %v", err.Error())
	}

	// node is already unattached, do nothing
	if len(storage.AttachedInstances) == 0 {
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}

	for i := range storage.AttachedInstances {
		if storage.AttachedInstances[i].NodeID != req.NodeId {
			continue
		}

		if err := sh.Operations.Detach(ctx, req.VolumeId, storage.AttachedInstances[i].NodeID); err != nil {
			if strings.Contains(err.Error(), "Block storage volume is not currently attached to a server") ||
				strings.Contains(err.Error(), "Attachment Not Found") {
				return &csi.ControllerUnpublishVolumeResponse{}, nil
			}

			return nil, status.Errorf(codes.Internal, "ControllerUnpublishVolume: could not detach volume: %v", err.Error())
		}
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volume-id": req.VolumeId,
		"node-id":   req.NodeId,
	}).Info("ControllerUnublishVolume: unpublished")

	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// ControllerModifyVolume is unimplemented
func (c *VultrControllerServer) ControllerModifyVolume(ctx context.Context, req *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) { //nolint:lll
	return nil, status.Errorf(codes.Unimplemented, "method ControllerModifyVolume not implemented")
}

// ValidateVolumeCapabilities checks if requested capabilities are supported
func (c *VultrControllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) { //nolint:lll
	if req.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities: volume ID is missing")
	}

	if len(req.VolumeCapabilities) == 0 {
		return nil, status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities: volume Capabilities is missing")
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volume-id":    req.VolumeId,
		"capabilities": req.VolumeCapabilities,
		"parameters":   req.Parameters,
	}).Info("ValidateVolumeCapabilites: called")

	sh, err := c.getValidationStorageHandler(ctx, req)
	if err != nil {
		return nil, err
	}

	if err := validateCapabilities(req.VolumeCapabilities, sh.Capabilities, sh.StorageType); err != nil {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: err.Error()}, nil
	}

	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{VolumeCapabilities: req.VolumeCapabilities},
	}, nil
}

// getValidationStorageHandler returns the storage handler for the volume being
// validated. When the request carries no storage parameters (e.g. statically
// provisioned volumes), the storage type is discovered from the volume ID.
func (c *VultrControllerServer) getValidationStorageHandler(
	ctx context.Context,
	req *csi.ValidateVolumeCapabilitiesRequest,
) (*vultrstorage.VultrStorageHandler, error) {
	diskType := strings.ToLower(req.Parameters["disk_type"])
	storageType := strings.ToLower(req.Parameters["storage_type"])
	blockType := strings.ToLower(req.Parameters["block_type"])

	// handle legacy param
	if blockType != "" {
		storageType = "block"
		switch blockType {
		case "high_perf":
			diskType = "nvme"
		case "storage_opt":
			diskType = "hdd"
		}
	}

	if storageType == "" {
		sh, _, err := c.getStorageByID(ctx, req.VolumeId)
		if err != nil {
			return nil, status.Errorf(codes.NotFound, "ValidateVolumeCapabilities: cannot get volume: %v", err.Error())
		}
		return sh, nil
	}

	sh, err := vultrstorage.NewVultrStorageHandler(c.Driver.client, storageType, diskType, false)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ValidateVolumeCapabilities: cannot initialize vultr storage handler. %v", err.Error())
	}

	if _, err := sh.Operations.Get(ctx, req.VolumeId); err != nil {
		return nil, status.Errorf(codes.NotFound, "ValidateVolumeCapabilities: cannot get volume: %v", err.Error())
	}

	return sh, nil
}

// ListVolumes performs the list volume function
func (c *VultrControllerServer) ListVolumes(ctx context.Context, req *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	var entries []*csi.ListVolumesResponse_Entry

	storages, err := vultrstorage.ListAllStorages(ctx, c.Driver.client)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ListVolumes: cannot retrieve all volumes: %v", err.Error())
	}

	for i := range storages {
		c.indexStorage(&storages[i])
		entries = append(entries, &csi.ListVolumesResponse_Entry{
			Volume: &csi.Volume{
				VolumeId:      storages[i].ID,
				CapacityBytes: int64(storages[i].SizeGB) * gibiByte,
			},
		})
	}

	res := &csi.ListVolumesResponse{
		Entries: entries,
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volumes": entries,
	}).Info("ListVolumes: called")

	return res, nil
}

func (c *VultrControllerServer) GetCapacity(context.Context, *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerGetCapabilities get capabilities of the controller
func (c *VultrControllerServer) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) { //nolint:lll
	capability := func(capability csi.ControllerServiceCapability_RPC_Type) *csi.ControllerServiceCapability {
		return &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: capability,
				},
			},
		}
	}

	var capabilities []*csi.ControllerServiceCapability
	for _, caps := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_LIST_VOLUMES,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
	} {
		capabilities = append(capabilities, capability(caps))
	}

	resp := &csi.ControllerGetCapabilitiesResponse{
		Capabilities: capabilities,
	}

	c.Driver.log.WithFields(logrus.Fields{
		"response": resp,
		"method":   "controller-get-capabilities",
	})

	return resp, nil
}

// CreateSnapshot provides snapshot creation
func (c *VultrControllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot: name is missing")
	}

	if req.SourceVolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot: source volume ID is missing")
	}

	sh, _, err := c.getStorageByID(ctx, req.SourceVolumeId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "CreateSnapshot: could not find source volume: %v", err.Error())
	}

	if sh.StorageType != "block" {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot: snapshots are only supported for block storage volumes")
	}

	existingSnapshots, err := listAllBlockStorageSnapshots(ctx, c.Driver.client, req.Name)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "CreateSnapshot: could not retrieve snapshots: %v", err.Error())
	}

	for i := range existingSnapshots {
		if existingSnapshots[i].Description != req.Name {
			continue
		}

		if existingSnapshots[i].BlockID != req.SourceVolumeId {
			return nil, status.Error(codes.AlreadyExists, "CreateSnapshot: snapshot name already exists for a different source volume")
		}

		return &csi.CreateSnapshotResponse{Snapshot: convertBlockStorageSnapshot(&existingSnapshots[i])}, nil
	}

	snapshot, _, err := c.Driver.client.BlockStorage.CreateSnapshot(ctx, &govultr.BlockStorageSnapshotReq{
		BlockID:     req.SourceVolumeId,
		Description: req.Name,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "CreateSnapshot: could not create snapshot: %v", err.Error())
	}

	c.Driver.log.WithFields(logrus.Fields{
		"snapshot-id":      snapshot.ID,
		"snapshot-name":    snapshot.Description,
		"source-volume-id": snapshot.BlockID,
	}).Info("CreateSnapshot: created snapshot")

	return &csi.CreateSnapshotResponse{Snapshot: convertBlockStorageSnapshot(snapshot)}, nil
}

// DeleteSnapshot provides snapshot deletion
func (c *VultrControllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	if req.SnapshotId == "" {
		return nil, status.Error(codes.InvalidArgument, "DeleteSnapshot: snapshot ID is missing")
	}

	if _, _, err := c.Driver.client.BlockStorage.GetSnapshot(ctx, req.SnapshotId); err != nil {
		if isNotFoundError(err) {
			return &csi.DeleteSnapshotResponse{}, nil
		}

		return nil, status.Errorf(codes.Internal, "DeleteSnapshot: could not retrieve snapshot: %v", err.Error())
	}

	if err := c.Driver.client.BlockStorage.DeleteSnapshot(ctx, req.SnapshotId); err != nil {
		if isNotFoundError(err) {
			return &csi.DeleteSnapshotResponse{}, nil
		}

		return nil, status.Errorf(codes.Internal, "DeleteSnapshot: could not delete snapshot: %v", err.Error())
	}

	c.Driver.log.WithFields(logrus.Fields{
		"snapshot-id": req.SnapshotId,
	}).Info("DeleteSnapshot: deleted snapshot")

	return &csi.DeleteSnapshotResponse{}, nil
}

// ListSnapshots provides the list snapshot
func (c *VultrControllerServer) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	if req.MaxEntries < 0 {
		return nil, status.Error(codes.InvalidArgument, "ListSnapshots: max entries cannot be negative")
	}

	if req.SnapshotId != "" {
		snapshot, _, err := c.Driver.client.BlockStorage.GetSnapshot(ctx, req.SnapshotId)
		if err != nil {
			if isNotFoundError(err) {
				return &csi.ListSnapshotsResponse{}, nil
			}

			return nil, status.Errorf(codes.Internal, "ListSnapshots: could not retrieve snapshot: %v", err.Error())
		}

		if req.SourceVolumeId != "" && snapshot.BlockID != req.SourceVolumeId {
			return &csi.ListSnapshotsResponse{}, nil
		}

		return &csi.ListSnapshotsResponse{
			Entries: []*csi.ListSnapshotsResponse_Entry{{Snapshot: convertBlockStorageSnapshot(snapshot)}},
		}, nil
	}

	listOptions := &govultr.ListOptions{Cursor: req.StartingToken}
	if req.MaxEntries > 0 {
		listOptions.PerPage = int(req.MaxEntries)
	}

	snapshots, meta, _, err := c.Driver.client.BlockStorage.ListSnapshots(ctx, listOptions)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ListSnapshots: could not retrieve snapshots: %v", err.Error())
	}

	entries := make([]*csi.ListSnapshotsResponse_Entry, 0, len(snapshots))
	for i := range snapshots {
		if req.SourceVolumeId != "" && snapshots[i].BlockID != req.SourceVolumeId {
			continue
		}

		entries = append(entries, &csi.ListSnapshotsResponse_Entry{Snapshot: convertBlockStorageSnapshot(&snapshots[i])})
	}

	res := &csi.ListSnapshotsResponse{Entries: entries}
	if meta != nil && meta.Links != nil {
		res.NextToken = meta.Links.Next
	}

	return res, nil
}

// ControllerExpandVolume provides the expand volume
func (c *VultrControllerServer) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) { //nolint:lll
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerExpandVolume: volume ID must be provided")
	}

	sh, curVolume, err := c.getStorageByID(ctx, req.VolumeId)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ControllerExpandVolume: could not find storage handler for volume: %v", err.Error())
	}

	newSizeBytes, err := getStorageBytes(req.CapacityRange, sh)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ControllerExpandVolume: unable to determine requested size: %v", err.Error())
	}

	if int64(curVolume.SizeGB)*gibiByte > newSizeBytes {
		return nil, status.Error(codes.InvalidArgument, "ControllerExpandVolume: requested size must be larger than current size.")
	}

	c.Driver.log.WithFields(logrus.Fields{
		"volume-id": req.VolumeId,
		"size":      newSizeBytes,
	}).Info("ControllerExpandVolume: called")

	updateReq := vultrstorage.VultrStorageUpdateReq{
		SizeGB: int(newSizeBytes / gibiByte),
	}

	if _, err := sh.Operations.Update(ctx, req.VolumeId, updateReq); err != nil {
		return nil, status.Errorf(codes.Internal, "ControllerExpandVolume: unable to update storage: %v", err.Error())
	}

	// Raw block volumes have no filesystem to grow on the node.
	nodeExpansion := sh.StorageType == "block"
	if req.GetVolumeCapability().GetBlock() != nil {
		nodeExpansion = false
	}

	return &csi.ControllerExpandVolumeResponse{CapacityBytes: newSizeBytes, NodeExpansionRequired: nodeExpansion}, nil
}

// ControllerGetVolume This relates to being able to get health checks on a PV. We do not have this
func (c *VultrControllerServer) ControllerGetVolume(ctx context.Context, request *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) { //nolint:lll
	return nil, status.Error(codes.Unimplemented, "")
}

// validateCapabilities compares the requested capabilities with the supported
// capabilities and returns an error if not supported. The AccessMode must match
// one supported by the storage, and the raw block AccessType is only allowed
// for block storage (VFS is a shared filesystem with no block device).
func validateCapabilities(reqCaps, storageCaps []*csi.VolumeCapability, storageType string) error {
	for _, reqCap := range reqCaps {
		if reqCap == nil {
			return fmt.Errorf("requested capability missing")
		}

		accessMode := reqCap.GetAccessMode()
		if accessMode == nil {
			return fmt.Errorf("requested capability access mode is missing")
		}

		var modeMatch bool
		for _, storageCap := range storageCaps {
			if accessMode.GetMode() == storageCap.GetAccessMode().GetMode() {
				modeMatch = true
			}
		}

		if !modeMatch {
			return fmt.Errorf("requested capability access mode is not supported")
		}

		if err := validateAccessType(reqCap.GetAccessType(), storageType); err != nil {
			return err
		}
	}

	return nil
}

// validateAccessType checks the requested AccessType against the storage type.
// A nil AccessType is accepted for backwards compatibility.
func validateAccessType(accessType any, storageType string) error {
	switch accessType.(type) {
	case nil, *csi.VolumeCapability_Mount:
		return nil
	case *csi.VolumeCapability_Block:
		if storageType != "block" {
			return fmt.Errorf("raw block volume capability is not supported for storage type %q", storageType)
		}
		return nil
	default:
		return fmt.Errorf("requested capability is not supported: %v", accessType)
	}
}

func getStorageBytes(capRange *csi.CapacityRange, sh *vultrstorage.VultrStorageHandler) (int64, error) {
	// return the csi capacity in bytes if present
	if capRange != nil {
		return capRange.GetRequiredBytes(), nil
	}

	// otherwise return the defaults
	if sh.DefaultSize != 0 {
		return sh.DefaultSize, nil
	}

	return 0, fmt.Errorf("default size unavailable for type %v storage %v disk", sh.StorageType, sh.DiskType)
}

func listAllBlockStorageSnapshots(ctx context.Context, client *govultr.Client, description string) ([]govultr.BlockStorageSnapshot, error) {
	var allSnapshots []govultr.BlockStorageSnapshot
	listOptions := &govultr.ListOptions{Description: description}

	for {
		snapshots, meta, _, err := client.BlockStorage.ListSnapshots(ctx, listOptions)
		if err != nil {
			return nil, err
		}

		allSnapshots = append(allSnapshots, snapshots...)

		if meta == nil || meta.Links == nil || meta.Links.Next == "" {
			break
		}

		listOptions.Cursor = meta.Links.Next
	}

	return allSnapshots, nil
}

func convertBlockStorageSnapshot(snapshot *govultr.BlockStorageSnapshot) *csi.Snapshot {
	if snapshot == nil {
		return nil
	}

	csiSnapshot := &csi.Snapshot{
		SnapshotId:     snapshot.ID,
		SourceVolumeId: snapshot.BlockID,
		SizeBytes:      int64(snapshot.Size),
		ReadyToUse:     strings.EqualFold(snapshot.State, "complete"),
	}

	if created, err := time.Parse("2006-01-02 15:04:05", snapshot.DateCreated); err == nil {
		csiSnapshot.CreationTime = timestamppb.New(created)
	}

	return csiSnapshot
}

func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}

	errMsg := err.Error()
	return strings.Contains(errMsg, "Not Found") ||
		strings.Contains(errMsg, "not found") ||
		strings.Contains(errMsg, "Invalid block storage ID") ||
		strings.Contains(errMsg, "invalid block storage ID") ||
		strings.Contains(errMsg, "Subscription ID Not Found") ||
		strings.Contains(errMsg, "404")
}

func (c *VultrControllerServer) getStorageByID(
	ctx context.Context,
	storageID string,
) (*vultrstorage.VultrStorageHandler, *vultrstorage.VultrStorage, error) {
	c.storageIndexMu.RLock()
	storageType := c.storageTypesByID[storageID]
	c.storageIndexMu.RUnlock()

	if storageType != "" {
		sh, err := vultrstorage.NewVultrStorageHandler(c.Driver.client, storageType, "", true)
		if err != nil {
			return nil, nil, err
		}
		storage, err := sh.Operations.Get(ctx, storageID)
		return sh, storage, err
	}

	sh, storage, err := vultrstorage.FindVultrStorageByID(ctx, c.Driver.client, storageID)
	if err == nil {
		c.indexStorage(storage)
	}
	return sh, storage, err
}

func (c *VultrControllerServer) getVolumeByName(ctx context.Context, name string) (*vultrstorage.VultrStorage, error) {
	c.storageIndexMu.RLock()
	storageID := c.volumeIDsByName[name]
	c.storageIndexMu.RUnlock()
	if storageID == "" {
		return nil, nil
	}

	_, storage, err := c.getStorageByID(ctx, storageID)
	if err == nil && storage.Label == name {
		return storage, nil
	}
	if err != nil && !isNotFoundError(err) {
		return nil, err
	}

	c.storageIndexMu.Lock()
	delete(c.volumeIDsByName, name)
	c.storageIndexMu.Unlock()
	return nil, nil
}

func (c *VultrControllerServer) indexStorage(storage *vultrstorage.VultrStorage) {
	if storage == nil {
		return
	}
	c.storageIndexMu.Lock()
	c.storageTypesByID[storage.ID] = storage.StorageType
	c.volumeIDsByName[storage.Label] = storage.ID
	c.storageIndexMu.Unlock()
}

func (c *VultrControllerServer) removeStorageFromIndex(storage *vultrstorage.VultrStorage) {
	c.storageIndexMu.Lock()
	delete(c.storageTypesByID, storage.ID)
	if c.volumeIDsByName[storage.Label] == storage.ID {
		delete(c.volumeIDsByName, storage.Label)
	}
	c.storageIndexMu.Unlock()
}
