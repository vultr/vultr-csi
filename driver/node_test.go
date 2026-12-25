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

// failingMounter is a FakeMounter whose Mount always fails.
type failingMounter struct {
	*mountutils.FakeMounter
}

func (f *failingMounter) Mount(source, target, fstype string, options []string) error {
	return errors.New("mount failed")
}

func newRawBlockPublishNode(t *testing.T, mounter mountutils.Interface) *VultrNodeServer {
	t.Helper()
	node := newTestNodeServer(t, mounter)
	node.isBlockDevice = func(string) (bool, error) { return true, nil }
	return node
}

func newPublishRequest(t *testing.T, storageType string, capability *csi.VolumeCapability) *csi.NodePublishVolumeRequest {
	t.Helper()
	dir := realPath(t, t.TempDir())
	return &csi.NodePublishVolumeRequest{
		VolumeId:          testVolumeID,
		StagingTargetPath: filepath.Join(dir, "staging"),
		TargetPath:        filepath.Join(dir, "publish", "pod-uid"),
		PublishContext: map[string]string{
			"mount_vol_name": testMountVolName,
			"storage_type":   storageType,
		},
		VolumeCapability: capability,
	}
}

func mountPointFor(mounter *mountutils.FakeMounter, target string) *mountutils.MountPoint {
	mps, _ := mounter.List()
	for i := range mps {
		if mps[i].Path == target {
			return &mps[i]
		}
	}
	return nil
}

func hasOption(opts []string, want string) bool {
	for _, opt := range opts {
		if opt == want {
			return true
		}
	}
	return false
}

func TestNodePublishVolumeRawBlockCreatesFileAndBindMounts(t *testing.T) {
	mounter := mountutils.NewFakeMounter(nil)
	node := newRawBlockPublishNode(t, mounter)
	req := newPublishRequest(t, "block", blockVolumeCapability())

	if _, err := node.NodePublishVolume(context.Background(), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	fi, err := os.Stat(req.TargetPath)
	if err != nil {
		t.Fatalf("expected target path to exist: %v", err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("expected target path to be a regular file, got mode %v", fi.Mode())
	}

	log := mounter.GetLog()
	if len(log) != 1 || log[0].Action != mountutils.FakeActionMount || log[0].Source != testDevicePath ||
		log[0].Target != req.TargetPath || log[0].FSType != "" {
		t.Fatalf("expected one bind mount of %q onto %q with empty fstype, got %+v", testDevicePath, req.TargetPath, log)
	}
	mp := mountPointFor(mounter, req.TargetPath)
	if mp == nil || !hasOption(mp.Opts, "bind") || hasOption(mp.Opts, "ro") {
		t.Fatalf("expected rw bind mount options, got %+v", mp)
	}
	if calls := fakeExecOf(node).CommandCalls; calls != 0 {
		t.Fatalf("expected no exec commands for raw block publish, got %d", calls)
	}
}

func TestNodePublishVolumeRawBlockReadOnlyAppendsRO(t *testing.T) {
	mounter := mountutils.NewFakeMounter(nil)
	node := newRawBlockPublishNode(t, mounter)
	req := newPublishRequest(t, "block", blockVolumeCapability())
	req.Readonly = true

	if _, err := node.NodePublishVolume(context.Background(), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mp := mountPointFor(mounter, req.TargetPath)
	if mp == nil || !hasOption(mp.Opts, "bind") || !hasOption(mp.Opts, "ro") {
		t.Fatalf("expected bind,ro mount options, got %+v", mp)
	}
}

func TestNodePublishVolumeRawBlockIsIdempotent(t *testing.T) {
	req := newPublishRequest(t, "block", blockVolumeCapability())
	if err := os.MkdirAll(filepath.Dir(req.TargetPath), 0750); err != nil {
		t.Fatalf("failed to create parent: %v", err)
	}
	if err := os.WriteFile(req.TargetPath, nil, 0600); err != nil {
		t.Fatalf("failed to create target file: %v", err)
	}
	mounter := mountutils.NewFakeMounter([]mountutils.MountPoint{{Device: testDevicePath, Path: req.TargetPath}})
	node := newRawBlockPublishNode(t, mounter)

	if _, err := node.NodePublishVolume(context.Background(), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if log := mounter.GetLog(); len(log) != 0 {
		t.Fatalf("expected no new mount actions on retry, got %+v", log)
	}
}

func TestNodePublishVolumeRawBlockCleansUpTargetFileOnMountFailure(t *testing.T) {
	node := newRawBlockPublishNode(t, &failingMounter{mountutils.NewFakeMounter(nil)})
	req := newPublishRequest(t, "block", blockVolumeCapability())

	_, err := node.NodePublishVolume(context.Background(), req)
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got: %v", err)
	}
	if _, err := os.Stat(req.TargetPath); !os.IsNotExist(err) {
		t.Fatalf("expected target file to be removed after mount failure, got: %v", err)
	}
}

func TestNodePublishVolumeRawBlockRejectsVFS(t *testing.T) {
	mounter := mountutils.NewFakeMounter(nil)
	node := newRawBlockPublishNode(t, mounter)
	req := newPublishRequest(t, "vfs", blockVolumeCapability())

	if _, err := node.NodePublishVolume(context.Background(), req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
	if _, err := os.Stat(req.TargetPath); !os.IsNotExist(err) {
		t.Fatalf("expected no target path to be created, got: %v", err)
	}
}

func TestNodePublishVolumeRawBlockMissingMountVolName(t *testing.T) {
	node := newRawBlockPublishNode(t, mountutils.NewFakeMounter(nil))
	req := newPublishRequest(t, "block", blockVolumeCapability())
	delete(req.PublishContext, "mount_vol_name")

	if _, err := node.NodePublishVolume(context.Background(), req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got: %v", err)
	}
}

func TestNodePublishVolumeRequiresArguments(t *testing.T) {
	node := newRawBlockPublishNode(t, mountutils.NewFakeMounter(nil))

	for name, mutate := range map[string]func(*csi.NodePublishVolumeRequest){
		"volume id":    func(r *csi.NodePublishVolumeRequest) { r.VolumeId = "" },
		"staging path": func(r *csi.NodePublishVolumeRequest) { r.StagingTargetPath = "" },
		"target path":  func(r *csi.NodePublishVolumeRequest) { r.TargetPath = "" },
		"capability":   func(r *csi.NodePublishVolumeRequest) { r.VolumeCapability = nil },
		"access type": func(r *csi.NodePublishVolumeRequest) {
			r.VolumeCapability = &csi.VolumeCapability{AccessMode: blockVolumeCapability().AccessMode}
		},
	} {
		req := newPublishRequest(t, "block", blockVolumeCapability())
		mutate(req)
		if _, err := node.NodePublishVolume(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("missing %s: expected InvalidArgument, got: %v", name, err)
		}
	}
}

func TestNodePublishVolumeFilesystemCreatesDirAndIsIdempotent(t *testing.T) {
	req := newPublishRequest(t, "block", mountVolumeCapability(""))
	if err := os.MkdirAll(req.StagingTargetPath, 0750); err != nil {
		t.Fatalf("failed to create staging path: %v", err)
	}
	mounter := mountutils.NewFakeMounter([]mountutils.MountPoint{{Device: testDevicePath, Path: req.StagingTargetPath, Type: "ext4"}})
	node := newTestNodeServer(t, mounter)

	for i := 0; i < 2; i++ {
		if _, err := node.NodePublishVolume(context.Background(), req); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
	}

	if fi, err := os.Stat(req.TargetPath); err != nil || !fi.IsDir() {
		t.Fatalf("expected target path to be a directory, got %v, %v", fi, err)
	}
	log := mounter.GetLog()
	// FakeMounter resolves a bind mount's source to the staged device
	if len(log) != 1 || log[0].Source != testDevicePath || log[0].Target != req.TargetPath || log[0].FSType != "ext4" {
		t.Fatalf("expected exactly one ext4 bind mount onto %q, got %+v", req.TargetPath, log)
	}
	if mp := mountPointFor(mounter, req.TargetPath); mp == nil || !hasOption(mp.Opts, "bind") {
		t.Fatalf("expected bind mount options, got %+v", mp)
	}
}

func TestNodeUnpublishVolumeRawBlockRemovesFile(t *testing.T) {
	req := newPublishRequest(t, "block", blockVolumeCapability())
	if err := os.MkdirAll(filepath.Dir(req.TargetPath), 0750); err != nil {
		t.Fatalf("failed to create parent: %v", err)
	}
	if err := os.WriteFile(req.TargetPath, nil, 0600); err != nil {
		t.Fatalf("failed to create target file: %v", err)
	}
	mounter := mountutils.NewFakeMounter([]mountutils.MountPoint{{Device: testDevicePath, Path: req.TargetPath}})
	node := newTestNodeServer(t, mounter)
	unpublish := &csi.NodeUnpublishVolumeRequest{VolumeId: req.VolumeId, TargetPath: req.TargetPath}

	for i := 0; i < 2; i++ {
		if _, err := node.NodeUnpublishVolume(context.Background(), unpublish); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
	}

	if _, err := os.Stat(req.TargetPath); !os.IsNotExist(err) {
		t.Fatalf("expected target file to be removed, got: %v", err)
	}
	log := mounter.GetLog()
	if len(log) != 1 || log[0].Action != mountutils.FakeActionUnmount || log[0].Target != req.TargetPath {
		t.Fatalf("expected exactly one unmount of %q, got %+v", req.TargetPath, log)
	}
}

func TestNodeUnpublishVolumeCleanupFailureReturnsInternal(t *testing.T) {
	target := realPath(t, t.TempDir())
	mounter := mountutils.NewFakeMounter(nil)
	mounter.MountCheckErrors = map[string]error{target: errors.New("mount check failed")}
	node := newTestNodeServer(t, mounter)

	_, err := node.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{VolumeId: testVolumeID, TargetPath: target})
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got: %v", err)
	}
}

func TestNodeUnstageVolumeRawBlockSucceeds(t *testing.T) {
	// kubelet creates the raw block staging directory; nothing is mounted on it
	staging := filepath.Join(realPath(t, t.TempDir()), "staging")
	if err := os.MkdirAll(staging, 0750); err != nil {
		t.Fatalf("failed to create staging path: %v", err)
	}
	mounter := mountutils.NewFakeMounter(nil)
	node := newTestNodeServer(t, mounter)
	req := &csi.NodeUnstageVolumeRequest{VolumeId: testVolumeID, StagingTargetPath: staging}

	for i := 0; i < 2; i++ {
		if _, err := node.NodeUnstageVolume(context.Background(), req); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
	}

	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("expected staging path to be removed, got: %v", err)
	}
	if log := mounter.GetLog(); len(log) != 0 {
		t.Fatalf("expected no mount actions, got %+v", log)
	}
}

func TestNodeUnstageVolumeCleanupFailureReturnsInternal(t *testing.T) {
	staging := realPath(t, t.TempDir())
	mounter := mountutils.NewFakeMounter(nil)
	mounter.MountCheckErrors = map[string]error{staging: errors.New("mount check failed")}
	node := newTestNodeServer(t, mounter)

	_, err := node.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{VolumeId: testVolumeID, StagingTargetPath: staging})
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got: %v", err)
	}
}

func TestNodeGetVolumeStatsRawBlock(t *testing.T) {
	const wantBytes int64 = 42949672960
	volumePath := filepath.Join(realPath(t, t.TempDir()), "pod-uid")
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))

	var sized []string
	node.isBlockDevice = func(string) (bool, error) { return true, nil }
	node.getBlockSizeBytes = func(path string) (int64, error) {
		sized = append(sized, path)
		return wantBytes, nil
	}

	resp, err := node.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: testVolumeID, VolumePath: volumePath})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(sized) != 1 || sized[0] != volumePath {
		t.Fatalf("expected getBlockSizeBytes(%q), got %v", volumePath, sized)
	}
	usage := resp.GetUsage()
	if len(usage) != 1 {
		t.Fatalf("expected exactly one usage entry for raw block, got %+v", usage)
	}
	if usage[0].GetUnit() != csi.VolumeUsage_BYTES || usage[0].GetTotal() != wantBytes ||
		usage[0].GetAvailable() != 0 || usage[0].GetUsed() != 0 {
		t.Fatalf("expected BYTES total=%d only, got %+v", wantBytes, usage[0])
	}
}

func TestNodeGetVolumeStatsRawBlockSizeErrorReturnsInternal(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))
	node.isBlockDevice = func(string) (bool, error) { return true, nil }
	node.getBlockSizeBytes = func(string) (int64, error) { return 0, errors.New("seek failed") }

	_, err := node.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: testVolumeID, VolumePath: t.TempDir()})
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got: %v", err)
	}
}

func TestNodeGetVolumeStatsNotFound(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))

	_, err := node.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
		VolumeId:   testVolumeID,
		VolumePath: filepath.Join(t.TempDir(), "missing"),
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound, got: %v", err)
	}
}

func TestNodeGetVolumeStatsFilesystem(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))

	resp, err := node.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: testVolumeID, VolumePath: t.TempDir()})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	usage := resp.GetUsage()
	if len(usage) != 2 {
		t.Fatalf("expected BYTES and INODES usage entries, got %+v", usage)
	}
	if usage[0].GetUnit() != csi.VolumeUsage_BYTES || usage[0].GetTotal() <= 0 {
		t.Fatalf("expected positive BYTES total, got %+v", usage[0])
	}
	if usage[1].GetUnit() != csi.VolumeUsage_INODES {
		t.Fatalf("expected INODES usage entry, got %+v", usage[1])
	}
}

func TestNodeExpandVolumeRawBlockViaCapability(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))
	node.isBlockDevice = func(string) (bool, error) {
		t.Fatal("device detection must not be needed when the capability is Block")
		return false, nil
	}

	resp, err := node.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
		VolumeId:         testVolumeID,
		VolumePath:       filepath.Join(t.TempDir(), "pod-uid"),
		VolumeCapability: blockVolumeCapability(),
		CapacityRange:    nil,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetCapacityBytes() != 0 {
		t.Fatalf("expected CapacityBytes=0 without a capacity range, got %d", resp.GetCapacityBytes())
	}
	if calls := fakeExecOf(node).CommandCalls; calls != 0 {
		t.Fatalf("expected no resize commands for raw block, got %d", calls)
	}
}

func TestNodeExpandVolumeRawBlockViaDeviceDetection(t *testing.T) {
	const wantBytes int64 = 85899345920
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))
	node.isBlockDevice = func(string) (bool, error) { return true, nil }
	node.getBlockSizeBytes = func(string) (int64, error) { return wantBytes, nil }

	resp, err := node.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
		VolumeId:      testVolumeID,
		VolumePath:    filepath.Join(t.TempDir(), "pod-uid"),
		CapacityRange: &csi.CapacityRange{RequiredBytes: 80 * gibiByte},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetCapacityBytes() != wantBytes {
		t.Fatalf("expected CapacityBytes=%d, got %d", wantBytes, resp.GetCapacityBytes())
	}
	if calls := fakeExecOf(node).CommandCalls; calls != 0 {
		t.Fatalf("expected no resize commands for raw block, got %d", calls)
	}
}

func TestNodeExpandVolumeNotFound(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))

	_, err := node.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
		VolumeId:   testVolumeID,
		VolumePath: filepath.Join(t.TempDir(), "missing"),
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound, got: %v", err)
	}
}

func TestNodeExpandVolumeFilesystemResizesMountedDevice(t *testing.T) {
	volumePath := realPath(t, t.TempDir())
	mounter := mountutils.NewFakeMounter([]mountutils.MountPoint{{Device: testDevicePath, Path: volumePath, Type: "ext4"}})
	node := newTestNodeServer(t, mounter)

	var commands [][]string
	scripted := func(output string) testingexec.FakeCommandAction {
		return func(cmd string, args ...string) exec.Cmd {
			commands = append(commands, append([]string{cmd}, args...))
			return testingexec.InitFakeCmd(&testingexec.FakeCmd{
				CombinedOutputScript: []testingexec.FakeAction{
					func() ([]byte, []byte, error) { return []byte(output), nil, nil },
				},
			}, cmd, args...)
		}
	}
	fakeExecOf(node).CommandScript = []testingexec.FakeCommandAction{
		scripted("DEVNAME=" + testDevicePath + "\nTYPE=ext4\n"), // blkid
		scripted(""), // resize2fs
	}

	resp, err := node.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
		VolumeId:         testVolumeID,
		VolumePath:       volumePath,
		VolumeCapability: mountVolumeCapability("ext4"),
		CapacityRange:    &csi.CapacityRange{RequiredBytes: 80 * gibiByte},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetCapacityBytes() != 80*gibiByte {
		t.Fatalf("expected CapacityBytes=%d, got %d", 80*gibiByte, resp.GetCapacityBytes())
	}
	if len(commands) != 2 || commands[1][0] != "resize2fs" || commands[1][1] != testDevicePath {
		t.Fatalf("expected resize2fs %s using the driver's mounter, got %v", testDevicePath, commands)
	}
}
