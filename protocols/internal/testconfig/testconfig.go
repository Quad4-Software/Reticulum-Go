// SPDX-License-Identifier: LicenseRef-Reticulum

// Package testconfig builds node configurations for tests in this module.
package testconfig

import "git.quad4.io/reticulum/Reticulum-Go/pkg/common"

// New returns the default configuration with network stamp generation and
// enforcement off. These tests inject their own announces and links. A
// production default would drop that traffic and mine a link stamp first.
func New() *common.ReticulumConfig {
	c := common.DefaultConfig()
	c.Stamps.EnforceStamps = false
	c.Stamps.EnforceStampsSet = true
	c.Stamps.StampDestinations = false
	c.Stamps.StampDestinationsSet = true
	c.Stamps.StampPRs = false
	c.Stamps.StampPRsSet = true
	c.Stamps.StampLRs = false
	c.Stamps.StampLRsSet = true
	c.Stamps.DestinationCost = 0
	c.Stamps.DestinationCostSet = true
	c.Stamps.DestinationValue = 0
	c.Stamps.DestinationValueSet = true
	c.Stamps.PRCost = 0
	c.Stamps.PRCostSet = true
	c.Stamps.PRValue = 0
	c.Stamps.PRValueSet = true
	c.Stamps.LRCost = 0
	c.Stamps.LRCostSet = true
	return c
}

// Live is New with zero-cost stamp generation left on. A peer that enforces
// stamps still accepts the announces, and generation at cost 0 returns immediately.
func Live() *common.ReticulumConfig {
	c := New()
	c.Stamps.StampDestinations = true
	c.Stamps.StampPRs = true
	c.Stamps.StampLRs = true
	return c
}
