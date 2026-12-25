package driver

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
	mountutils "k8s.io/mount-utils"
)

func newTestNodeServer(t *testing.T, mounter mountutils.Interface) *VultrNodeServer {
	t.Helper()
	d := &VultrDriver{
		name:    DefaultDriverName,
		nodeID:  "test-node-id",
		region:  "ewr",
		log:     logrus.New().WithField("test", t.Name()),
		mounter: &mountutils.SafeFormatAndMount{Interface: mounter},
	}
	return NewVultrNodeDriver(d)
}

func TestNewVultrNodeDriverWiresDefaultSeams(t *testing.T) {
	node := newTestNodeServer(t, mountutils.NewFakeMounter(nil))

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
