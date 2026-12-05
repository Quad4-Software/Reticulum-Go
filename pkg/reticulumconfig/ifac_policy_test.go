// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package reticulumconfig

import (
	"os"
	"path/filepath"
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
)

func TestLoadConfigIFACPolicyAndPrevious(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	body := `
[reticulum]
  enable_transport = yes
  ifac_policy = same
  ifac_only = yes

[interfaces]

  [[Radio]]
    type = RNodeInterface
    enabled = yes
    network_name = field
    passphrase = short
    previous_passphrase = older-passphrase-ok
    ifac_size = 64

  [[Local]]
    type = LocalInterface
    enabled = yes

  [[Clear]]
    type = UDPInterface
    enabled = no
    listen_ip = 127.0.0.1
    listen_port = 4242
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("short passphrase must still load: %v", err)
	}
	if cfg.IFACPolicy != common.IFACPolicySame || !cfg.IFACOnly {
		t.Fatalf("policy=%q ifac_only=%v", cfg.IFACPolicy, cfg.IFACOnly)
	}
	radio := cfg.Interfaces["Radio"]
	if radio == nil || radio.PreviousPassphrase != "older-passphrase-ok" || radio.IFACSize != 8 {
		t.Fatalf("radio cfg: %+v", radio)
	}
	posture := AssessIFACPosture(cfg)
	if posture.IFACInterfaces != 1 || posture.ClearInterfaces != 0 || posture.Mixed {
		t.Fatalf("disabled clear and local sockets must not count as a mix: %+v", posture)
	}
	if !PassphraseIsShort("short") || PassphraseIsShort("") || PassphraseIsShort("older-passphrase-ok") {
		t.Fatal("passphrase hint length")
	}
	if len(posture.ShortPassphrases) != 1 {
		t.Fatalf("short fields: %#v", posture.ShortPassphrases)
	}
}

func TestLoadConfigUnknownIFACPolicyStaysSegment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	body := `
[reticulum]
  ifac_policy = bridge

[interfaces]
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IFACPolicy != common.IFACPolicySegment {
		t.Fatalf("policy = %q", cfg.IFACPolicy)
	}
}

func TestAssessIFACPostureMixed(t *testing.T) {
	cfg := &common.ReticulumConfig{
		IFACPolicy: common.IFACPolicyOpen,
		Interfaces: map[string]*common.InterfaceConfig{
			"a": {Name: "a", Type: "UDPInterface", Enabled: true, NetworkName: "n", Passphrase: "long-enough-secret"},
			"b": {Name: "b", Type: "UDPInterface", Enabled: true},
		},
	}
	posture := AssessIFACPosture(cfg)
	if !posture.Mixed || posture.Policy != common.IFACPolicyOpen {
		t.Fatalf("posture: %+v", posture)
	}
	if len(posture.ShortPassphrases) != 0 {
		t.Fatalf("long passphrase was flagged: %#v", posture.ShortPassphrases)
	}
}
