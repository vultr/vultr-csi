package driver

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/sirupsen/logrus"
	"github.com/vultr/govultr/v3"
	"github.com/vultr/vultr-csi/internal/vultrstorage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func NewFakeVultrControllerServer(testName string) *VultrControllerServer {
	client := newFakeClient()
	log := logrus.New().WithFields(logrus.Fields{
		"test": testName,
	})

	d := &VultrDriver{
		client:          client,
		isController:    true,
		log:             log,
		region:          "ewr",
		publishVolumeID: "c56c7b6e-15c2-445e-9a5d-1063ab5828ec",
	}

	return NewVultrControllerServer(d)
}

func TestControllerCreateBlockVolume(t *testing.T) {
	controller := NewFakeVultrControllerServer("create block volume")

	res, err := controller.CreateVolume(context.TODO(), &csi.CreateVolumeRequest{
		Name: "volume-test-name",
		Parameters: map[string]string{
			"storage_type": "block",
			"disk_type":    "hdd",
		},
		VolumeCapabilities: []*csi.VolumeCapability{
			{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
			},
		},
		// CapacityRange: &csi.CapacityRange{
		// 	RequiredBytes: 42949672960,
		// },
	})

	if err != nil {
		t.Errorf("got error, expected no error: %v", err)
	}

	expected := &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      "a35badcb-a4db-4171-9b9a-11910dfdb8f3",
			CapacityBytes: 42949672960,
			AccessibleTopology: []*csi.Topology{
				{
					Segments: map[string]string{
						"region": "ewr",
					},
				},
			},
		},
	}

	if !reflect.DeepEqual(res, expected) {
		t.Errorf("expected %+v got %+v", expected, res)
	}
}

func TestControllerDeleteBlockVolume(t *testing.T) {
	controller := NewFakeVultrControllerServer("delete block volume")
	fakeBlockStorage := controller.Driver.client.BlockStorage.(*fakeBS)
	fakeVFSStorage := controller.Driver.client.VirtualFileSystemStorage.(*fakeVFS)

	volumeID := "c56c7b6e-15c2-445e-9a5d-1063ab5828ec" //nolint:goconst
	res, err := controller.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{
		VolumeId: volumeID,
	})

	if err != nil {
		t.Errorf("Expected no error, got error : %v", err)
	}

	expected := &csi.DeleteVolumeResponse{}

	if !reflect.DeepEqual(res, expected) {
		t.Errorf("expected %+v got %+v", res, expected)
	}
	if fakeBlockStorage.listCalls != 0 || fakeVFSStorage.listCalls != 0 {
		t.Fatalf("expected delete by ID not to list storage, got %d block and %d VFS list calls", fakeBlockStorage.listCalls, fakeVFSStorage.listCalls)
	}
	if fakeBlockStorage.deleteCalls != 1 {
		t.Fatalf("expected one direct block storage deletion, got %d", fakeBlockStorage.deleteCalls)
	}
}

func TestControllerCreateVolumeRetryUsesCachedID(t *testing.T) {
	controller := NewFakeVultrControllerServer("retry create volume by cached ID")
	fakeBlockStorage := controller.Driver.client.BlockStorage.(*fakeBS)
	fakeBlockStorage.storages = []govultr.BlockStorage{{
		ID:        "existing-volume-id",
		Label:     "existing-volume-name",
		Region:    "ewr",
		SizeGB:    40,
		BlockType: "storage_opt",
	}}

	req := &csi.CreateVolumeRequest{
		Name: "existing-volume-name",
		Parameters: map[string]string{
			"storage_type": "block",
			"disk_type":    "hdd",
		},
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
	}

	if _, err := controller.CreateVolume(context.Background(), req); err != nil {
		t.Fatalf("expected initial create retry lookup to succeed: %v", err)
	}
	blockListCalls := fakeBlockStorage.listCalls
	fakeVFSStorage := controller.Driver.client.VirtualFileSystemStorage.(*fakeVFS)
	vfsListCalls := fakeVFSStorage.listCalls

	if _, err := controller.CreateVolume(context.Background(), req); err != nil {
		t.Fatalf("expected cached create retry lookup to succeed: %v", err)
	}
	if fakeBlockStorage.listCalls != blockListCalls || fakeVFSStorage.listCalls != vfsListCalls {
		t.Fatalf("expected cached ID retry not to list storage")
	}
}

func TestControllerCreateBlockVolumeFromSnapshot(t *testing.T) {
	controller := NewFakeVultrControllerServer("create block volume from snapshot")

	res, err := controller.CreateVolume(context.TODO(), &csi.CreateVolumeRequest{
		Name: "volume-test-name",
		Parameters: map[string]string{
			"storage_type": "block",
			"disk_type":    "hdd",
		},
		VolumeCapabilities: []*csi.VolumeCapability{
			{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
			},
		},
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{
					SnapshotId: "cb676a46-66fd-4dfb-b839-443f2e6c0b60",
				},
			},
		},
	})

	if err != nil {
		t.Errorf("got error, expected no error: %v", err)
	}

	expected := &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      "a35badcb-a4db-4171-9b9a-11910dfdb8f3",
			CapacityBytes: 42949672960,
			ContentSource: &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Snapshot{
					Snapshot: &csi.VolumeContentSource_SnapshotSource{
						SnapshotId: "cb676a46-66fd-4dfb-b839-443f2e6c0b60",
					},
				},
			},
			AccessibleTopology: []*csi.Topology{
				{
					Segments: map[string]string{
						"region": "ewr",
					},
				},
			},
		},
	}

	if !reflect.DeepEqual(res, expected) {
		t.Errorf("expected %+v got %+v", expected, res)
	}

	fakeBlockStorage := controller.Driver.client.BlockStorage.(*fakeBS)
	if fakeBlockStorage.lastCreateReq == nil || fakeBlockStorage.lastCreateReq.SnapshotID != "cb676a46-66fd-4dfb-b839-443f2e6c0b60" {
		t.Fatalf("expected snapshot ID in block storage create request, got %+v", fakeBlockStorage.lastCreateReq)
	}
}

func TestControllerCreateBlockVolumeFromSnapshotIsIdempotent(t *testing.T) {
	controller := NewFakeVultrControllerServer("retry block volume from snapshot")
	fakeBlockStorage := controller.Driver.client.BlockStorage.(*fakeBS)
	fakeBlockStorage.storages = []govultr.BlockStorage{{
		ID:         "restored-volume-id",
		Label:      "restored-volume-name",
		Region:     "ewr",
		SizeGB:     40,
		BlockType:  "storage_opt",
		SnapshotID: "cb676a46-66fd-4dfb-b839-443f2e6c0b60",
	}}

	source := &csi.VolumeContentSource{
		Type: &csi.VolumeContentSource_Snapshot{
			Snapshot: &csi.VolumeContentSource_SnapshotSource{
				SnapshotId: "cb676a46-66fd-4dfb-b839-443f2e6c0b60",
			},
		},
	}
	res, err := controller.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: "restored-volume-name",
		Parameters: map[string]string{
			"storage_type": "block",
			"disk_type":    "hdd",
		},
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
		VolumeContentSource: source,
	})
	if err != nil {
		t.Fatalf("expected retry to succeed: %v", err)
	}
	if fakeBlockStorage.lastCreateReq != nil {
		t.Fatalf("expected retry not to create another volume, got %+v", fakeBlockStorage.lastCreateReq)
	}
	if res.Volume.VolumeId != "restored-volume-id" || !reflect.DeepEqual(res.Volume.ContentSource, source) {
		t.Fatalf("expected existing restored volume and content source, got %+v", res.Volume)
	}
}

func TestControllerCreateSnapshot(t *testing.T) {
	controller := NewFakeVultrControllerServer("create snapshot")
	fakeBlockStorage := controller.Driver.client.BlockStorage.(*fakeBS)

	res, err := controller.CreateSnapshot(context.Background(), &csi.CreateSnapshotRequest{
		Name:           "new-snapshot-test-name",
		SourceVolumeId: "c56c7b6e-15c2-445e-9a5d-1063ab5828ec",
	})

	if err != nil {
		t.Errorf("Expected no error, got error : %v", err)
	}

	createdAt, _ := time.Parse("2006-01-02 15:04:05", "2026-07-17 16:46:05")
	expected := &csi.CreateSnapshotResponse{
		Snapshot: &csi.Snapshot{
			SnapshotId:     "cb676a46-66fd-4dfb-b839-443f2e6c0b60",
			SourceVolumeId: "c56c7b6e-15c2-445e-9a5d-1063ab5828ec",
			SizeBytes:      10737418240,
			CreationTime:   timestamppb.New(createdAt),
			ReadyToUse:     true,
		},
	}

	if !reflect.DeepEqual(res, expected) {
		t.Errorf("expected %+v got %+v", expected, res)
	}
	if fakeBlockStorage.lastSnapshotListOptions == nil || fakeBlockStorage.lastSnapshotListOptions.Description != "new-snapshot-test-name" {
		t.Fatalf("expected snapshot idempotency lookup to filter by name, got %+v", fakeBlockStorage.lastSnapshotListOptions)
	}
}

func TestControllerDeleteSnapshot(t *testing.T) {
	controller := NewFakeVultrControllerServer("delete snapshot")

	res, err := controller.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{
		SnapshotId: "cb676a46-66fd-4dfb-b839-443f2e6c0b60",
	})

	if err != nil {
		t.Errorf("Expected no error, got error : %v", err)
	}

	expected := &csi.DeleteSnapshotResponse{}

	if !reflect.DeepEqual(res, expected) {
		t.Errorf("expected %+v got %+v", expected, res)
	}
}

func TestControllerListSnapshots(t *testing.T) {
	controller := NewFakeVultrControllerServer("list snapshots")

	res, err := controller.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{
		SourceVolumeId: "c56c7b6e-15c2-445e-9a5d-1063ab5828ec",
	})

	if err != nil {
		t.Errorf("Expected no error, got error : %v", err)
	}

	createdAt, _ := time.Parse("2006-01-02 15:04:05", "2026-07-17 16:46:05")
	expected := &csi.ListSnapshotsResponse{
		Entries: []*csi.ListSnapshotsResponse_Entry{
			{
				Snapshot: &csi.Snapshot{
					SnapshotId:     "cb676a46-66fd-4dfb-b839-443f2e6c0b60",
					SourceVolumeId: "c56c7b6e-15c2-445e-9a5d-1063ab5828ec",
					SizeBytes:      10737418240,
					CreationTime:   timestamppb.New(createdAt),
					ReadyToUse:     true,
				},
			},
		},
	}

	if !reflect.DeepEqual(res, expected) {
		t.Errorf("expected %+v got %+v", expected, res)
	}
}

func TestControllerListSnapshotsRejectsNegativeMaxEntries(t *testing.T) {
	controller := NewFakeVultrControllerServer("list snapshots with invalid max entries")

	_, err := controller.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{MaxEntries: -1})
	if err == nil {
		t.Fatal("expected an error for negative max entries")
	}
}

func TestControllerPublishBlockVolume(t *testing.T) {
	controller := NewFakeVultrControllerServer("publish block volume")
	fakeBlockStorage := controller.Driver.client.BlockStorage.(*fakeBS)

	nodeID := "245bb2fe-b55c-44a0-9a1e-ab80e4b5f088" //nolint:goconst
	volumeID := "c56c7b6e-15c2-445e-9a5d-1063ab5828ec"

	res, err := controller.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		NodeId:   nodeID,
		VolumeId: volumeID,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	})

	if err != nil {
		t.Errorf("Expected no error, got error : %v", err)
	}

	expected := &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{
			"mount_vol_name": "test-mount-3",
			"storage_type":   "block",
		},
	}

	if !reflect.DeepEqual(res, expected) {
		t.Errorf("expected %+v got %+v", res, expected)
	}
	if fakeBlockStorage.getCalls != 1 {
		t.Fatalf("expected storage discovery to reuse its GET result, got %d GET calls", fakeBlockStorage.getCalls)
	}
}

func TestControllerUnpublishBlockVolume(t *testing.T) {
	controller := NewFakeVultrControllerServer("unpublish block volume")

	nodeID := "c56c7b6e-15c2-445e-9a5d-1063ab5828ec"
	volumeID := "245bb2fe-b55c-44a0-9a1e-ab80e4b5f088"

	res, err := controller.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
		NodeId:   nodeID,
		VolumeId: volumeID,
	})

	if err != nil {
		t.Errorf("Expected no error, got error : %v", err)
	}

	expected := &csi.ControllerUnpublishVolumeResponse{}

	if !reflect.DeepEqual(res, expected) {
		t.Errorf("expected %+v got %+v", res, expected)
	}
}

func rawBlockCapability(mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
	}
}

func mountCapability(mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
	}
}

func TestControllerCreateBlockVolumeWithRawBlockCapability(t *testing.T) {
	controller := NewFakeVultrControllerServer("create raw block volume")

	res, err := controller.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: "raw-block-vol",
		Parameters: map[string]string{
			"storage_type": "block",
			"disk_type":    "nvme",
		},
		VolumeCapabilities: []*csi.VolumeCapability{
			rawBlockCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
		},
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if res.GetVolume().GetVolumeId() == "" {
		t.Fatalf("expected volume ID in response, got: %+v", res)
	}
}

func TestControllerCreateVFSVolumeRejectsRawBlockCapability(t *testing.T) {
	controller := NewFakeVultrControllerServer("reject raw block on vfs")

	_, err := controller.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: "vfs-block-vol",
		Parameters: map[string]string{
			"storage_type": "vfs",
			"disk_type":    "nvme",
		},
		VolumeCapabilities: []*csi.VolumeCapability{
			rawBlockCapability(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
		},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
}

func TestControllerValidateVolumeCapabilities(t *testing.T) {
	const volumeID = "c56c7b6e-15c2-445e-9a5d-1063ab5828ec"

	tests := []struct {
		name          string
		storageType   string
		diskType      string
		cap           *csi.VolumeCapability
		wantConfirmed bool
	}{
		{
			name:          "block storage accepts raw block",
			storageType:   "block",
			diskType:      "nvme",
			cap:           rawBlockCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			wantConfirmed: true,
		},
		{
			name:          "block storage accepts mount",
			storageType:   "block",
			diskType:      "nvme",
			cap:           mountCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			wantConfirmed: true,
		},
		{
			name:          "block storage rejects unsupported access mode",
			storageType:   "block",
			diskType:      "nvme",
			cap:           mountCapability(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			wantConfirmed: false,
		},
		{
			name:          "vfs storage rejects raw block",
			storageType:   "vfs",
			diskType:      "nvme",
			cap:           rawBlockCapability(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			wantConfirmed: false,
		},
		{
			name:          "vfs storage accepts mount",
			storageType:   "vfs",
			diskType:      "nvme",
			cap:           mountCapability(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			wantConfirmed: true,
		},
		{
			name:          "empty parameters resolves volume by ID",
			cap:           rawBlockCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			wantConfirmed: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			controller := NewFakeVultrControllerServer(tc.name)
			params := map[string]string{}
			if tc.storageType != "" {
				params["storage_type"] = tc.storageType
			}
			if tc.diskType != "" {
				params["disk_type"] = tc.diskType
			}
			resp, err := controller.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           volumeID,
				Parameters:         params,
				VolumeCapabilities: []*csi.VolumeCapability{tc.cap},
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantConfirmed {
				if resp.GetConfirmed() == nil {
					t.Fatalf("expected Confirmed response, got message=%q", resp.GetMessage())
				}
				if !reflect.DeepEqual(resp.GetConfirmed().GetVolumeCapabilities(), []*csi.VolumeCapability{tc.cap}) {
					t.Fatalf("expected confirmed capabilities to echo request, got %+v", resp.GetConfirmed().GetVolumeCapabilities())
				}
			}
			if !tc.wantConfirmed {
				if resp.GetConfirmed() != nil {
					t.Fatalf("expected unconfirmed response, got Confirmed=%+v", resp.GetConfirmed())
				}
				if resp.GetMessage() == "" {
					t.Fatal("expected a message explaining why capabilities were not confirmed")
				}
			}
		})
	}
}

func TestControllerValidateVolumeCapabilitiesRequiresCapabilities(t *testing.T) {
	controller := NewFakeVultrControllerServer("validate requires capabilities")

	_, err := controller.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "c56c7b6e-15c2-445e-9a5d-1063ab5828ec",
		VolumeCapabilities: []*csi.VolumeCapability{},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
}

func TestControllerPublishVFSVolumeRejectsRawBlockCapability(t *testing.T) {
	controller := NewFakeVultrControllerServer("reject raw block publish on vfs")
	volumeID := "c56c7b6e-15c2-445e-9a5d-1063ab5828ec"
	controller.indexStorage(&vultrstorage.VultrStorage{ID: volumeID, Label: "test-vfs", StorageType: "vfs"})

	_, err := controller.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		NodeId:           "245bb2fe-b55c-44a0-9a1e-ab80e4b5f088",
		VolumeId:         volumeID,
		VolumeCapability: rawBlockCapability(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
}

func TestControllerPublishBlockVolumeWithRawBlockCapability(t *testing.T) {
	controller := NewFakeVultrControllerServer("publish raw block volume")

	res, err := controller.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		NodeId:           "245bb2fe-b55c-44a0-9a1e-ab80e4b5f088",
		VolumeId:         "c56c7b6e-15c2-445e-9a5d-1063ab5828ec",
		VolumeCapability: rawBlockCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if res.GetPublishContext()["storage_type"] != "block" {
		t.Fatalf("expected block storage publish context, got %+v", res.GetPublishContext())
	}
}

func TestControllerExpandVolumeNodeExpansionRequired(t *testing.T) {
	tests := []struct {
		name              string
		cap               *csi.VolumeCapability
		wantNodeExpansion bool
	}{
		{
			name:              "filesystem block storage requires node expansion",
			cap:               mountCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			wantNodeExpansion: true,
		},
		{
			name:              "raw block storage skips node expansion",
			cap:               rawBlockCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			wantNodeExpansion: false,
		},
		{
			name:              "nil capability defaults to node expansion for block storage",
			cap:               nil,
			wantNodeExpansion: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			controller := NewFakeVultrControllerServer(tc.name)
			resp, err := controller.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{
				VolumeId: "c56c7b6e-15c2-445e-9a5d-1063ab5828ec",
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 80 * gibiByte,
				},
				VolumeCapability: tc.cap,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.GetCapacityBytes() != 80*gibiByte {
				t.Fatalf("expected CapacityBytes=%d, got %d", 80*gibiByte, resp.GetCapacityBytes())
			}
			if resp.GetNodeExpansionRequired() != tc.wantNodeExpansion {
				t.Fatalf("expected NodeExpansionRequired=%v, got %v", tc.wantNodeExpansion, resp.GetNodeExpansionRequired())
			}
		})
	}
}
