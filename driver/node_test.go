package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mountutils "k8s.io/mount-utils"
	"k8s.io/utils/exec"
	testingexec "k8s.io/utils/exec/testing"
)

const (
	testVolumeID     = "c56c7b6e-15c2-445e-9a5d-1063ab5828ec"
	testMountVolName = "serial-123"
	testDevicePath   = "/dev/vdb"
)

// newTestNodeServer builds a node server backed by the given mounter and an
// empty FakeExec: any attempt to run blkid/mkfs/resize2fs panics with "ran out
// of Command() actions" unless a test scripts it. Device discovery seams are
// stubbed so tests never touch /dev or /sys.
func newTestNodeServer(t *testing.T, mounter mountutils.Interface) *VultrNodeServer {
	t.Helper()
	fakeExec := &testingexec.FakeExec{}
	d := &VultrDriver{
		name:    DefaultDriverName,
		nodeID:  "test-node-id",
		region:  "ewr",
		log:     logrus.New().WithField("test", t.Name()),
		mounter: &mountutils.SafeFormatAndMount{Interface: mounter, Exec: fakeExec},
		resizer: mountutils.NewResizeFs(fakeExec),
	}
	node := NewVultrNodeDriver(d)
	node.linkBySerial = func(string) error { return nil }
	node.resolveDevicePath = func(string) (string, error) { return testDevicePath, nil }
	return node
}

// realPath returns a symlink-free temp path so it matches FakeMounter's
// EvalSymlinks-normalized MountPoint paths.
func realPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("failed to resolve %q: %v", path, err)
	}
	return resolved
}

func blockVolumeCapability() *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

func mountVolumeCapability(fsType string) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: fsType}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

func fakeExecOf(node *VultrNodeServer) *testingexec.FakeExec {
	return node.Driver.mounter.Exec.(*testingexec.FakeExec)
}

func TestNewVultrNodeDriverWiresDefaultSeams(t *testing.T) {
	node := NewVultrNodeDriver(&VultrDriver{})

	if node.linkBySerial == nil || node.resolveDevicePath == nil || node.isBlockDevice == nil || node.getBlockSizeBytes == nil {
		t.Fatalf("expected all OS seams to be wired by default, got %+v", node)
	}
}

func TestResolveDevicePathIn(t *testing.T) {
	dir := t.TempDir()
	device := filepath.Join(dir, "vdb")
	if err := os.WriteFile(device, nil, 0600); err != nil {
		t.Fatalf("failed to create fake device: %v", err)
	}
	if err := os.Symlink(device, filepath.Join(dir, diskPrefix+"serial-123")); err != nil {
		t.Fatalf("failed to create symlink: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, diskPrefix+"dangling")); err != nil {
		t.Fatalf("failed to create dangling symlink: %v", err)
	}

	got, err := resolveDevicePathIn(dir, "serial-123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != device {
		t.Fatalf("expected %q, got %q", device, got)
	}

	if _, err := resolveDevicePathIn(dir, "missing"); err == nil {
		t.Fatal("expected error for missing symlink")
	}
	if _, err := resolveDevicePathIn(dir, "dangling"); err == nil {
		t.Fatal("expected error for dangling symlink")
	}
}

func TestDefaultGetBlockSizeBytes(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "fakeblk")
	const wantSize int64 = 4096
	if err := os.WriteFile(tmpFile, make([]byte, wantSize), 0600); err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}

	got, err := defaultGetBlockSizeBytes(tmpFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != wantSize {
		t.Fatalf("expected size %d, got %d", wantSize, got)
	}

	if _, err := defaultGetBlockSizeBytes(filepath.Join(t.TempDir(), "missing")); !os.IsNotExist(err) {
		t.Fatalf("expected not-exist error, got: %v", err)
	}
}

func TestDefaultIsBlockDevice(t *testing.T) {
	dir := t.TempDir()
	regFile := filepath.Join(dir, "regular")
	if err := os.WriteFile(regFile, []byte("x"), 0600); err != nil {
		t.Fatalf("failed to write file: %v", err)
	}

	for _, path := range []string{regFile, dir, os.DevNull} {
		isBlk, err := defaultIsBlockDevice(path)
		if err != nil {
			t.Fatalf("unexpected error for %q: %v", path, err)
		}
		if isBlk {
			t.Fatalf("expected %q not to be a block device", path)
		}
	}

	if _, err := defaultIsBlockDevice(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
		t.Fatalf("expected not-exist error, got: %v", err)
	}
}

func newStageRequest(t *testing.T, storageType, mountVolName string, capability *csi.VolumeCapability) *csi.NodeStageVolumeRequest {
	t.Helper()
	return &csi.NodeStageVolumeRequest{
		VolumeId:          testVolumeID,
		StagingTargetPath: filepath.Join(realPath(t, t.TempDir()), "staging"),
		PublishContext: map[string]string{
			"mount_vol_name": mountVolName,
			"storage_type":   storageType,
		},
		VolumeCapability: capability,
	}
}

func TestNodeStageVolumeRawBlockSkipsFormatAndMount(t *testing.T) {
	mounter := mountutils.NewFakeMounter(nil)
	node := newTestNodeServer(t, mounter)

	var linked, resolved, inspected []string
	node.linkBySerial = func(serial string) error {
		linked = append(linked, serial)
		return nil
	}
	node.resolveDevicePath = func(name string) (string, error) {
		resolved = append(resolved, name)
		return testDevicePath, nil
	}
	node.isBlockDevice = func(path string) (bool, error) {
		inspected = append(inspected, path)
		return true, nil
	}

	for _, storageType := range []string{"block", ""} {
		req := newStageRequest(t, storageType, testMountVolName, blockVolumeCapability())
		if _, err := node.NodeStageVolume(context.Background(), req); err != nil {
			t.Fatalf("storage_type=%q: unexpected error: %v", storageType, err)
		}
		if _, err := os.Stat(req.StagingTargetPath); !os.IsNotExist(err) {
			t.Fatalf("storage_type=%q: expected raw block staging not to create the staging path, got: %v", storageType, err)
		}
	}

	if len(linked) != 2 || linked[0] != testMountVolName {
		t.Fatalf("expected linkBySerial(%q) per call, got %v", testMountVolName, linked)
	}
	if len(resolved) != 2 || resolved[0] != testMountVolName {
		t.Fatalf("expected resolveDevicePath(%q) per call, got %v", testMountVolName, resolved)
	}
	if len(inspected) != 2 || inspected[0] != testDevicePath {
		t.Fatalf("expected isBlockDevice(%q) per call, got %v", testDevicePath, inspected)
	}
	if log := mounter.GetLog(); len(log) != 0 {
		t.Fatalf("expected no mount actions for raw block staging, got %+v", log)
	}
	if calls := fakeExecOf(node).CommandCalls; calls != 0 {
		t.Fatalf("expected no format/exec commands for raw block staging, got %d", calls)
	}
}

func TestNodeStageVolumeRawBlockMissingMountVolNameReturnsInvalidArgument(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))

	_, err := node.NodeStageVolume(context.Background(), newStageRequest(t, "block", "", blockVolumeCapability()))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
}

func TestNodeStageVolumeRawBlockRejectsVFS(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))
	node.linkBySerial = func(string) error {
		t.Fatal("linkBySerial must not be called for vfs")
		return nil
	}

	_, err := node.NodeStageVolume(context.Background(), newStageRequest(t, "vfs", "42", blockVolumeCapability()))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
}

func TestNodeStageVolumeRawBlockFailsIfDeviceLinkFails(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))
	node.linkBySerial = func(string) error { return errors.New("no such serial") }

	_, err := node.NodeStageVolume(context.Background(), newStageRequest(t, "block", testMountVolName, blockVolumeCapability()))
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got: %v", err)
	}
}

func TestNodeStageVolumeRawBlockFailsIfDeviceMissing(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))
	node.resolveDevicePath = func(string) (string, error) { return "", os.ErrNotExist }

	_, err := node.NodeStageVolume(context.Background(), newStageRequest(t, "block", testMountVolName, blockVolumeCapability()))
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got: %v", err)
	}
}

func TestNodeStageVolumeRawBlockFailsIfNotBlockDevice(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))
	node.isBlockDevice = func(string) (bool, error) { return false, nil }

	_, err := node.NodeStageVolume(context.Background(), newStageRequest(t, "block", testMountVolName, blockVolumeCapability()))
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got: %v", err)
	}
}

func TestNodeStageVolumeRejectsNilAccessType(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))
	capability := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}

	_, err := node.NodeStageVolume(context.Background(), newStageRequest(t, "block", testMountVolName, capability))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
}

func TestNodeStageVolumeRequiresArguments(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))

	for name, mutate := range map[string]func(*csi.NodeStageVolumeRequest){
		"volume id":    func(r *csi.NodeStageVolumeRequest) { r.VolumeId = "" },
		"staging path": func(r *csi.NodeStageVolumeRequest) { r.StagingTargetPath = "" },
		"capability":   func(r *csi.NodeStageVolumeRequest) { r.VolumeCapability = nil },
	} {
		req := newStageRequest(t, "block", testMountVolName, blockVolumeCapability())
		mutate(req)
		if _, err := node.NodeStageVolume(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("missing %s: expected InvalidArgument, got: %v", name, err)
		}
	}
}

func TestNodeStageVolumeFilesystemFormatsAndMounts(t *testing.T) {
	mounter := mountutils.NewFakeMounter(nil)
	node := newTestNodeServer(t, mounter)
	fakeExec := fakeExecOf(node)
	fakeExec.CommandScript = []testingexec.FakeCommandAction{
		// blkid exit status 2: device is unformatted
		func(cmd string, args ...string) exec.Cmd {
			return testingexec.InitFakeCmd(&testingexec.FakeCmd{
				CombinedOutputScript: []testingexec.FakeAction{
					func() ([]byte, []byte, error) { return nil, nil, testingexec.FakeExitError{Status: 2} },
				},
			}, cmd, args...)
		},
		// mkfs.ext4 succeeds
		func(cmd string, args ...string) exec.Cmd {
			return testingexec.InitFakeCmd(&testingexec.FakeCmd{
				CombinedOutputScript: []testingexec.FakeAction{
					func() ([]byte, []byte, error) { return nil, nil, nil },
				},
			}, cmd, args...)
		},
	}

	req := newStageRequest(t, "block", testMountVolName, mountVolumeCapability(""))
	if _, err := node.NodeStageVolume(context.Background(), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if fi, err := os.Stat(req.StagingTargetPath); err != nil || !fi.IsDir() {
		t.Fatalf("expected staging path to be created as a directory, got %v, %v", fi, err)
	}
	if fakeExec.CommandCalls != 2 {
		t.Fatalf("expected blkid and mkfs to run, got %d commands", fakeExec.CommandCalls)
	}
	log := mounter.GetLog()
	wantSource := filepath.Join(diskPath, diskPrefix+testMountVolName)
	if len(log) != 1 || log[0].Source != wantSource || log[0].Target != req.StagingTargetPath || log[0].FSType != "ext4" {
		t.Fatalf("expected one ext4 mount of %q onto %q, got %+v", wantSource, req.StagingTargetPath, log)
	}
}

func TestNodeStageVolumeFilesystemIdempotentWithSymlink(t *testing.T) {
	req := newStageRequest(t, "block", testMountVolName, mountVolumeCapability("ext4"))
	if err := os.MkdirAll(req.StagingTargetPath, 0750); err != nil {
		t.Fatalf("failed to create staging path: %v", err)
	}
	// /proc/mounts reports the canonical device, not the by-id symlink
	mounter := mountutils.NewFakeMounter([]mountutils.MountPoint{{Device: testDevicePath, Path: req.StagingTargetPath, Type: "ext4"}})
	node := newTestNodeServer(t, mounter)

	if _, err := node.NodeStageVolume(context.Background(), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if log := mounter.GetLog(); len(log) != 0 {
		t.Fatalf("expected no new mount actions on retry, got %+v", log)
	}
	if calls := fakeExecOf(node).CommandCalls; calls != 0 {
		t.Fatalf("expected no format/exec commands on retry, got %d", calls)
	}
}

func TestNodeStageVolumeVFSMountsAndIsIdempotent(t *testing.T) {
	mounter := mountutils.NewFakeMounter(nil)
	node := newTestNodeServer(t, mounter)
	req := newStageRequest(t, "vfs", "42", mountVolumeCapability(""))

	for i := 0; i < 2; i++ {
		if _, err := node.NodeStageVolume(context.Background(), req); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
	}

	log := mounter.GetLog()
	if len(log) != 1 || log[0].Source != "42" || log[0].Target != req.StagingTargetPath || log[0].FSType != "virtiofs" {
		t.Fatalf("expected exactly one virtiofs mount of tag 42, got %+v", log)
	}
}

func TestNodeStageVolumeRejectsUnknownStorageType(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))

	_, err := node.NodeStageVolume(context.Background(), newStageRequest(t, "nfs", testMountVolName, mountVolumeCapability("")))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
}
