package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPrepareAssets(t *testing.T) {
	layout, kernelSource, rootFSSource := testAssetLayout(t)
	var chowned []string
	err := layout.prepareAssets(kernelSource, rootFSSource, 1000, 1001, func(path string, uid, gid int) error {
		if uid != 1000 || gid != 1001 {
			t.Errorf("ownership = %d:%d, want 1000:1001", uid, gid)
		}
		chowned = append(chowned, path)
		return nil
	})
	if err != nil {
		t.Fatalf("prepareAssets() error = %v", err)
	}

	assertFile(t, layout.HostKernelImage, "kernel", 0o400)
	assertFile(t, layout.HostRootFSImage, "rootfs-template", 0o600)
	assertFile(t, layout.RuntimeManifest, `{"schema_version":1,"owner":"fire-fuse","vm_id":"vm-test"}`+"\n", 0o600)
	if err := layout.ValidateRuntimeManifest(); err != nil {
		t.Errorf("ValidateRuntimeManifest() error = %v", err)
	}
	wantChowned := []string{
		layout.HostKernelImage,
		layout.HostRootFSImage,
		layout.RootDir,
		filepath.Dir(layout.HostAPISocket),
	}
	if !reflect.DeepEqual(chowned, wantChowned) {
		t.Errorf("chowned paths = %#v, want %#v", chowned, wantChowned)
	}

	if err := os.WriteFile(layout.HostRootFSImage, []byte("guest-write"), 0o600); err != nil {
		t.Fatalf("WriteFile(rootfs copy) error = %v", err)
	}
	contents, err := os.ReadFile(rootFSSource)
	if err != nil {
		t.Fatalf("ReadFile(rootfs source) error = %v", err)
	}
	if string(contents) != "rootfs-template" {
		t.Errorf("rootfs source = %q, want unchanged template", contents)
	}
}

func TestPrepareAssetsRefusesExistingJail(t *testing.T) {
	layout, kernelSource, rootFSSource := testAssetLayout(t)
	if err := os.MkdirAll(layout.VMDir, 0o750); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	sentinel := filepath.Join(layout.VMDir, "keep")
	if err := os.WriteFile(sentinel, []byte("existing"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	err := layout.prepareAssets(kernelSource, rootFSSource, 1000, 1000, func(string, int, int) error { return nil })
	if !errors.Is(err, ErrJailAlreadyExists) {
		t.Fatalf("prepareAssets() error = %v, want ErrJailAlreadyExists", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("existing jail was modified: %v", err)
	}
}

func TestPrepareAssetsCleansPartialJailOnFailure(t *testing.T) {
	layout, kernelSource, rootFSSource := testAssetLayout(t)
	wantErr := errors.New("chown failed")

	err := layout.prepareAssets(kernelSource, rootFSSource, 1000, 1000, func(string, int, int) error {
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("prepareAssets() error = %v, want chown error", err)
	}
	if _, err := os.Stat(layout.VMDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("partial VM directory still exists: %v", err)
	}
}

func TestPrepareAssetsRejectsInvalidInputsBeforeCreatingJail(t *testing.T) {
	layout, kernelSource, rootFSSource := testAssetLayout(t)
	tests := []struct {
		name   string
		kernel string
		rootfs string
		uid    int
		gid    int
		want   error
	}{
		{name: "root UID", kernel: kernelSource, rootfs: rootFSSource, uid: 0, gid: 1000, want: ErrInvalidJailIdentity},
		{name: "root GID", kernel: kernelSource, rootfs: rootFSSource, uid: 1000, gid: 0, want: ErrInvalidJailIdentity},
		{name: "relative kernel", kernel: "vmlinux", rootfs: rootFSSource, uid: 1000, gid: 1000, want: ErrInvalidAsset},
		{name: "missing rootfs", kernel: kernelSource, rootfs: filepath.Join(filepath.Dir(rootFSSource), "missing"), uid: 1000, gid: 1000, want: ErrInvalidAsset},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := layout.prepareAssets(test.kernel, test.rootfs, test.uid, test.gid, func(string, int, int) error { return nil })
			if !errors.Is(err, test.want) {
				t.Fatalf("prepareAssets() error = %v, want %v", err, test.want)
			}
			if _, err := os.Stat(layout.VMDir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("VM directory was created: %v", err)
			}
		})
	}
}

func TestCleanupRemovesOnlyVMDirectory(t *testing.T) {
	layout, kernelSource, rootFSSource := testAssetLayout(t)
	if err := layout.prepareAssets(kernelSource, rootFSSource, 1000, 1000, func(string, int, int) error { return nil }); err != nil {
		t.Fatalf("prepareAssets() error = %v", err)
	}
	sibling := filepath.Join(filepath.Dir(layout.VMDir), "keep")
	if err := os.WriteFile(sibling, []byte("sibling"), 0o600); err != nil {
		t.Fatalf("WriteFile(sibling) error = %v", err)
	}

	if err := layout.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if _, err := os.Stat(layout.VMDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("VM directory still exists: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Errorf("sibling was removed: %v", err)
	}
}

func TestCleanupRejectsModifiedLayout(t *testing.T) {
	layout, _, _ := testAssetLayout(t)
	if err := os.MkdirAll(layout.ChrootBaseDir, 0o750); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	sentinel := filepath.Join(layout.ChrootBaseDir, "keep")
	if err := os.WriteFile(sentinel, []byte("sentinel"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	layout.VMDir = layout.ChrootBaseDir

	if err := layout.Cleanup(); !errors.Is(err, ErrInvalidJailLayout) {
		t.Fatalf("Cleanup() error = %v, want ErrInvalidJailLayout", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("sentinel was removed: %v", err)
	}
}

func testAssetLayout(t *testing.T) (JailLayout, string, string) {
	t.Helper()

	tempDir, err := os.MkdirTemp("/tmp", "fire-fuse-assets-")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempDir) })
	imagesDir := filepath.Join(tempDir, "images")
	if err := os.Mkdir(imagesDir, 0o750); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	kernelSource := filepath.Join(imagesDir, "vmlinux")
	rootFSSource := filepath.Join(imagesDir, "rootfs.ext4")
	if err := os.WriteFile(kernelSource, []byte("kernel"), 0o600); err != nil {
		t.Fatalf("WriteFile(kernel) error = %v", err)
	}
	if err := os.WriteFile(rootFSSource, []byte("rootfs-template"), 0o600); err != nil {
		t.Fatalf("WriteFile(rootfs) error = %v", err)
	}
	layout, err := NewJailLayout(filepath.Join(tempDir, "jails"), "/usr/bin/firecracker", "vm-test")
	if err != nil {
		t.Fatalf("NewJailLayout() error = %v", err)
	}
	return layout, kernelSource, rootFSSource
}

func assertFile(t *testing.T, path, wantContents string, wantMode os.FileMode) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	if string(contents) != wantContents {
		t.Errorf("contents of %s = %q, want %q", path, contents, wantContents)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s) error = %v", path, err)
	}
	if got := info.Mode().Perm(); got != wantMode {
		t.Errorf("mode of %s = %o, want %o", path, got, wantMode)
	}
}
