// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build tinygo

package interfaces

import "sync/atomic"

// BackboneClientInterface and LocalClientInterface are desktop-only types
// referenced from shared node wiring. TinyGo builds use these minimal stubs.
type BackboneClientInterface struct {
	BaseInterface
	AutoconnectHash   []byte
	AutoconnectSource []byte
}

func (bc *BackboneClientInterface) TargetHost() string { return "" }

func (bc *BackboneClientInterface) TargetPort() int { return 0 }

// BackboneInterface is unavailable on TinyGo.
type BackboneInterface struct {
	BaseInterface
}

func (bi *BackboneInterface) SpawnedInterfaces() []Interface { return nil }

// I2PInterface is unavailable on TinyGo.
type I2PInterface struct {
	BaseInterface
}

func (i *I2PInterface) ListSpawnedPeers() []Interface { return nil }

type LocalClientInterface struct {
	BaseInterface
}

type LocalServerInterface struct {
	BaseInterface
}

type LocalSpawnHook func(client *LocalClientInterface)

func (lc *LocalClientInterface) IsSharedInstanceClient() bool {
	return false
}

func (lc *LocalClientInterface) SetDisconnectHooks(onDisconnect, onReconnect func()) {
	_ = onDisconnect
	_ = onReconnect
}

func (lc *LocalClientInterface) ParentClients() *atomic.Int32 {
	return nil
}

func (ls *LocalServerInterface) Stop() error {
	return nil
}

// BlockPermanently is a no-op on TinyGo builds without BackboneInterface.
func BlockPermanently(remoteIP string) {
	_ = remoteIP
}
