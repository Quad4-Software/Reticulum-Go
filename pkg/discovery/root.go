// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !tinygo

package discovery

import (
	"io/fs"
	"os"
	"path/filepath"
)

type discoveryRoot struct {
	root *os.Root
}

func discoveryInterfacesRoot(storageDir string) (*discoveryRoot, error) {
	dir := filepath.Join(storageDir, "discovery", "interfaces")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &discoveryRoot{root: root}, nil
}

func (r *discoveryRoot) Close() error {
	return r.root.Close()
}

func (r *discoveryRoot) FS() fs.FS {
	return r.root.FS()
}

func (r *discoveryRoot) ReadFile(name string) ([]byte, error) {
	return r.root.ReadFile(name)
}

func (r *discoveryRoot) WriteFile(name string, data []byte, perm os.FileMode) error {
	return r.root.WriteFile(name, data, perm)
}

func (r *discoveryRoot) Rename(oldName, newName string) error {
	return r.root.Rename(oldName, newName)
}

func (r *discoveryRoot) Remove(name string) error {
	return r.root.Remove(name)
}
