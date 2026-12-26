// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build tinygo

package discovery

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type discoveryRoot struct {
	dir string
}

func discoveryInterfacesRoot(storageDir string) (*discoveryRoot, error) {
	dir := filepath.Join(storageDir, "discovery", "interfaces")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return &discoveryRoot{dir: dir}, nil
}

func (r *discoveryRoot) Close() error {
	return nil
}

func (r *discoveryRoot) FS() fs.FS {
	return os.DirFS(r.dir)
}

func (r *discoveryRoot) path(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid discovery file name %q", name)
	}
	return filepath.Join(r.dir, name), nil
}

func (r *discoveryRoot) ReadFile(name string) ([]byte, error) {
	path, err := r.path(name)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func (r *discoveryRoot) WriteFile(name string, data []byte, perm os.FileMode) error {
	path, err := r.path(name)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, perm)
}

func (r *discoveryRoot) Rename(oldName, newName string) error {
	oldPath, err := r.path(oldName)
	if err != nil {
		return err
	}
	newPath, err := r.path(newName)
	if err != nil {
		return err
	}
	return os.Rename(oldPath, newPath)
}

func (r *discoveryRoot) Remove(name string) error {
	path, err := r.path(name)
	if err != nil {
		return err
	}
	return os.Remove(path)
}
