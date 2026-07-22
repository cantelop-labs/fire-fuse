package firecracker

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

var (
	ErrInvalidJailIdentity = errors.New("invalid Firecracker jail identity")
	ErrInvalidAsset        = errors.New("invalid Firecracker jail asset")
	ErrJailAlreadyExists   = errors.New("Firecracker jail already exists")
)

type chownFunc func(string, int, int) error

// PrepareAssets creates a new jail and copies private boot artifacts into it.
func (l JailLayout) PrepareAssets(kernelSource, rootFSSource string, uid, gid int) error {
	return l.prepareAssets(kernelSource, rootFSSource, uid, gid, os.Chown)
}

func (l JailLayout) prepareAssets(
	kernelSource string,
	rootFSSource string,
	uid int,
	gid int,
	chown chownFunc,
) (err error) {
	if err := l.validate(); err != nil {
		return err
	}
	if uid < 1 || gid < 1 {
		return ErrInvalidJailIdentity
	}
	if err := validateAssetSource("kernel", kernelSource); err != nil {
		return err
	}
	if err := validateAssetSource("rootfs", rootFSSource); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(l.VMDir), 0o750); err != nil {
		return fmt.Errorf("create jail parent: %w", err)
	}
	if err := os.Mkdir(l.VMDir, 0o750); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: %s", ErrJailAlreadyExists, l.VMDir)
		}
		return fmt.Errorf("create VM jail directory: %w", err)
	}
	created := true
	defer func() {
		if err == nil || !created {
			return
		}
		if cleanupErr := os.RemoveAll(l.VMDir); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("clean up partial jail: %w", cleanupErr))
		}
	}()
	if err := l.createRuntimeManifest(); err != nil {
		return err
	}

	runDir := filepath.Dir(l.HostAPISocket)
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		return fmt.Errorf("create jail directories: %w", err)
	}
	for _, directory := range []string{l.RootDir, runDir} {
		if err := os.Chmod(directory, 0o750); err != nil {
			return fmt.Errorf("set jail directory permissions: %w", err)
		}
	}

	if err := copyFile(kernelSource, l.HostKernelImage, 0o400); err != nil {
		return fmt.Errorf("copy kernel into jail: %w", err)
	}
	if err := copyFile(rootFSSource, l.HostRootFSImage, 0o600); err != nil {
		return fmt.Errorf("copy rootfs into jail: %w", err)
	}

	for _, path := range []string{l.HostKernelImage, l.HostRootFSImage, l.RootDir, runDir} {
		if err := chown(path, uid, gid); err != nil {
			return fmt.Errorf("set jail ownership on %s: %w", path, err)
		}
	}

	return nil
}

// Cleanup removes only this layout's validated VM-specific directory.
// The caller must ensure the jailer and Firecracker processes have exited.
func (l JailLayout) Cleanup() error {
	if err := l.validate(); err != nil {
		return err
	}
	if err := os.RemoveAll(l.VMDir); err != nil {
		return fmt.Errorf("remove VM jail directory: %w", err)
	}
	return nil
}

func validateAssetSource(name, path string) error {
	if err := validateCleanAbsolutePath(path); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrInvalidAsset, name, err)
	}
	if path == string(filepath.Separator) {
		return fmt.Errorf("%w: %s cannot be the filesystem root", ErrInvalidAsset, name)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrInvalidAsset, name, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s must be a regular file", ErrInvalidAsset, name)
	}
	return nil
}

func copyFile(sourcePath, destinationPath string, mode os.FileMode) (err error) {
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()

	destination, err := os.OpenFile(destinationPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := destination.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(destinationPath)
		}
	}()

	if _, err = io.Copy(destination, source); err != nil {
		return err
	}
	if err = destination.Sync(); err != nil {
		return err
	}
	if err = destination.Chmod(mode); err != nil {
		return err
	}
	return nil
}
